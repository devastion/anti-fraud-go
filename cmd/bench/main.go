package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

const command = "go test -run ^$ -bench . -benchmem ./internal/..."
const logPath = "BENCHMARK_RUNS.md"
const lockPath = "BENCHMARK_RUNS.md.lock"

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

func appendLog(path, lock string, transcript *os.File, status string, timeout time.Duration) (err error) {
	if err = acquireLock(lock, timeout); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(lock)) }()
	if _, err = transcript.Seek(0, io.SeekStart); err != nil {
		return err
	}
	max, run := 0, 0
	buf := make([]byte, 32768)
	for {
		n, readErr := transcript.Read(buf)
		for _, b := range buf[:n] {
			if b == '`' {
				run++
				if run > max {
					max = run
				}
			} else {
				run = 0
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if _, err = transcript.Seek(0, io.SeekStart); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, f.Truncate(info.Size()))
		}
	}()
	fence := strings.Repeat("`", max+1)
	if len(fence) < 3 {
		fence = "```"
	}
	_, err = fmt.Fprintf(f, "\n## %s\n\nCommand: `%s`\n\nStatus: %s\n\n%s\n", time.Now().UTC().Format(time.RFC3339), command, status, fence)
	if err != nil {
		return err
	}
	if _, err = io.Copy(f, transcript); err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "\n%s\n", fence)
	return err
}

func run(out, diagnostic io.Writer) int {
	transcript, err := os.CreateTemp(".", ".benchmark-transcript-*")
	if err != nil {
		fmt.Fprintf(diagnostic, "capture setup: %v\n", err)
		return 1
	}
	name := transcript.Name()
	c := &capture{file: transcript}
	stdout := &stream{capture: c, out: out}
	stderr := &stream{capture: c, out: diagnostic}
	cmd := exec.Command("go", "test", "-run", "^$", "-bench", ".", "-benchmem", "./internal/...")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	runErr := cmd.Run()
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
		recordErr = fmt.Errorf("capture: %w", c.fileErr)
	} else {
		recordErr = appendLog(logPath, lockPath, transcript, status, 5*time.Second)
		if recordErr != nil {
			recordErr = fmt.Errorf("append: %w", recordErr)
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
	os.Exit(run(os.Stdout, os.Stderr))
}
