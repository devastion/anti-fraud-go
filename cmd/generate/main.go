// Command generate loads synthetic events into a new SQLite log and writes a manifest.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/devastion/anti-fraud-go/internal/gen"
	"github.com/devastion/anti-fraud-go/internal/pathguard"
	"github.com/devastion/anti-fraud-go/internal/sqlitestore"
	"github.com/devastion/anti-fraud-go/internal/state"
)

func main() {
	players := flag.Int("players", 1_000_000, "number of background players")
	events := flag.Int("events", 10_000_000, "total number of events")
	days := flag.Int("days", 90, "days of history")
	seed := flag.Uint64("seed", 42, "random seed")
	path := flag.String("db", os.Getenv("SQLITE_PATH"), "new SQLite database path (default $SQLITE_PATH)")
	manifest := flag.String("manifest", "manifest.json", "where to write the manifest")
	flag.Parse()
	if err := run(*path, *manifest, gen.Config{Players: *players, Events: *events, Days: *days, Seed: *seed, Now: time.Now()}); err != nil {
		slog.Error("generate failed", "err", err)
		os.Exit(1)
	}
}

func run(path, manifestPath string, cfg gen.Config) error {
	if path == "" {
		return fmt.Errorf("--db or SQLITE_PATH is required")
	}
	if err := pathguard.DatabaseDistinct(path, manifestPath); err != nil {
		return fmt.Errorf("unsafe manifest path: %w", err)
	}
	path, err := pathguard.Resolve(path)
	if err != nil {
		return err
	}
	checkDestination := func() error {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_, err := os.Lstat(path + suffix)
			if err == nil {
				return fmt.Errorf("destination exists: %s", path+suffix)
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	if err := checkDestination(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Dir(path), ".seed-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	tempPath := filepath.Join(dir, "events.db")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	db, err := sqlitestore.Open(ctx, tempPath)
	if err != nil {
		return err
	}
	defer db.Close()
	batch := make([]state.Event, 0, 2000)
	var count int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		inserted, err := db.InsertEvents(ctx, batch)
		if err != nil {
			return err
		}
		if len(inserted) != len(batch) {
			return fmt.Errorf("generated duplicate event")
		}
		count += int64(len(batch))
		batch = batch[:0]
		return nil
	}
	start := time.Now()
	m, err := gen.Generate(cfg, func(ev *state.Event) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch = append(batch, *ev)
		if len(batch) == cap(batch) {
			return flush()
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("generate: %w", err)
	}
	if err := flush(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Closing the last connection checkpoints WAL before publishing the database.
	if err := db.Close(); err != nil {
		return fmt.Errorf("close database: %w", err)
	}
	if _, err := os.Stat(tempPath + "-wal"); err == nil {
		return errors.New("database WAL remains after close")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(manifestPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("create manifest: %w", err)
	}
	_, writeErr := f.Write(append(data, '\n'))
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := checkDestination(); err != nil {
		return err
	}
	if err := os.Link(tempPath, path); err != nil {
		return fmt.Errorf("publish database: %w", err)
	}
	slog.Info("done", "events", count, "duration", time.Since(start), "manifest", manifestPath)
	return nil
}
