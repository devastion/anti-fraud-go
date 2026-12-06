package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type environmentChangingWriter struct{}

func (environmentChangingWriter) Write(p []byte) (int, error) {
	return len(p), os.Setenv("BENCH_HOST_CPU_MODEL", "after launch")
}

func TestMachineSnapshotBeforeBenchmark(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if err := os.WriteFile("go", []byte("#!/bin/sh\nprintf 'benchmark output\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("BENCH_HOST_CPU_MODEL", "before launch")
	var diagnostic bytes.Buffer
	if code := run(environmentChangingWriter{}, &diagnostic); code != 0 {
		t.Fatalf("exit %d: %s", code, diagnostic.String())
	}
	files, err := filepath.Glob(filepath.Join(logPath, "*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("reports: %v, %v", files, err)
	}
	report, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("BENCH_HOST_CPU_MODEL") != "after launch" || !strings.Contains(string(report), `"cpu_model":"before launch"`) || strings.Contains(string(report), `"cpu_model":"after launch"`) {
		t.Fatalf("snapshot not preserved: %s", report)
	}
}

func TestGoSettings(t *testing.T) {
	tests := []struct {
		name    string
		parse   func(string) *string
		valid   []string
		invalid []string
	}{
		{"gomaxprocs", goMaxProcs, []string{"1", "+2", "1048576"}, []string{"", "0", "-1", "1048577", "tokenABC123", "1.5", "99999999999999999999"}},
		{"gogc", goGC, []string{"off", "0", "200", "-1", "+100", "2147483647", "-2147483648"}, []string{"", "secret123", "100MiB", "1.5", "2147483648", "-2147483649"}},
		{"gomemlimit", goMemLimit, []string{"off", "0", "10B", "2KiB", "1100MiB", "1GiB", "1TiB", "9223372036854775807"}, []string{"", "secretABC123", "1MB", "1.5GiB", "-1", "8EiB", "9223372036854775808", "8388608TiB"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, value := range tc.valid {
				if got := tc.parse(value); got == nil || *got != value {
					t.Errorf("valid %q: %v", value, got)
				}
			}
			for _, value := range tc.invalid {
				if got := tc.parse(value); got != nil {
					t.Errorf("invalid %q: %q", value, *got)
				}
			}
		})
	}
}

func TestBoundedTextUnicode(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		valid       bool
	}{
		{"unicode letters", "プロセッサ α", true},
		{"format", "cpu\u200dmodel", false},
		{"direction override", "cpu\u202emodel", false},
		{"line separator", "cpu\u2028model", false},
		{"paragraph separator", "cpu\u2029model", false},
		{"control", "cpu\u0085model", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := boundedText(tc.value, 256); (got != nil) != tc.valid {
				t.Fatalf("boundedText(%q) = %v", tc.value, got)
			}
		})
	}
	t.Setenv("BENCH_HOST_CPU_MODEL", "cpu\u200dmodel")
	t.Setenv("BENCH_HOST_OS", "os\u2028name")
	t.Setenv("BENCH_HOST_ARCH", "arch\u2029name")
	m := collectMachine()
	if m.Host.CPUModel != nil || m.Host.OS != nil || m.Host.Arch != nil || cpuModel("model name: cpu\u200dmodel\n") != nil {
		t.Fatalf("unsafe text recorded: %+v", m)
	}
}

func TestMachineInputs(t *testing.T) {
	t.Setenv("BENCH_HOST_CPU_MODEL", "test CPU")
	t.Setenv("BENCH_HOST_LOGICAL_CPUS", "8")
	t.Setenv("BENCH_HOST_RAM_MIB", "-1")
	t.Setenv("BENCH_HOST_OS", "bad\nline")
	t.Setenv("BENCH_HOST_ARCH", strings.Repeat("a", 129))
	t.Setenv("GOGC", "credentialABC123")
	t.Setenv("GOMAXPROCS", "credentialABC123")
	t.Setenv("GOMEMLIMIT", "credentialABC123")
	m := collectMachine()
	if m.Host.CPUModel == nil || *m.Host.CPUModel != "test CPU" || m.Host.LogicalCPUs == nil || *m.Host.LogicalCPUs != 8 || m.Host.RAMMiB != nil || m.Host.OS != nil || m.Host.Arch != nil || m.Settings.GOGC != nil || m.Settings.GOMAXPROCS != nil || m.Settings.GOMEMLIMIT != nil {
		t.Fatalf("metadata: %+v", m)
	}
	if cpuModel("processor: 0\n") != nil || readBounded(filepath.Join(t.TempDir(), "missing"), 10) != "" {
		t.Fatal("unavailable metadata")
	}
	if cpuMax("max 100000") == nil || *cpuMax("max 100000") != "max 100000" || cpuMax("garbage") != nil || memoryMax("max\n") == nil || memoryMax("0ops") != nil {
		t.Fatal("cgroup limits")
	}
}
func TestCgroupHierarchy(t *testing.T) {
	mount := "29 23 0:26 /parent /sys/fs/cgroup rw - cgroup2 cgroup rw"
	if got := cgroupDir("0::/parent/child\n", mount); got != "/sys/fs/cgroup/child" {
		t.Fatal(got)
	}
	for _, group := range []string{"0::/parent2/child", "0::/parent/../secret", "1:cpu:/parent"} {
		if got := cgroupDir(group, mount); got != "" {
			t.Fatalf("%q: %q", group, got)
		}
	}
}
func TestCgroupMountLayouts(t *testing.T) {
	const cgroup = "0::/parent/child\n"
	const base = "29 23 0:26 /parent /sys/fs/cgroup rw - cgroup2 cgroup rw\n"
	for _, tc := range []struct {
		name, mounts, want string
	}{
		{"normal", "1 99 0:1 / / rw - rootfs rootfs rw\n" + strings.Replace(base, "29 23", "29 1", 1), "/sys/fs/cgroup/child"},
		{"ancestor overmounted", "23 99 0:1 / /sys rw - sysfs sysfs rw\n" + base + "30 99 0:27 / /sys rw - tmpfs tmpfs rw\n", ""},
		{"same mount overmounted", base + "30 23 0:27 / /sys/fs/cgroup rw - tmpfs tmpfs rw\n", ""},
		{"target overmounted", base + "30 29 0:27 / /sys/fs/cgroup/child rw - tmpfs tmpfs rw\n", ""},
		{"unrelated child mount", base + "30 29 0:27 / /sys/fs/cgroup/other rw - tmpfs tmpfs rw\n", "/sys/fs/cgroup/child"},
		{"ambiguous cgroup mounts", base + "30 23 0:26 / /alternate rw - cgroup2 cgroup rw\n", ""},
		{"escaped mount", "29 23 0:26 /parent /sys/fs/cgroup\\040space rw - cgroup2 cgroup rw\n", "/sys/fs/cgroup space/child"},
		{"malformed mount", base + "not a mount\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cgroupDir(cgroup, tc.mounts); got != tc.want {
				t.Fatalf("cgroupDir = %q, want %q", got, tc.want)
			}
		})
	}
	if got := cgroupDir("0::/parent/child space\n", base+"30 29 0:27 / /sys/fs/cgroup/child\\040space rw - tmpfs tmpfs rw\n"); got != "" {
		t.Fatalf("escaped shadow: %q", got)
	}
	if got := cgroupDir("0::/parent/child\n0::/parent/other\n", base); got != "" {
		t.Fatalf("duplicate hierarchy: %q", got)
	}
}

func TestCgroupFileMountShadows(t *testing.T) {
	dir := t.TempDir()
	for name, value := range map[string]string{"cpu.max": "100000 100000\n", "memory.max": "1048576\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := fmt.Sprintf("29 23 0:26 / %s rw - cgroup2 cgroup rw\n", dir)
	for _, tc := range []struct {
		name, shadow string
		cpu, memory  bool
	}{
		{"no shadows", "", true, true},
		{"cpu shadow", "cpu.max", false, true},
		{"memory shadow", "memory.max", true, false},
		{"unrelated file", "other", true, true},
		{"both shadows", "both", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mounts := base
			if tc.shadow != "" && tc.shadow != "both" {
				mounts += fmt.Sprintf("30 29 0:27 /source %s rw - tmpfs tmpfs rw\n", filepath.Join(dir, tc.shadow))
			}
			if tc.shadow == "both" {
				mounts += fmt.Sprintf("30 29 0:27 /source %s rw - tmpfs tmpfs rw\n", filepath.Join(dir, "cpu.max"))
				mounts += fmt.Sprintf("31 29 0:27 /source %s rw - tmpfs tmpfs rw\n", filepath.Join(dir, "memory.max"))
			}
			cpu, memory := cgroupLimits("0::/\n", mounts)
			if (cpu != nil) != tc.cpu || (memory != nil) != tc.memory {
				t.Fatalf("limits = %v, %v", cpu, memory)
			}
			if cpu != nil && *cpu != "100000 100000" || memory != nil && *memory != "1048576" {
				t.Fatalf("incorrect limits = %v, %v", cpu, memory)
			}
		})
	}
}

func TestMachineReportAndReindex(t *testing.T) {
	hostile := "CPU ` [click](https://example.invalid) `"
	t.Setenv("BENCH_HOST_CPU_MODEL", hostile)
	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "transcript")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	transcript := "first\r\n````\nlast"
	if _, err = f.WriteString(transcript); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(dir, "runs")
	lock := filepath.Join(dir, "lock")
	name, err := appendLog(runs, lock, f, "ok", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	report, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var machine machineV1
	var line string
	for _, l := range strings.Split(string(report), "\n") {
		if strings.HasPrefix(l, "Machine-v1: ") {
			line = strings.TrimPrefix(l, "Machine-v1: ")
		}
	}
	if len(line) < 2 || line[0] != '`' || line[len(line)-1] != '`' || strings.Contains(line[1:len(line)-1], "`") {
		t.Fatalf("not a single inline code span: %q", line)
	}
	if !strings.Contains(line, `\u0060`) {
		t.Fatalf("missing backtick escape: %q", line)
	}
	if err := json.Unmarshal([]byte(line[1:len(line)-1]), &machine); err != nil || machine.Version != 1 || machine.Host.CPUModel == nil || *machine.Host.CPUModel != hostile {
		t.Fatalf("machine %q: %v", line, err)
	}
	if !strings.Contains(string(report), "`````\n"+transcript+"\n`````") {
		t.Fatalf("transcript changed: %q", report)
	}
	if err := reindex(runs, lock, time.Second); err != nil {
		t.Fatal(err)
	}
	index, err := os.ReadFile(filepath.Join(runs, "index.js"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []archiveEntry
	if err = json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimPrefix(string(index), "window.BENCHMARK_RUNS = "), ";\n")), &entries); err != nil || len(entries) != 1 || entries[0].Markdown != string(report) {
		t.Fatalf("index: %v %#v", err, entries)
	}
}
