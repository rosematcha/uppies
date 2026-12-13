package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"uppies/internal/kuma"
	"uppies/internal/store"
)

func importKuma(args []string) int {
	flags := flag.NewFlagSet("import-kuma", flag.ContinueOnError)
	backend := flags.String("db-backend", os.Getenv("UPPIES_DB_BACKEND"), "destination database backend")
	path := flags.String("db", "uppies.db", "destination database file")
	apply := flags.Bool("apply", false, "write to an empty Uppies configuration (default: preview only)")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "usage: uppies import-kuma [flags] kuma.db|backup.json")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		flags.Usage()
		return 2
	}
	if err := runImport(context.Background(), flags.Arg(0), store.Backend(*backend), *path, *apply); err != nil {
		fmt.Fprintln(os.Stderr, "uppies: import-kuma:", err)
		return 1
	}
	return 0
}

func runImport(ctx context.Context, source string, backend store.Backend, path string, apply bool) error {
	data, err := kuma.Read(ctx, source)
	if err != nil {
		return err
	}
	if len(data.Monitors)+len(data.Pages)+len(data.Channels) == 0 {
		return errors.New("empty backup")
	}
	if !apply {
		dir, err := os.MkdirTemp("", "uppies-import-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		path = dir + string(os.PathSeparator) + "preview.db"
		backend = store.SQLite
	} else if backend == "" || backend == store.SQLite || backend == store.TursoSQLite {
		src, err := os.Stat(source)
		if err != nil {
			return err
		}
		dest, err := os.Stat(path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if dest != nil && os.SameFile(src, dest) {
			return errors.New("source and destination must differ")
		}
	}
	st, err := store.OpenBackend(ctx, backend, path, os.Getenv("UPPIES_DATABASE_URL"))
	if err != nil {
		return err
	}
	if err := errors.Join(st.Import(ctx, data, time.Now().UnixMilli()), st.Close()); err != nil {
		return err
	}
	placements := 0
	for _, p := range data.Pages {
		placements += len(p.Placements)
	}
	if !apply {
		fmt.Println("preview only. no destination changes. use -apply to import.")
	}
	fmt.Printf("%d monitors, %d channels, %d public pages, %d placements\n", len(data.Monitors), len(data.Channels), len(data.Pages), placements)
	for _, m := range data.Monitors {
		state := "active"
		if m.Paused {
			state = "paused"
		}
		fmt.Printf("monitor %d -> %s (%s)\n", m.ID, m.Kind, state)
	}
	fmt.Println("configuration only. history, incidents, maintenance and accounts are not copied.")
	return nil
}
