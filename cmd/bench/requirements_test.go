package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveNamesAndCompletionTime(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	lock := filepath.Join(dir, "lock")
	f, err := os.CreateTemp(dir, "transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("output"); err != nil {
		t.Fatal(err)
	}
	completed := time.Date(2024, 2, 29, 23, 59, 59, 999, time.UTC)
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	result := make(chan struct {
		name string
		err  error
	}, 1)
	go func() {
		name, err := appendLog(runs, lock, f, "ok", completed, time.Second)
		result <- struct {
			name string
			err  error
		}{name, err}
	}()
	time.Sleep(80 * time.Millisecond)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	first := <-result
	if first.err != nil || filepath.Base(first.name) != "2024-02-29T235959Z-001.md" {
		t.Fatalf("first: %+v", first)
	}
	name, err := appendLog(runs, lock, f, "ok", completed, time.Second)
	if err != nil || filepath.Base(name) != "2024-02-29T235959Z-002.md" {
		t.Fatalf("second: %s %v", name, err)
	}
	data, err := os.ReadFile(first.name)
	if err != nil || !bytes.HasPrefix(data, []byte("## 2024-02-29T23:59:59Z\n")) {
		t.Fatalf("header: %s %v", data, err)
	}
	for i := 3; i <= 999; i++ {
		if err := os.WriteFile(filepath.Join(runs, fmt.Sprintf("2024-02-29T235959Z-%03d.md", i)), []byte("occupied"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	name, err = appendLog(runs, lock, f, "ok", completed, time.Second)
	if err == nil || name != "" || !strings.Contains(err.Error(), "999") {
		t.Fatalf("exhaustion: %q %v", name, err)
	}
	after, err := os.ReadFile(first.name)
	if err != nil || !bytes.Equal(data, after) {
		t.Fatalf("overwritten: %v", err)
	}
}

func TestIndexSkipsInvalidNamesHeadersAndNonregular(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"2024-02-29T120000Z-001.md": "## 2024-02-29T12:00:00Z\ngood",
		"2023-02-29T120000Z-001.md": "## 2023-02-29T12:00:00Z\nbad date",
		"2024-02-29T120000Z-000.md": "## 2024-02-29T12:00:00Z\nbad sequence",
		"2024-02-29T120000Z-002.md": "## 2024-02-29T12:00:01Z\nbad header",
		"other.md":                  string([]byte{0xff}),
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "2024-02-29T120000Z-003.md"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "2024-02-29T120000Z-001.md"), filepath.Join(dir, "2024-02-29T120000Z-004.md")); err != nil {
		t.Fatal(err)
	}
	if err := writeIndex(dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := generateIndex([]archiveEntry{{"2024-02-29T120000Z-001.md", files["2024-02-29T120000Z-001.md"]}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("index %s want %s", got, want)
	}
}

func TestRunReportsSavedIndexFailure(t *testing.T) {
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err := os.WriteFile("go", []byte("#!/bin/sh\nprintf captured\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.MkdirAll(logPath, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logPath, "2020-01-01T000000Z-001.md"), []byte{0xff}, 0644); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(logPath, "index.js")
	if err := os.WriteFile(index, []byte("previous"), 0644); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	if code := run(&out, &diag); code != 1 {
		t.Fatalf("code %d: %s", code, &diag)
	}
	if !strings.Contains(diag.String(), " saved; reindex needed:") || !strings.Contains(diag.String(), "transcript retained") {
		t.Fatalf("diagnostic: %s", &diag)
	}
	entries, err := os.ReadDir(logPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if strings.Contains(diag.String(), filepath.Join(logPath, entry.Name())+" saved;") {
			found = true
		}
	}
	if !found {
		t.Fatalf("saved filename absent: %s", &diag)
	}
	data, err := os.ReadFile(index)
	if err != nil || string(data) != "previous" {
		t.Fatalf("index changed: %q %v", data, err)
	}
}
