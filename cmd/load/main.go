package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const results = "load/results"
const countScript = `import sqlite3, sys
con = sqlite3.connect("file:/data/events.sqlite?mode=ro", uri=True)
prefix = "lt-" + sys.argv[1] + "."
print(con.execute("SELECT count(*) FROM events WHERE substr(event_id, 1, ?) = ?", (len(prefix), prefix)).fetchone()[0])`

var runIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
var digitsPattern = regexp.MustCompile(`^[0-9]+$`)

func parseRun(r io.Reader, expected string) (string, string, error) {
	var id, accepted string
	s := bufio.NewScanner(r)
	for s.Scan() {
		line := s.Text()
		switch {
		case strings.HasPrefix(line, "RUN_ID="):
			id = strings.TrimPrefix(line, "RUN_ID=")
		case strings.HasPrefix(line, "ACCEPTED="):
			accepted = strings.TrimPrefix(line, "ACCEPTED=")
		default:
			return "", "", errors.New("invalid run.env line")
		}
	}
	if err := s.Err(); err != nil {
		return "", "", err
	}
	if !runIDPattern.MatchString(id) || !digitsPattern.MatchString(accepted) {
		return "", "", errors.New("invalid run ID or accepted count")
	}
	if expected != "" && expected != id {
		return "", "", errors.New("run ID does not match current run")
	}
	return id, accepted, nil
}
func command(args ...string) (string, error) {
	c := exec.Command("docker", args...)
	c.Stderr = os.Stderr
	b, err := c.Output()
	return strings.TrimRight(string(b), "\n"), err
}
func lost() error {
	f, err := os.Open(filepath.Join(results, "run.env"))
	if err != nil {
		return err
	}
	defer f.Close()
	id, accepted, err := parseRun(f, os.Getenv("RUN_ID"))
	if err != nil {
		return err
	}
	stored, err := command("compose", "--profile", "load", "run", "--rm", "--no-deps", "-T", "count", "python", "-c", countScript, id)
	if err != nil {
		return err
	}
	if stored != accepted {
		return fmt.Errorf("lost-event check: FAIL (k6 accepted %s, SQLite has %s for run %s)", accepted, stored, id)
	}
	fmt.Printf("lost-event check: ok (k6 accepted %s, SQLite has %s for run %s)\n", accepted, stored, id)
	return nil
}
func metrics() (map[string]float64, error) {
	c := http.Client{Timeout: 10 * time.Second}
	resp, err := c.Get("http://localhost:8080/metrics")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("metrics: %s", resp.Status)
	}
	m := map[string]float64{}
	s := bufio.NewScanner(resp.Body)
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) >= 2 {
			if n, err := strconv.ParseFloat(f[1], 64); err == nil {
				m[f[0]] = n
			}
		}
	}
	return m, s.Err()
}
func lifecycle(id string) (string, error) {
	return command("inspect", "-f", "{{.Name}} restarts={{.RestartCount}} started={{.State.StartedAt}} oom={{.State.OOMKilled}}", id)
}
func lifecycleOK(before, after string) bool {
	return before == after && !strings.Contains(after, "oom=true")
}
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	var e *exec.ExitError
	if errors.As(err, &e) && e.ExitCode() > 0 {
		return e.ExitCode()
	}
	return 1
}
func status(ok bool) string {
	if ok {
		return "pass"
	}
	return "FAIL"
}
func load() (int, error) {
	id := os.Getenv("RUN_ID")
	if id == "" {
		id = strconv.FormatInt(time.Now().Unix(), 10)
	}
	if !runIDPattern.MatchString(id) {
		return 1, errors.New("invalid run ID (use letters, digits, underscores or hyphens)")
	}
	os.Setenv("RUN_ID", id)
	duration := os.Getenv("DURATION")
	if duration == "" {
		duration = "10m"
	}
	os.Setenv("DURATION", duration)
	if err := os.MkdirAll(results, 0777); err != nil {
		return 1, err
	}
	if err := os.Chmod(results, 0777); err != nil {
		return 1, err
	}
	for _, name := range []string{"run.env", "table.txt"} {
		if err := os.Remove(filepath.Join(results, name)); err != nil && !os.IsNotExist(err) {
			return 1, err
		}
	}
	ids, err := command("compose", "ps", "-q", "app")
	if err != nil {
		return 1, err
	}
	containers := strings.Fields(ids)
	if len(containers) != 1 {
		return 1, errors.New("app must be running first (make up)")
	}
	before, err := metrics()
	if err != nil {
		return 1, err
	}
	lifeBefore, err := lifecycle(containers[0])
	if err != nil {
		return 1, err
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	var peakRSS, peakQueue float64
	var sampled bool
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				m, e := metrics()
				if e == nil {
					sampled = true
					if m["process_resident_memory_bytes"] > peakRSS {
						peakRSS = m["process_resident_memory_bytes"]
					}
					if m["ingest_queue_depth"] > peakQueue {
						peakQueue = m["ingest_queue_depth"]
					}
				}
				_ = os.WriteFile(filepath.Join(results, "peaks.env"), []byte(fmt.Sprintf("PEAK_RSS=%.0f\nPEAK_QUEUE=%.0f\n", peakRSS, peakQueue)), 0666)
			}
		}
	}()
	c := exec.Command("docker", "compose", "--profile", "load", "run", "--rm", "k6")
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Stdin = os.Stdin
	k6 := exitStatus(c.Run())
	close(done)
	<-stopped
	lostOK := false
	if _, err := os.Stat(filepath.Join(results, "run.env")); err == nil {
		if err := lost(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		} else {
			lostOK = true
		}
	} else {
		fmt.Fprintln(os.Stderr, "lost-event check: unavailable (k6 did not produce run.env)")
	}
	lifeAfter, err := lifecycle(containers[0])
	if err != nil {
		return 1, err
	}
	lifeOK := lifecycleOK(lifeBefore, lifeAfter)
	if !lifeOK {
		fmt.Printf("container check: FAIL\nbefore:\n%s\nafter:\n%s\n", lifeBefore, lifeAfter)
	}
	after, err := metrics()
	if err != nil {
		return 1, err
	}
	peakQueueText := "?"
	if sampled {
		peakQueueText = strconv.FormatFloat(peakQueue, 'f', 0, 64)
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "\n== results (run %s, %s) ==\n", id, duration)
	if b, e := os.ReadFile(filepath.Join(results, "table.txt")); e == nil {
		out.Write(b)
	}
	row := func(label, value string) { fmt.Fprintf(&out, "%-44s  %s\n", label, value) }
	row("app RSS now / peak", fmt.Sprintf("%d MiB / %d MiB", int64(after["process_resident_memory_bytes"])/1048576, int64(peakRSS)/1048576))
	row("ingest queue depth peak", peakQueueText+" events")
	mean := "n/a"
	if after["flush_duration_seconds_count"] > 0 {
		mean = fmt.Sprintf("%.2f ms", 1000*after["flush_duration_seconds_sum"]/after["flush_duration_seconds_count"])
	}
	row("flushes / mean flush latency", fmt.Sprintf("%g / %s", after["flush_duration_seconds_count"], mean))
	row("late events (>5 min) during run", fmt.Sprintf("%g", after["late_events_total"]-before["late_events_total"]))
	row("server-side duplicates during run", fmt.Sprintf("%g", after["duplicate_events_total"]-before["duplicate_events_total"]))
	row("snapshots during run / last writer pause", fmt.Sprintf("%g / %.0f ms", after["snapshots_total"]-before["snapshots_total"], 1000*after["snapshot_pause_seconds"]))
	k6Text := status(k6 == 0)
	if k6 != 0 {
		k6Text = fmt.Sprintf("FAIL (exit %d)", k6)
	}
	row("k6 thresholds", k6Text)
	row("lost-event check", status(lostOK))
	row("no restart / OOM kill (app)", status(lifeOK))
	fmt.Print(out.String())
	if err := os.WriteFile(filepath.Join(results, "results.txt"), out.Bytes(), 0666); err != nil {
		return 1, err
	}
	if k6 != 0 {
		return k6, nil
	}
	if !lostOK || !lifeOK {
		return 1, nil
	}
	return 0, nil
}
func main() {
	if len(os.Args) == 2 && os.Args[1] == "--check-lost" {
		if err := lost(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: load [--check-lost]")
		os.Exit(1)
	}
	code, err := load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(code)
}
