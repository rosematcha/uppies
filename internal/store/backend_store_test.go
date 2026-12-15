package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"uppies/internal/health"
)

// Server backends use dedicated empty databases supplied by the test runner.
func TestDatabaseBackendWorkflow(t *testing.T) {
	for _, target := range []struct {
		backend Backend
		env     string
	}{
		{SQLite, ""},
		{TursoSQLite, ""},
		{Postgres, "UPPIES_TEST_POSTGRES"},
		{MariaDB, "UPPIES_TEST_MARIADB"},
		{TursoPG, "UPPIES_TEST_TURSOPG"},
	} {
		t.Run(string(target.backend), func(t *testing.T) {
			dsn := os.Getenv(target.env)
			if target.env != "" && dsn == "" {
				t.Skip("set " + target.env + " to an empty test database")
			}
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "test.db")
			s, err := OpenBackend(ctx, target.backend, path, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			})
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}

			const now = int64(1_800_000_000_000)
			facts, err := s.InstanceFacts(ctx)
			check(err)
			if facts.Users != 0 || facts.StatusPages != 0 || facts.Monitors != 0 {
				t.Fatal("the test requires an empty database")
			}
			if s.Backend() != target.backend || facts.Schema != len(migrations) {
				t.Fatalf("unexpected backend or schema: %s, %d", s.Backend(), facts.Schema)
			}
			created, err := s.CreateFirstUser(ctx, "admin", "test hash", now)
			check(err)
			if !created {
				t.Fatal("first admin was not created")
			}
			created, err = s.CreateFirstUser(ctx, "other", "test hash", now)
			check(err)
			if created {
				t.Fatal("first-user setup ran twice")
			}
			user, _, err := s.UserPasswordHash(ctx, "admin")
			check(err)
			check(s.CreateSession(ctx, "test session", user, now, now+60_000))
			sessionUser, err := s.SessionUser(ctx, "test session", now)
			check(err)
			if sessionUser != user {
				t.Fatalf("session owner = %d, want %d", sessionUser, user)
			}
			const permission = "monitors:read"
			digest := strings.Repeat("a", 64)
			check(s.CreateAPIToken(ctx, user, "smoke", digest, now, now+60_000, []string{permission}))
			allowed, err := s.APITokenAllows(ctx, digest, permission, now)
			check(err)
			if !allowed {
				t.Fatal("created token does not have its permission")
			}

			project, err := s.CreateProject(ctx, "page", "Page", now)
			check(err)
			if _, err := s.CreateProject(ctx, "page", "Duplicate", now); !errors.Is(err, ErrSlugTaken) {
				t.Fatalf("duplicate slug: %v", err)
			}
			monitor, err := createPlaced(ctx, s, project, now)
			check(err)
			check(s.PlaceMonitor(ctx, project, monitor))
			check(s.SetPageLayout(ctx, project, []string{"Service"}, []Placement{{MonitorID: monitor, Category: "Service", Display: "latency", ExcludeFromStatus: true}}))
			if err := s.SetPageLayout(ctx, project, nil, []Placement{{MonitorID: 7_777}}); !errors.Is(err, ErrUnknownMonitor) {
				t.Fatalf("invalid placement: %v", err)
			}
			categories, placed, err := s.PageLayout(ctx, project)
			check(err)
			if len(categories) != 1 || len(placed) != 1 || placed[0].MonitorID != monitor || !placed[0].ExcludeFromStatus {
				t.Fatalf("layout did not survive the failed replacement: %v %v", categories, placed)
			}

			check(s.SaveInstance(ctx, defaultInstance))
			check(s.SaveInstance(ctx, defaultInstance))
			settings, err := s.Instance(ctx)
			check(err)
			if settings != defaultInstance {
				t.Fatalf("instance settings: %+v", settings)
			}
			image := []byte{0, 255, 39, 92, 128}
			check(s.SetProjectImage(ctx, project, ImageFavicon, "image/png", image, now))
			check(s.SetInstanceImage(ctx, ImageInstanceFavicon, "image/png", image, now))
			check(s.SetInstanceImage(ctx, ImageInstanceLogo, "image/png", image, now))
			_, got, err := s.ProjectImage(ctx, project, ImageFavicon)
			check(err)
			if !bytes.Equal(got, image) {
				t.Fatalf("project image bytes: %x", got)
			}

			policy := health.Policy{Retries: 0, RecoveryChecks: 1}
			failed := health.Advance(health.Tracker{Status: health.Up}, false, now, 60_000, policy)
			ok := health.Advance(failed.Tracker, true, now+60_000, 60_000, policy)
			check(s.RecordCheck(ctx, CheckResult{MonitorID: monitor, AtMs: now, Step: failed, CoveredMs: 60_000}))
			check(s.RecordCheck(ctx, CheckResult{MonitorID: monitor, AtMs: now + 60_000, PreviousAtMs: now, OK: true, LatencyMs: 21, Step: ok, CoveredMs: 60_000}))
			buckets, err := s.CheckBuckets(ctx, monitor, now, 1_800_000)
			check(err)
			if len(buckets) != 1 || buckets[0].Checks != 2 || buckets[0].Failures != 1 || buckets[0].LatencyAvgMs != 21 {
				t.Fatalf("check history: %+v", buckets)
			}
			incidents, err := s.IncidentsByProject(ctx, project)
			check(err)
			if len(incidents) != 1 || incidents[0].Status != "resolved" {
				t.Fatalf("outage lifecycle: %+v", incidents)
			}

			_, err = s.CreateIncident(ctx, Incident{
				ProjectID: project, Title: "Investigating", Impact: "major", Status: "investigating",
				Published: true, StartedAtMs: now,
			}, IncidentUpdate{Body: "Checking reports."}, now)
			check(err)
			states, err := s.PageMonitorStates(ctx, project)
			check(err)
			if len(states) != 1 || states[0].ID != monitor || states[0].Tracker.Status != health.Up || !states[0].ExcludeFromStatus {
				t.Fatalf("unexpected badge monitor states: %+v", states)
			}
			summaries, err := s.PageIncidentSummaries(ctx, project, now)
			check(err)
			if len(summaries) != 1 || summaries[0].Title != "Investigating" || len(summaries[0].Updates) != 0 {
				t.Fatalf("unexpected badge incident summaries: %+v", summaries)
			}
			counts, err := s.ActiveIncidentCounts(ctx, nil)
			check(err)
			if counts[project] != 1 {
				t.Fatalf("active public incidents = %d, want 1", counts[project])
			}

			const webhookBody = `{"body":"{{text}}"}`
			_, err = s.CreateAlertChannel(ctx, AlertChannel{
				Kind: "webhook", URL: "https://alerts.example.test", WebhookBody: webhookBody,
			}, now)
			check(err)
			channels, err := s.MonitorChannels(ctx, monitor)
			check(err)
			if len(channels) != 1 || channels[0].WebhookBody != webhookBody {
				t.Fatal("the monitor did not load its custom webhook body")
			}

			for _, kind := range []string{"quic", "smtp", "postgres"} {
				service := Monitor{
					Name: kind, Kind: kind, Target: "127.0.0.1:443",
					IntervalS: 60, TimeoutMs: 1000, RetryIntervalS: 10, RecoveryChecks: 1,
				}
				service.ID, err = s.CreateMonitor(ctx, service, now)
				check(err)
				saved, err := s.Monitor(ctx, service.ID)
				check(err)
				if saved.Kind != kind {
					t.Fatalf("saved monitor has kind %q, want %q", saved.Kind, kind)
				}
			}
			testGroupMembership(t, s, monitor, now)
			saved, err := s.Monitor(ctx, monitor)
			check(err)
			saved.Kind = "invalid"
			if err := s.UpdateMonitor(ctx, saved); err == nil {
				t.Fatal("updated a monitor to an unsupported kind")
			}

			check(s.DeleteProject(ctx, project))
			_, _, err = s.ProjectImage(ctx, project, ImageFavicon)
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("project image cascade: %v", err)
			}
		})
	}
}

// testGroupMembership saves a group of memberID and a new monitor, reads it
// back through each way monitors are loaded, and deletes a member and the group.
func testGroupMembership(t *testing.T, s *Store, memberID, now int64) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings := Monitor{IntervalS: 60, TimeoutMs: 1000, RetryIntervalS: 10, RecoveryChecks: 1}
	other := settings
	other.Name, other.Kind, other.Target = "other", "tcp", "127.0.0.1:443"
	otherID, err := s.CreateMonitor(ctx, other, now)
	check(err)
	group := settings
	group.Name, group.Kind, group.Target = "group", "group", "group"
	group.GroupRule, group.MemberIDs = GroupAllDown, []int64{otherID, memberID}
	group.ID, err = s.CreateMonitor(ctx, group, now)
	check(err)

	want := []int64{memberID, otherID}
	saved, err := s.Monitor(ctx, group.ID)
	check(err)
	if saved.GroupRule != GroupAllDown || !slices.Equal(saved.MemberIDs, want) {
		t.Fatalf("saved group has rule %q and members %v, want all and %v", saved.GroupRule, saved.MemberIDs, want)
	}
	check(s.EditMonitor(ctx, group.ID, func(m *Monitor) error {
		m.Name = "renamed group"
		return nil
	}))
	monitors, err := s.Monitors(ctx)
	check(err)
	listed := monitors[slices.IndexFunc(monitors, func(m Monitor) bool { return m.ID == group.ID })]
	if listed.Name != "renamed group" || !slices.Equal(listed.MemberIDs, want) {
		t.Fatalf("listed group %q has members %v after an edit, want %v", listed.Name, listed.MemberIDs, want)
	}
	members, err := s.GroupMembers(ctx, group.ID)
	check(err)
	if len(members) != 2 || members[0].ID != memberID || members[1].ID != otherID {
		t.Fatalf("group members %+v, want %d then %d", members, memberID, otherID)
	}

	nested := settings
	nested.Name, nested.Kind, nested.Target, nested.MemberIDs = "nested", "group", "group", []int64{group.ID}
	if _, err := s.CreateMonitor(ctx, nested, now); !errors.Is(err, ErrInvalidGroupMember) {
		t.Fatalf("a group with a group as member: %v", err)
	}
	saved.MemberIDs = []int64{saved.ID}
	if err := s.UpdateMonitor(ctx, saved); !errors.Is(err, ErrInvalidGroupMember) {
		t.Fatalf("a group in itself: %v", err)
	}
	err = s.EditMonitor(ctx, otherID, func(m *Monitor) error {
		m.Kind = "group"
		return nil
	})
	if !errors.Is(err, ErrNestedGroup) {
		t.Fatalf("a member made a group: %v", err)
	}

	check(s.DeleteMonitor(ctx, otherID))
	saved, err = s.Monitor(ctx, group.ID)
	check(err)
	if !slices.Equal(saved.MemberIDs, []int64{memberID}) {
		t.Fatalf("group members after deleting one: %v", saved.MemberIDs)
	}
	check(s.DeleteMonitor(ctx, group.ID))
	var rows int
	check(s.db.QueryRowContext(ctx, "select count(*) from monitor_group_members").Scan(&rows))
	if rows != 0 {
		t.Fatalf("%d membership rows remain after deleting the group", rows)
	}
}
