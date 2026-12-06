package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const command = "go test -run ^$ -bench . -benchmem ./internal/..."
const logPath = "benchmarks/runs"
const lockPath = "benchmarks/.runs.lock"

type capture struct {
	mu      sync.Mutex
	file    *os.File
	fileErr error
}

type stream struct {
	capture *capture
	out     io.Writer
	outErr  error
}

func (s *stream) Write(p []byte) (int, error) {
	c := s.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fileErr == nil {
		_, c.fileErr = writeAll(c.file, p)
	}
	if s.outErr == nil {
		_, s.outErr = writeAll(s.out, p)
	}
	return len(p), nil
}

func writeAll(w io.Writer, p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		n, err := w.Write(p)
		total += n
		p = p[n:]
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func acquireLock(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := os.Mkdir(path, 0700)
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for lock %s (if stale, remove it only after confirming no append is running)", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type indexError struct{ err error }

func (e *indexError) Error() string { return e.err.Error() }
func (e *indexError) Unwrap() error { return e.err }

func appendLog(path, lock string, transcript *os.File, status string, completed time.Time, timeout time.Duration) (string, error) {
	return appendLogWithMachine(path, lock, transcript, status, completed, timeout, machineLine())
}

func appendLogWithMachine(path, lock string, transcript *os.File, status string, completed time.Time, timeout time.Duration, machine string) (saved string, err error) {
	if err = os.MkdirAll(filepath.Dir(lock), 0755); err != nil {
		return "", err
	}
	if err = acquireLock(lock, timeout); err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, os.Remove(lock)) }()
	if err = os.MkdirAll(path, 0755); err != nil {
		return "", err
	}
	if _, err = transcript.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	data, err := io.ReadAll(transcript)
	if err != nil {
		return "", err
	}
	if !utf8.Valid(data) || !utf8.ValidString(status) {
		return "", errors.New("invalid UTF-8 in transcript or status")
	}
	max, count := 0, 0
	for _, b := range data {
		if b == '`' {
			count++
			if count > max {
				max = count
			}
		} else {
			count = 0
		}
	}
	fence := strings.Repeat("`", max+1)
	if len(fence) < 3 {
		fence = "```"
	}
	completed = completed.UTC().Truncate(time.Second)
	entry := fmt.Sprintf("## %s\n\nCommand: `%s`\n\nStatus: %s\n\n%s\n\n%s\n%s\n%s\n", completed.Format(time.RFC3339), command, status, machine, fence, data, fence)
	f, err := os.CreateTemp(path, ".run-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0644); err == nil {
		_, err = writeAll(f, []byte(entry))
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", err
	}
	base := completed.Format("2006-01-02T150405Z")
	for i := 1; i <= 999; i++ {
		name := filepath.Join(path, fmt.Sprintf("%s-%03d.md", base, i))
		err = os.Link(f.Name(), name)
		if err == nil {
			saved = name
			break
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	if saved == "" {
		return "", fmt.Errorf("all 999 filenames for %s are occupied", base)
	}
	if err = writeIndex(path); err != nil {
		return saved, &indexError{err}
	}
	return saved, nil
}

type archiveEntry struct {
	Name     string `json:"name"`
	Markdown string `json:"markdown"`
}

var archiveName = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{6}Z)-([0-9]{3})\.md$`)

func archiveTimestamp(name string) (time.Time, bool) {
	match := archiveName.FindStringSubmatch(name)
	if match == nil || match[2] == "000" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02T150405Z", match[1])
	return t, err == nil && t.Format("2006-01-02T150405Z") == match[1]
}

func generateIndex(entries []archiveEntry) ([]byte, error) {
	archive := make([]archiveEntry, 0, len(entries))
	for _, entry := range entries {
		timestamp, ok := archiveTimestamp(entry.Name)
		if !ok {
			continue
		}
		if !utf8.ValidString(entry.Markdown) {
			return nil, fmt.Errorf("invalid UTF-8 in archive file %q", entry.Name)
		}
		remaining := entry.Markdown
		var line string
		for {
			var more bool
			line, remaining, more = strings.Cut(remaining, "\n")
			if strings.TrimSpace(line) != "" || !more {
				break
			}
		}
		if strings.TrimSuffix(line, "\r") != "## "+timestamp.Format(time.RFC3339) {
			continue
		}
		archive = append(archive, entry)
	}
	sort.Slice(archive, func(i, j int) bool { return archive[i].Name < archive[j].Name })
	data, err := json.Marshal(archive)
	if err != nil {
		return nil, err
	}
	return append(append([]byte("window.BENCHMARK_RUNS = "), data...), ';', '\n'), nil
}

func archiveIndex(path string) ([]byte, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	var archive = make([]archiveEntry, 0)
	for _, entry := range entries {
		if _, ok := archiveTimestamp(entry.Name()); !ok || !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(path, entry.Name()))
		if err != nil {
			return nil, err
		}
		archive = append(archive, archiveEntry{entry.Name(), string(data)})
	}
	return generateIndex(archive)
}

func writeIndex(path string) (err error) {
	data, err := archiveIndex(path)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(path, ".index-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0644); err == nil {
		_, err = writeAll(f, data)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(path, "index.js"))
}

func reindex(path, lock string, timeout time.Duration) (err error) {
	if err = os.MkdirAll(filepath.Dir(lock), 0755); err != nil {
		return err
	}
	if err = acquireLock(lock, timeout); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(lock)) }()
	if err = os.MkdirAll(path, 0755); err != nil {
		return err
	}
	return writeIndex(path)
}

func run(out, diagnostic io.Writer) int {
	transcript, err := os.CreateTemp(".", ".benchmark-transcript-*")
	if err != nil {
		fmt.Fprintf(diagnostic, "capture setup: unsaved: %v\n", err)
		return 1
	}
	name := transcript.Name()
	fmt.Fprintf(diagnostic, "capturing transcript at %s\n", name)
	c := &capture{file: transcript}
	stdout := &stream{capture: c, out: out}
	stderr := &stream{capture: c, out: diagnostic}
	machine := machineLine()
	cmd := exec.Command("go", "test", "-run", "^$", "-bench", ".", "-benchmem", "./internal/...")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	runErr := cmd.Run()
	completed := time.Now().UTC()
	code := 0
	status := "success (exit 0)"
	if runErr != nil {
		code = 1
		var exit *exec.ExitError
		if errors.As(runErr, &exit) && exit.ExitCode() > 0 {
			code = exit.ExitCode()
		}
		status = fmt.Sprintf("failed (exit %d): %v", code, runErr)
	}
	var recordErr error
	if c.fileErr != nil {
		recordErr = fmt.Errorf("capture: unsaved: %w", c.fileErr)
	} else {
		var saved string
		saved, recordErr = appendLogWithMachine(logPath, lockPath, transcript, status, completed, 5*time.Second, machine)
		if saved != "" {
			var idxErr *indexError
			if errors.As(recordErr, &idxErr) {
				fmt.Fprintf(diagnostic, "%s saved; reindex needed: %v\n", saved, idxErr)
			} else {
				fmt.Fprintf(diagnostic, "saved: %s\n", saved)
			}
		}
		if recordErr != nil {
			if saved == "" {
				recordErr = fmt.Errorf("append: unsaved: %w", recordErr)
			} else {
				recordErr = fmt.Errorf("append: %w", recordErr)
			}
		}
	}
	if stdout.outErr != nil {
		recordErr = errors.Join(recordErr, fmt.Errorf("live stdout: %w", stdout.outErr))
	}
	if stderr.outErr != nil {
		recordErr = errors.Join(recordErr, fmt.Errorf("live stderr: %w", stderr.outErr))
	}
	if err := transcript.Close(); err != nil {
		recordErr = errors.Join(recordErr, fmt.Errorf("capture close: %w", err))
	}
	if recordErr != nil {
		fmt.Fprintf(diagnostic, "%v; transcript retained at %s\n", recordErr, name)
		if code == 0 {
			code = 1
		}
	} else if err := os.Remove(name); err != nil {
		fmt.Fprintf(diagnostic, "remove transcript %s: %v\n", name, err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

func main() {
	signal.Ignore(syscall.SIGPIPE)
	if len(os.Args) == 2 && os.Args[1] == "--reindex" {
		if err := reindex(logPath, lockPath, 5*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "reindex: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: bench [--reindex]")
		os.Exit(2)
	}
	os.Exit(run(os.Stdout, os.Stderr))
}
