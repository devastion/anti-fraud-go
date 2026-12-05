package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/devastion/anti-fraud-go/internal/gen"
	"github.com/devastion/anti-fraud-go/internal/sqlitestore"
	"github.com/devastion/anti-fraud-go/internal/state"
)

func TestRunRefusesExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	original := []byte("existing data")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(path, filepath.Join(t.TempDir(), "manifest.json"), gen.Config{}); err == nil {
		t.Fatal("expected refusal")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("existing database changed: %q", got)
	}
}

func TestRunRejectsManifestAliasesAndPreservesFiles(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		t.Run(suffix, func(t *testing.T) {
			d := t.TempDir()
			db := filepath.Join(d, "events.db")
			manifest := db + suffix
			if err := run(db, manifest, gen.Config{}); err == nil {
				t.Fatal("expected alias rejection")
			}
			if _, err := os.Lstat(db); !os.IsNotExist(err) {
				t.Fatalf("database created: %v", err)
			}
		})
	}
}

func TestRunFailureLeavesNoDatabase(t *testing.T) {
	d := t.TempDir()
	db := filepath.Join(d, "events.db")
	if err := run(db, filepath.Join(d, "manifest"), gen.Config{}); err == nil {
		t.Fatal("expected invalid config")
	}
	if _, err := os.Lstat(db); !os.IsNotExist(err) {
		t.Fatalf("partial database visible: %v", err)
	}
}

func TestRunRefusesExistingManifest(t *testing.T) {
	d := t.TempDir()
	db := filepath.Join(d, "events.db")
	m := filepath.Join(d, "manifest")
	if err := os.WriteFile(m, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := gen.Config{Players: 2000, Events: 30000, Days: 90, Seed: 7, Now: time.Now()}
	if err := run(db, m, cfg); err == nil {
		t.Fatal("expected refusal")
	}
	got, err := os.ReadFile(m)
	if err != nil || string(got) != "keep" {
		t.Fatalf("manifest changed: %q %v", got, err)
	}
	if _, err := os.Lstat(db); !os.IsNotExist(err) {
		t.Fatalf("database published: %v", err)
	}
}

func TestRunPublishesCompleteDatabase(t *testing.T) {
	d := t.TempDir()
	db := filepath.Join(d, "events.db")
	m := filepath.Join(d, "manifest")
	cfg := gen.Config{Players: 2000, Events: 30000, Days: 90, Seed: 7, Now: time.Now()}
	if err := run(db, m, cfg); err != nil {
		t.Fatal(err)
	}
	s, err := sqlitestore.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := 0
	err = s.StreamEvents(context.Background(), 0, func(_ int64, _ *state.Event) error { n++; return nil })
	if err != nil || n != cfg.Events {
		t.Fatalf("events=%d err=%v", n, err)
	}
	if _, err := gen.ReadManifest(m); err != nil {
		t.Fatal(err)
	}
}

func TestRunRefusesExistingSidecar(t *testing.T) {
	d := t.TempDir()
	db := filepath.Join(d, "events.db")
	wal := db + "-wal"
	if err := os.WriteFile(wal, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(db, filepath.Join(d, "manifest"), gen.Config{}); err == nil {
		t.Fatal("expected refusal")
	}
	got, err := os.ReadFile(wal)
	if err != nil || string(got) != "keep" {
		t.Fatalf("sidecar changed: %q %v", got, err)
	}
}
