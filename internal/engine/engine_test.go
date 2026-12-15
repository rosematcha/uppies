package engine

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"uppies/internal/health"
	"uppies/internal/store"
)

func TestCheckOnceFollowsAnOutageFromStartToRecovery(t *testing.T) {
	ctx := context.Background()
	var healthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "uppies.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	}()
	projectID, err := st.CreateProject(ctx, "acme", "Acme", 1)
	if err != nil {
		t.Fatal(err)
	}
	monitorID, err := st.CreateMonitor(ctx, store.Monitor{
		Name: "api", Kind: "http", Target: server.URL,
		IntervalS: 60, TimeoutMs: 2000, Retries: 2, RetryIntervalS: 20, RecoveryChecks: 2,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PlaceMonitor(ctx, projectID, monitorID); err != nil {
		t.Fatal(err)
	}
	var alerts struct {
		sync.Mutex
		texts []string
	}
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Text string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		alerts.Lock()
		alerts.texts = append(alerts.texts, body.Text)
		alerts.Unlock()
	}))
	defer chat.Close()
	if _, err := st.CreateAlertChannel(ctx, store.AlertChannel{Kind: "slack", URL: chat.URL}, 1); err != nil {
		t.Fatal(err)
	}
	m, err := st.Monitor(ctx, monitorID)
	if err != nil {
		t.Fatal(err)
	}

	e := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	steps := []struct {
		healthy    bool
		wantStatus health.Status
		wantWait   time.Duration
	}{
		{true, health.Up, 60 * time.Second},
		{false, health.Up, 20 * time.Second},
		{false, health.Up, 20 * time.Second},
		{false, health.Down, 60 * time.Second},
		{true, health.Down, 60 * time.Second},
		{true, health.Up, 60 * time.Second},
	}
	for i, s := range steps {
		healthy.Store(s.healthy)
		var wait time.Duration
		m, wait, err = e.checkOnce(ctx, m)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if m.Tracker.Status != s.wantStatus || wait != s.wantWait {
			t.Fatalf("step %d: got status=%s wait=%s, want status=%s wait=%s", i, m.Tracker.Status, wait, s.wantStatus, s.wantWait)
		}
	}

	e.alerts.Wait()
	alerts.Lock()
	defer alerts.Unlock()
	if len(alerts.texts) != 2 || alerts.texts[0] != "api is down: status 500. (Acme)" ||
		alerts.texts[1] != "api is up again after under a minute. (Acme)" {
		t.Fatalf("alerts: got %q, want one for the outage and one for the recovery", alerts.texts)
	}

	events, err := st.Events(ctx, projectID, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Kind != "monitor_up" || events[1].Kind != "monitor_down" || events[1].Detail != "status 500" {
		t.Fatalf("events: got %+v, want monitor_up then monitor_down with detail \"status 500\"", events)
	}
}

func TestCheckOnceDoesNotRecordACancelledCheck(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "uppies.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	}()
	projectID, err := st.CreateProject(context.Background(), "acme", "Acme", 1)
	if err != nil {
		t.Fatal(err)
	}
	monitorID, err := st.CreateMonitor(context.Background(), store.Monitor{
		Name: "api", Kind: "http", Target: server.URL,
		IntervalS: 60, TimeoutMs: 5000, Retries: 0, RetryIntervalS: 20, RecoveryChecks: 1,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PlaceMonitor(context.Background(), projectID, monitorID); err != nil {
		t.Fatal(err)
	}
	m, err := st.Monitor(context.Background(), monitorID)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	e := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, _, err := e.checkOnce(ctx, m); err == nil {
		t.Fatal("got no error from a cancelled check, want the context error")
	}

	after, err := st.Monitor(context.Background(), monitorID)
	if err != nil {
		t.Fatal(err)
	}
	if after.LastCheckAtMs != 0 || after.Tracker.Status != health.Unknown {
		t.Fatalf("a cancelled check was recorded: last_check=%d status=%s", after.LastCheckAtMs, after.Tracker.Status)
	}
}

func TestHeartbeatKeepsRequestingTheURL(t *testing.T) {
	beats := make(chan struct{}, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		beats <- struct{}{}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Heartbeat(ctx, server.URL, 5*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
		close(done)
	}()
	for range 3 {
		<-beats
	}
	cancel()
	<-done
}

func TestPushResult(t *testing.T) {
	now := time.UnixMilli(1_000_000)
	tests := []struct {
		name      string
		silence   time.Duration
		wantOK    bool
		wantError string
	}{
		{"reported within the interval", 50 * time.Second, true, ""},
		{"exactly at the interval plus the grace", 70 * time.Second, true, ""},
		{"one second past the grace", 71 * time.Second, false, "no report for 1m11s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pushResult(now.Add(-tt.silence).UnixMilli(), now, time.Minute)
			if got.OK != tt.wantOK || got.Error != tt.wantError {
				t.Fatalf("got ok=%v error=%q, want ok=%v error=%q", got.OK, got.Error, tt.wantOK, tt.wantError)
			}
		})
	}
}

func TestCertWarningDue(t *testing.T) {
	tests := []struct {
		name       string
		daysLeft   int
		warnedDays int
		want       int
	}{
		{"plenty of time", 15, 0, 0},
		{"first warning at 14 days", 14, 0, 14},
		{"no repeat inside the same threshold", 10, 14, 0},
		{"next warning at 7 days", 7, 14, 7},
		{"a first look at 2 days warns at the 3-day threshold", 2, 0, 3},
		{"last warning at 1 day", 1, 3, 1},
		{"no repeat after the last warning", 0, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := certWarningDue(tt.daysLeft, tt.warnedDays); got != tt.want {
				t.Fatalf("got %d, want %d", got, tt.want)
			}
		})
	}
}

func TestCheckOnceRestsDuringMaintenance(t *testing.T) {
	ctx := context.Background()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "uppies.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	}()
	projectID, err := st.CreateProject(ctx, "acme", "Acme", 1)
	if err != nil {
		t.Fatal(err)
	}
	monitorID, err := st.CreateMonitor(ctx, store.Monitor{
		Name: "api", Kind: "http", Target: server.URL,
		IntervalS: 60, TimeoutMs: 2000, Retries: 0, RetryIntervalS: 20, RecoveryChecks: 1,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PlaceMonitor(ctx, projectID, monitorID); err != nil {
		t.Fatal(err)
	}
	m, err := st.Monitor(ctx, monitorID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	window := store.MaintenanceWindow{ProjectID: projectID, Title: "database upgrade", StartsAtMs: now - 60_000, EndsAtMs: now + 60_000}
	windowID, err := st.CreateMaintenanceWindow(ctx, window, now)
	if err != nil {
		t.Fatal(err)
	}

	e := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	m, _, err = e.checkOnce(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 0 || m.Tracker.Status != health.Unknown {
		t.Fatalf("during maintenance: %d request(s) and status %s, want no check at all", requests.Load(), m.Tracker.Status)
	}

	if err := st.DeleteMaintenanceWindow(ctx, projectID, windowID); err != nil {
		t.Fatal(err)
	}
	m, _, err = e.checkOnce(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 || m.Tracker.Status != health.Down {
		t.Fatalf("after maintenance: %d request(s) and status %s, want one check that finds it down", requests.Load(), m.Tracker.Status)
	}
}

func TestGroupResult(t *testing.T) {
	member := func(name string, status health.Status, latencyMs int64, paused bool) store.Monitor {
		return store.Monitor{Name: name, Tracker: health.Tracker{Status: status}, LastLatencyMs: latencyMs, Paused: paused}
	}
	for _, tc := range []struct {
		name        string
		rule        string
		members     []store.Monitor
		wantCounted bool
		wantOK      bool
		wantError   string
		wantLatency time.Duration
	}{
		{
			name:        "any rule: one down member brings the group down",
			rule:        store.GroupAnyDown,
			members:     []store.Monitor{member("api", health.Up, 120, false), member("db", health.Down, 900, false)},
			wantCounted: true, wantError: "db is down", wantLatency: 120 * time.Millisecond,
		},
		{
			name:        "all rule: one up member keeps the group up with the slowest up latency",
			rule:        store.GroupAllDown,
			members:     []store.Monitor{member("api", health.Up, 80, false), member("web", health.Up, 200, false), member("db", health.Down, 900, false)},
			wantCounted: true, wantOK: true, wantLatency: 200 * time.Millisecond,
		},
		{
			name:        "all rule: a paused up member is not counted",
			rule:        store.GroupAllDown,
			members:     []store.Monitor{member("api", health.Down, 0, false), member("db", health.Down, 0, false), member("cache", health.Up, 5, true)},
			wantCounted: true, wantError: "api and db are down",
		},
		{
			name:        "all rule: an unknown member is not counted",
			rule:        store.GroupAllDown,
			members:     []store.Monitor{member("api", health.Down, 0, false), member("new", health.Unknown, 0, false)},
			wantCounted: true, wantError: "api is down",
		},
		{
			name:        "any rule: a paused down member is not counted",
			rule:        store.GroupAnyDown,
			members:     []store.Monitor{member("api", health.Up, 30, false), member("db", health.Down, 0, true)},
			wantCounted: true, wantOK: true, wantLatency: 30 * time.Millisecond,
		},
		{
			name:    "no counted members",
			rule:    store.GroupAnyDown,
			members: []store.Monitor{member("new", health.Unknown, 0, false), member("db", health.Down, 0, true)},
		},
		{
			name: "the error names three down members and counts the rest",
			rule: store.GroupAnyDown,
			members: []store.Monitor{
				member("a", health.Down, 0, false), member("b", health.Down, 0, false), member("c", health.Down, 0, false),
				member("d", health.Down, 0, false), member("e", health.Down, 0, false),
			},
			wantCounted: true, wantError: "a, b, c and 2 more are down",
		},
		{
			name:        "the error names up to three down members",
			rule:        store.GroupAnyDown,
			members:     []store.Monitor{member("a", health.Down, 0, false), member("b", health.Down, 0, false), member("c", health.Down, 0, false)},
			wantCounted: true, wantError: "a, b and c are down",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, counted := groupResult(tc.rule, tc.members)
			if counted != tc.wantCounted || got.OK != tc.wantOK || got.Error != tc.wantError || got.Latency != tc.wantLatency {
				t.Fatalf("groupResult = %+v, counted %v; want ok %v, error %q, latency %s, counted %v",
					got, counted, tc.wantOK, tc.wantError, tc.wantLatency, tc.wantCounted)
			}
		})
	}
}

func TestCheckOnceJudgesAGroupFromItsMembers(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "uppies.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	}()
	memberID, err := st.CreateMonitor(ctx, store.Monitor{
		Name: "db", Kind: "tcp", Target: "127.0.0.1:1",
		IntervalS: 60, TimeoutMs: 1000, RetryIntervalS: 20, RecoveryChecks: 1,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	groupID, err := st.CreateMonitor(ctx, store.Monitor{
		Name: "backend", Kind: "group", Target: "group", MemberIDs: []int64{memberID},
		IntervalS: 60, TimeoutMs: 1000, RetryIntervalS: 20, RecoveryChecks: 1,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	group, err := st.Monitor(ctx, groupID)
	if err != nil {
		t.Fatal(err)
	}
	e := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)

	// The member has no confirmed state yet, so the group records nothing.
	group, wait, err := e.checkOnce(ctx, group)
	if err != nil {
		t.Fatal(err)
	}
	checks, err := st.RecentChecks(ctx, groupID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(checks) != 0 || wait != time.Minute || group.Tracker.Status != health.Unknown {
		t.Fatalf("a group without counted members recorded %d checks, waits %s, status %s", len(checks), wait, group.Tracker.Status)
	}

	err = st.RecordCheck(ctx, store.CheckResult{
		MonitorID: memberID, AtMs: 2, Error: "refused",
		Step: health.Step{Tracker: health.Tracker{Status: health.Down, FailStreak: 1}, Change: health.WentDown},
	})
	if err != nil {
		t.Fatal(err)
	}
	group, _, err = e.checkOnce(ctx, group)
	if err != nil {
		t.Fatal(err)
	}
	checks, err = st.RecentChecks(ctx, groupID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(checks) != 1 || checks[0].OK || checks[0].Error != "db is down" || group.Tracker.Status != health.Down {
		t.Fatalf("group checks %+v, status %s; want one failed check naming db and the group down", checks, group.Tracker.Status)
	}

	member, err := st.Monitor(ctx, memberID)
	if err != nil {
		t.Fatal(err)
	}
	member.Paused = true
	if err := st.UpdateMonitor(ctx, member); err != nil {
		t.Fatal(err)
	}
	group, _, err = e.checkOnce(ctx, group)
	if err != nil {
		t.Fatal(err)
	}
	checks, err = st.RecentChecks(ctx, groupID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(checks) != 1 || group.Tracker.Status != health.Down {
		t.Fatalf("paused member: got %d group checks and status %s", len(checks), group.Tracker.Status)
	}

	member.Paused = false
	if err := st.UpdateMonitor(ctx, member); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCheck(ctx, store.CheckResult{
		MonitorID: memberID, AtMs: 3, PreviousAtMs: member.LastCheckAtMs, OK: true,
		Step: health.Step{Tracker: health.Tracker{Status: health.Up}, Change: health.WentUp},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.checkOnce(ctx, group); err != nil {
		t.Fatal(err)
	}
	events, err := st.RecentEvents(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != "monitor_up" || events[0].MonitorID.Int64 != groupID {
		t.Fatalf("expected a group recovery event, got %+v", events)
	}
}

func TestFirstDelayKeepsTheRetryInterval(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	m := store.Monitor{
		IntervalS: 3600, RetryIntervalS: 10, LastCheckAtMs: now.Add(-4 * time.Second).UnixMilli(),
		Tracker: health.Tracker{Status: health.Up, FailStreak: 1},
	}
	if got := firstDelay(m, now); got != 6*time.Second {
		t.Fatalf("first delay while confirming a failure = %s, want 6s", got)
	}
	// The last check was stamped by a clock an hour ahead.
	m.LastCheckAtMs = now.Add(time.Hour).UnixMilli()
	if got := firstDelay(m, now); got != 10*time.Second {
		t.Fatalf("first delay after a check from a fast clock = %s, want the 10s retry interval", got)
	}
}

func TestACheckIsLaterThanTheOneBefore(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "uppies.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	}()
	id, err := st.CreateMonitor(ctx, store.Monitor{
		Name: "api", Kind: "http", Target: server.URL,
		IntervalS: 60, TimeoutMs: 2000, RetryIntervalS: 20, RecoveryChecks: 1,
	}, 1)
	if err != nil {
		t.Fatal(err)
	}
	// Another instance, whose clock is an hour ahead, recorded the last check.
	ahead := time.Now().Add(time.Hour).UnixMilli()
	step := health.Step{Tracker: health.Tracker{Status: health.Up}}
	if err := st.RecordCheck(ctx, store.CheckResult{MonitorID: id, AtMs: ahead, OK: true, Step: step}); err != nil {
		t.Fatal(err)
	}
	m, err := st.Monitor(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	e := New(st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	next, _, err := e.checkOnce(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if next.LastCheckAtMs != ahead+1 {
		t.Fatalf("check recorded at %d, want %d", next.LastCheckAtMs, ahead+1)
	}
}
