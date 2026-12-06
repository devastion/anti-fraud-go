package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken") }

func TestRun(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	for _, tc := range []struct {
		name string
		exit int
	}{{"success", 0}, {"failure", 7}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			old, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Chdir(dir); err != nil {
				t.Fatal(err)
			}
			defer os.Chdir(old)
			stub := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > args\nprintf 'stdout\\n````\\n'\nprintf 'stderr-no-newline' >&2\nexit %d\n", tc.exit)
			if err = os.WriteFile("go", []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			var out, diag bytes.Buffer
			if got := run(&out, &diag); got != tc.exit {
				t.Fatalf("exit %d, diagnostics %s", got, diag.String())
			}
			args, err := os.ReadFile("args")
			if err != nil {
				t.Fatal(err)
			}
			if string(args) != "test\n-run\n^$\n-bench\n.\n-benchmem\n./internal/...\n" {
				t.Fatalf("args %q", args)
			}
			files, err := filepath.Glob(filepath.Join(logPath, "*.md"))
			if err != nil || len(files) != 1 {
				t.Fatalf("archive files %v: %v", files, err)
			}
			data, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{"stdout", "stderr-no-newline", "`````", command, fmt.Sprintf("exit %d", tc.exit)} {
				if !strings.Contains(string(data), s) {
					t.Errorf("missing %q in %s", s, data)
				}
			}
			if !strings.Contains(out.String(), "stdout") || strings.Contains(out.String(), "stderr-no-newline") || !strings.Contains(diag.String(), "stderr-no-newline") || strings.Contains(diag.String(), "stdout") {
				t.Errorf("stdout %q stderr %q", out.String(), diag.String())
			}
		})
	}
}

func TestCaptureErrors(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "capture")
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c := &capture{file: f}
	s := &stream{capture: c, out: &out}
	if n, err := s.Write([]byte("data")); n != 4 || err != nil || c.fileErr == nil || out.String() != "data" {
		t.Fatalf("capture: %d %v %v %q", n, err, c.fileErr, out.String())
	}
	f, err = os.CreateTemp(t.TempDir(), "capture")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c = &capture{file: f}
	s = &stream{capture: c, out: brokenWriter{}}
	s.Write([]byte("data"))
	if s.outErr == nil {
		t.Fatal("missing output error")
	}
}

func TestAppendLockAndErrors(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	lock := filepath.Join(dir, "lock")
	transcript := func() *os.File {
		f, err := os.CreateTemp(dir, "transcript")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.WriteString("hello"); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := transcript()
	defer f.Close()
	if err := os.Mkdir(lock, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := appendLog(log, lock, f, "ok", time.Now(), time.Millisecond); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale lock: %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := appendLog(f.Name(), lock, f, "ok", time.Now(), time.Second); err == nil {
		t.Fatal("expected append error")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		f := transcript()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer f.Close()
			_, err := appendLog(log, lock, f, "ok", time.Now(), time.Second)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(log, "*.md"))
	if err != nil || len(files) != 8 {
		t.Fatalf("entries: %v %v", files, err)
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil || !strings.Contains(string(b), "hello") {
			t.Fatalf("entry: %s %v", b, err)
		}
	}
}

func TestWriteAll(t *testing.T) {
	if _, err := writeAll(io.Discard, []byte("ok")); err != nil {
		t.Fatal(err)
	}
}
