package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotCannotAliasDatabase(t *testing.T) {
	d := t.TempDir()
	db := filepath.Join(d, "events.db")
	if err := os.WriteFile(db, []byte("log"), 0600); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(d, "snapshot")
	if err := os.Symlink(db, snap+".tmp"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SQLITE_PATH", db)
	t.Setenv("SNAPSHOT_PATH", snap)
	if _, err := loadConfig(); err == nil {
		t.Fatal("accepted snapshot tmp alias")
	}
}
