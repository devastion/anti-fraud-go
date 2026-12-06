package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestIndexPreservesCRLF(t *testing.T) {
	entry := archiveEntry{Name: "2025-01-02T000000Z-001.md", Markdown: "## 2025-01-02T00:00:00Z\r\noutput\r\n"}
	index, err := generateIndex([]archiveEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	var entries []archiveEntry
	payload := strings.TrimSuffix(strings.TrimPrefix(string(index), "window.BENCHMARK_RUNS = "), ";\n")
	if err := json.Unmarshal([]byte(payload), &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0] != entry {
		t.Fatalf("CRLF entry was not preserved: %#v", entries)
	}
}

func TestReindexDeterministicAndSafe(t *testing.T) {
	dir := t.TempDir()
	runs, lock := filepath.Join(dir, "runs"), filepath.Join(dir, "lock")
	if err := os.Mkdir(runs, 0755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"2025-01-02T000000Z-001.md": "## 2025-01-02T00:00:00Z\n</script>\u2028 &", "2025-01-01T000000Z-001.md": "## 2025-01-01T00:00:00Z\nfirst\n"} {
		if err := os.WriteFile(filepath.Join(runs, name), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := reindex(runs, lock, time.Second); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(filepath.Join(runs, "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(first, []byte("</script>")) || !bytes.HasPrefix(first, []byte("window.BENCHMARK_RUNS = ")) {
		t.Fatalf("unsafe index: %s", first)
	}
	var entries []archiveEntry
	payload := strings.TrimSuffix(strings.TrimPrefix(string(first), "window.BENCHMARK_RUNS = "), ";\n")
	if err := json.Unmarshal([]byte(payload), &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name != "2025-01-01T000000Z-001.md" || entries[1].Markdown != "## 2025-01-02T00:00:00Z\n</script>\u2028 &" {
		t.Fatalf("entries: %#v", entries)
	}
	if err := reindex(runs, lock, time.Second); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(filepath.Join(runs, "index.js"))
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("nondeterministic index: %v", err)
	}
	if err := os.WriteFile(filepath.Join(runs, "2025-01-03T000000Z-001.md"), []byte{0xff}, 0644); err != nil {
		t.Fatal(err)
	}
	if err := reindex(runs, lock, time.Second); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("invalid archive: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(runs, "index.js"))
	if err != nil || !bytes.Equal(first, after) {
		t.Fatalf("index changed after failure: %v", err)
	}
}

func TestIndexLeadingBlankLines(t *testing.T) {
	original := "\n \t\n## 2026-12-05T20:05:56Z\noriginal output\n"
	entries := []archiveEntry{
		{Name: "2026-12-05T200556Z-001.md", Markdown: original},
		{Name: "2026-12-05T200557Z-001.md", Markdown: "\n## 2026-12-05T20:05:56Z\nwrong header"},
		{Name: "2026-12-05T200558Z-001.md", Markdown: "\npreamble\n## 2026-12-05T20:05:58Z\n"},
	}
	index, err := generateIndex(entries)
	if err != nil {
		t.Fatal(err)
	}
	var got []archiveEntry
	payload := strings.TrimSuffix(strings.TrimPrefix(string(index), "window.BENCHMARK_RUNS = "), ";\n")
	if err := json.Unmarshal([]byte(payload), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != entries[0] || got[0].Markdown != original {
		t.Fatalf("entries: %#v", got)
	}
}

func TestRepositoryArchiveIndexFreshness(t *testing.T) {
	path := filepath.Join("..", "..", "benchmarks", "runs")
	generated, err := archiveIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	checkedIn, err := os.ReadFile(filepath.Join(path, "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(generated, checkedIn) {
		t.Fatal("benchmark archive index is stale; run the benchmark tool with --reindex")
	}
}

func TestInvalidTranscriptIsRetainedWithoutPublication(t *testing.T) {
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write([]byte{0xff}); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(dir, "runs")
	if _, err := appendLog(runs, filepath.Join(dir, "lock"), f, "ok", time.Now(), time.Second); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("invalid transcript: %v", err)
	}
	entries, err := os.ReadDir(runs)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected publication: %v %v", entries, err)
	}
}

func TestReindexCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	runs := filepath.Join(dir, logPath)
	if err := os.MkdirAll(runs, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runs, "2025-01-01T000000Z-001.md"), []byte("## 2025-01-01T00:00:00Z\nold"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelper$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "BENCH_TEST_HELPER=2")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("reindex: %v %s", err, output)
	}
	data, err := os.ReadFile(filepath.Join(runs, "index.js"))
	if err != nil || !bytes.Contains(data, []byte("2025-01-01T000000Z-001.md")) {
		t.Fatalf("index: %s %v", data, err)
	}
}

func TestIndexFailureKeepsPublishedRun(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	if err := os.Mkdir(runs, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runs, "2025-01-01T000000Z-001.md"), []byte{0xff}, 0644); err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(dir, "transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("captured"); err != nil {
		t.Fatal(err)
	}
	if _, err := appendLog(runs, filepath.Join(dir, "lock"), f, "ok", time.Now(), time.Second); err == nil {
		t.Fatal("expected index error")
	}
	files, err := filepath.Glob(filepath.Join(runs, "*.md"))
	if err != nil || len(files) != 2 {
		t.Fatalf("run missing: %v %v", files, err)
	}
}
