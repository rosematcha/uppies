package main

import (
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uppies/internal/store"
)

func TestRunStopsWhenMonitorLoadingFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "uppies.db")
	st, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), "alter table monitors rename to unavailable")
	if closeErr := db.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- run("127.0.0.1:0", store.SQLite, path, "", "", "", false, nil, slog.Default())
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "no such table: monitors") {
			t.Fatalf("expected monitor load error, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server stayed up after the monitor engine stopped")
	}
}
