package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestImportRollback(t *testing.T) {
	for _, backend := range []Backend{SQLite, TursoSQLite} {
		t.Run(string(backend), func(t *testing.T) {
			ctx := t.Context()
			st, err := OpenBackend(ctx, backend, filepath.Join(t.TempDir(), "import.db"), "")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			data := ImportConfig{
				Monitors:    []Monitor{{ID: 42, Name: "site", Kind: "http", Target: "https://example.com", IntervalS: 60, TimeoutMs: 10000, RecoveryChecks: 1, RetryIntervalS: 60}},
				Channels:    []AlertChannel{{ID: 17, Kind: "webhook", URL: "https://example.com/notify"}},
				Assignments: map[int64][]int64{42: {17}},
				Pages:       []ImportPage{{Project: Project{Name: "Example", Slug: "example", Theme: "auto"}, Placements: []Placement{{MonitorID: 999}}}},
			}
			if err := st.Import(ctx, data, 1000); !errors.Is(err, ErrUnknownMonitor) {
				t.Fatalf("bad placement: %v", err)
			}
			data.Pages[0].Placements[0].MonitorID = 42
			if err := st.Import(ctx, data, 1000); err != nil {
				t.Fatalf("retry after rollback: %v", err)
			}
			if data.Pages[0].Placements[0].MonitorID != 42 {
				t.Fatal("source ID overwritten")
			}
		})
	}
}
