package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type shortWriter struct{ bytes.Buffer }

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return w.Buffer.Write(p)
}

type stoppedWriter struct{}

func (stoppedWriter) Write([]byte) (int, error) { return 0, nil }
func TestInterruptedWrites(t *testing.T) {
	w := new(shortWriter)
	if _, err := writeAll(w, []byte("abc")); err != nil || w.String() != "abc" {
		t.Fatalf("short writes: %q %v", w.String(), err)
	}
	if _, err := writeAll(stoppedWriter{}, []byte("x")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("stalled write: %v", err)
	}
}
func TestMainHelper(t *testing.T) {
	switch os.Getenv("BENCH_TEST_HELPER") {
	case "1":
		os.Args = os.Args[:1]
		main()
	case "2":
		os.Args = []string{os.Args[0], "--reindex"}
		main()
	case "3":
		os.Args = os.Args[:1]
		main()
	}
}

func TestClosedStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte("#!/bin/sh\nprintf 'first stdout\\n'\nprintf 'second stderr\\n' >&2\nprintf 'last stdout\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "BENCH_TEST_HELPER=1", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = w
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if closeErr := w.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit: %v stderr: %s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "live stdout:") || !strings.Contains(stderr.String(), "second stderr") {
		t.Fatalf("stderr: %s", stderr.String())
	}
	files, err := filepath.Glob(filepath.Join(dir, logPath, "*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("archive files %v: %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"first stdout", "second stderr", "last stdout"} {
		if !strings.Contains(string(b), s) {
			t.Fatalf("missing %q in %s", s, b)
		}
	}
}

func TestSuccessiveRunsPreserveHistory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err = os.WriteFile("go", []byte("#!/bin/sh\nprintf 'run output\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err = os.MkdirAll(logPath, 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(logPath, "old.md"), []byte("existing history\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if code := run(io.Discard, io.Discard); code != 0 {
			t.Fatalf("run %d: %d", i, code)
		}
	}
	files, err := filepath.Glob(filepath.Join(logPath, "*.md"))
	if err != nil || len(files) != 3 {
		t.Fatalf("history: %v %v", files, err)
	}
	b, err := os.ReadFile(filepath.Join(logPath, "old.md"))
	if err != nil || string(b) != "existing history\n" {
		t.Fatalf("old history: %s %v", b, err)
	}
	index, err := os.ReadFile(filepath.Join(logPath, "index.js"))
	if err != nil || strings.Count(string(index), "run output") != 2 {
		t.Fatalf("index: %s %v", index, err)
	}
}

func TestRunAppendFailureRetainsTranscript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err = os.WriteFile("go", []byte("#!/bin/sh\nprintf retained\nexit 9\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err = os.MkdirAll(filepath.Dir(logPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(logPath, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	if code := run(&out, &diag); code != 9 {
		t.Fatalf("exit %d: %s", code, diag.String())
	}
	if !strings.Contains(diag.String(), "append:") {
		t.Fatalf("diagnostic %q", diag.String())
	}
	files, err := filepath.Glob(".benchmark-transcript-*")
	if err != nil || len(files) != 1 {
		t.Fatalf("transcripts %v %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil || string(b) != "retained" {
		t.Fatalf("transcript %q %v", b, err)
	}
}
