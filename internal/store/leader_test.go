package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"uppies/internal/health"
)

func TestLeaderLeaseOnPostgres(t *testing.T) {
	dsn := os.Getenv("UPPIES_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set UPPIES_TEST_POSTGRES to a test database")
	}
	ctx := t.Context()
	s, err := OpenBackend(ctx, Postgres, "", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	for range 2 { // instances that start together both prepare it
		if err := s.PrepareLeader(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "update uppies_leader set holder = '', expires_at = now(), config_version = 0"); err != nil {
		t.Fatal(err)
	}
	claim := func(holder string, ttl time.Duration, wantHeld bool, wantVersion int64) {
		t.Helper()
		held, version, err := s.ClaimLeader(ctx, holder, ttl)
		if err != nil {
			t.Fatal(err)
		}
		if held != wantHeld || (held && version != wantVersion) {
			t.Fatalf("%s claim: held %v version %d, want %v %d", holder, held, version, wantHeld, wantVersion)
		}
	}

	claim("botan", time.Minute, true, 0)
	claim("homepi", time.Minute, false, 0)
	claim("botan", time.Minute, true, 0) // renewal
	if err := s.BumpConfigVersion(ctx); err != nil {
		t.Fatal(err)
	}
	claim("botan", time.Minute, true, 1)

	if err := s.ReleaseLeader(ctx, "homepi"); err != nil { // not the holder, so nothing changes
		t.Fatal(err)
	}
	claim("homepi", time.Minute, false, 0)
	if err := s.ReleaseLeader(ctx, "botan"); err != nil {
		t.Fatal(err)
	}
	claim("homepi", 50*time.Millisecond, true, 1)

	time.Sleep(100 * time.Millisecond)
	claim("botan", time.Minute, true, 1) // homepi's lease expired

	// Checks are fenced: only the lease holder can record one.
	projectID, err := s.CreateProject(ctx, "fence", "Fence", 1)
	if err != nil {
		t.Fatal(err)
	}
	monitorID, err := createPlaced(ctx, s, projectID, 1)
	if err != nil {
		t.Fatal(err)
	}
	up := health.Step{Tracker: health.Tracker{Status: health.Up}}
	s.FenceChecks("homepi")
	if err := s.RecordCheck(ctx, CheckResult{MonitorID: monitorID, AtMs: 1, OK: true, Step: up}); !errors.Is(err, ErrNotLeader) {
		t.Fatalf("check by an instance without the lease: got %v, want ErrNotLeader", err)
	}
	s.FenceChecks("botan")
	if err := s.RecordCheck(ctx, CheckResult{MonitorID: monitorID, AtMs: 1, OK: true, Step: up}); err != nil {
		t.Fatalf("check by the lease holder: %v", err)
	}
	// A lease that lapsed fences out its holder even before anyone else claims it.
	claim("botan", 50*time.Millisecond, true, 1)
	time.Sleep(100 * time.Millisecond)
	err = s.RecordCheck(ctx, CheckResult{MonitorID: monitorID, AtMs: 2, PreviousAtMs: 1, OK: true, Step: up})
	if !errors.Is(err, ErrNotLeader) {
		t.Fatalf("check on an expired lease: got %v, want ErrNotLeader", err)
	}

	// A frozen instance's open transaction is ended, so it cannot block a takeover.
	var idle string
	if err := s.db.QueryRowContext(ctx, "show idle_in_transaction_session_timeout").Scan(&idle); err != nil {
		t.Fatal(err)
	}
	if idle != "10s" {
		t.Fatalf("idle_in_transaction_session_timeout = %q, want 10s", idle)
	}
}

func TestPrepareLeaderNeedsPostgres(t *testing.T) {
	if err := openTemp(t).PrepareLeader(t.Context()); err == nil {
		t.Fatal("sqlite accepted a leader lease")
	}
}

func TestRecordCheckRefusesAStaleCheck(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	projectID, err := s.CreateProject(ctx, "acme", "Acme", 1)
	if err != nil {
		t.Fatal(err)
	}
	monitorID, err := createPlaced(ctx, s, projectID, 1)
	if err != nil {
		t.Fatal(err)
	}
	down := health.Step{Tracker: health.Tracker{Status: health.Down}, Change: health.WentDown}
	if err := s.RecordCheck(ctx, CheckResult{MonitorID: monitorID, AtMs: 1000, Step: down}); err != nil {
		t.Fatal(err)
	}
	// A second instance ran the same check from the same starting state.
	err = s.RecordCheck(ctx, CheckResult{MonitorID: monitorID, AtMs: 1001, Step: down})
	if !errors.Is(err, ErrStale) {
		t.Fatalf("stale check: got %v, want ErrStale", err)
	}
	events, err := s.RecentEvents(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d timeline events, want 1: the stale check must not record the outage twice", len(events))
	}
}

func TestAnOlderPushDoesNotReplaceANewerOne(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	monitor := newMonitor()
	monitor.Kind, monitor.Target, monitor.PushToken = "push", "push", "token"
	id, err := s.CreateMonitor(ctx, monitor, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, atMs := range []int64{50_000, 1_000} { // the second arrives late
		if err := s.RecordPush(ctx, "token", atMs); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LastPushAtMs(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got != 50_000 {
		t.Fatalf("last push = %d, want 50000", got)
	}
}

func TestACertificateWarningIsSavedOnce(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	id, err := s.CreateMonitor(ctx, newMonitor(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetCertWarnedDays(ctx, id, 0, 14); err != nil {
		t.Fatal(err)
	}
	// A second instance saw the same old threshold and must not warn again.
	if err := s.SetCertWarnedDays(ctx, id, 0, 14); !errors.Is(err, ErrStale) {
		t.Fatalf("second save: got %v, want ErrStale", err)
	}
}
