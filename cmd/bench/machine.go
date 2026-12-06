package main

import (
	"encoding/json"
	"io"
	"math"
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type machineV1 struct {
	Version int `json:"version"`
	Runtime struct {
		GoVersion   string  `json:"go_version"`
		OS          string  `json:"os"`
		Arch        string  `json:"arch"`
		LogicalCPUs int     `json:"logical_cpus"`
		CPUModel    *string `json:"cpu_model"`
	} `json:"runtime"`
	Cgroup struct {
		CPUMax    *string `json:"cpu_max"`
		MemoryMax *string `json:"memory_max"`
	} `json:"cgroup_v2"`
	Host struct {
		CPUModel    *string `json:"cpu_model"`
		LogicalCPUs *uint64 `json:"logical_cpus"`
		RAMMiB      *uint64 `json:"ram_mib"`
		OS          *string `json:"os"`
		Arch        *string `json:"arch"`
	} `json:"operator_reported_host"`
	Settings struct {
		GOMAXPROCS *string `json:"gomaxprocs"`
		GOMEMLIMIT *string `json:"gomemlimit"`
		GOGC       *string `json:"gogc"`
	} `json:"inherited_go_settings"`
}

func boundedText(s string, max int) *string {
	if len(s) == 0 || len(s) > max || !utf8.ValidString(s) {
		return nil
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return nil
		}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}
func positiveNumber(s string, max uint64) *uint64 {
	if len(s) == 0 || len(s) > 20 {
		return nil
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return nil
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 || n > max {
		return nil
	}
	return &n
}
func readBounded(name string, max int64) string {
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return ""
	}
	return string(b)
}
func cpuModel(cpuinfo string) *string {
	for _, line := range strings.Split(cpuinfo, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == "model name" {
			return boundedText(strings.TrimSpace(v), 256)
		}
	}
	return nil
}

func mountPath(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+3 >= len(s) {
			return ""
		}
		switch s[i+1 : i+4] {
		case "040":
			b.WriteByte(' ')
		case "011":
			b.WriteByte('\t')
		case "012":
			b.WriteByte('\n')
		case "134":
			b.WriteByte('\\')
		default:
			return ""
		}
		i += 3
	}
	result := b.String()
	if !strings.HasPrefix(result, "/") || path.Clean(result) != result {
		return ""
	}
	return result
}

func withinPath(name, parent string) bool {
	return name == parent || parent == "/" || strings.HasPrefix(name, parent+"/")
}

func cgroupDir(cgroup, mountinfo string) string {
	return resolveCgroupDir(cgroup, mountinfo, nil)
}

func resolveCgroupDir(cgroup, mountinfo string, shadowed *[2]bool) string {
	var group string
	for _, line := range strings.Split(cgroup, "\n") {
		if strings.HasPrefix(line, "0::") {
			if group != "" {
				return ""
			}
			group = strings.TrimPrefix(line, "0::")
		}
	}
	if !strings.HasPrefix(group, "/") || path.Clean(group) != group {
		return ""
	}
	type mountEntry struct {
		id, parent      string
		root, mount, fs string
	}
	mounts := []mountEntry{}
	ids := map[string]int{}
	for _, line := range strings.Split(mountinfo, "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " - ", 2)
		if len(parts) != 2 {
			return ""
		}
		fields, fs := strings.Fields(parts[0]), strings.Fields(parts[1])
		if len(fields) < 6 || len(fs) < 3 {
			return ""
		}
		root, mount := mountPath(fields[3]), mountPath(fields[4])
		if root == "" || mount == "" {
			return ""
		}
		if positiveNumber(fields[0], ^uint64(0)) == nil || positiveNumber(fields[1], ^uint64(0)) == nil {
			return ""
		}
		if _, exists := ids[fields[0]]; exists {
			return ""
		}
		ids[fields[0]] = len(mounts)
		mounts = append(mounts, mountEntry{id: fields[0], parent: fields[1], root: root, mount: mount, fs: fs[0]})
	}
	selected, target := -1, ""
	for i, m := range mounts {
		if m.fs != "cgroup2" || !withinPath(group, m.root) {
			continue
		}
		if selected != -1 {
			return ""
		}
		selected = i
		target = path.Join(m.mount, strings.TrimPrefix(group, m.root))
	}
	if selected == -1 {
		return ""
	}
	ancestors := map[string]bool{}
	for id := mounts[selected].parent; ; {
		i, ok := ids[id]
		if !ok {
			break
		}
		if ancestors[id] || i == selected {
			return ""
		}
		ancestors[id] = true
		id = mounts[i].parent
	}
	for i, m := range mounts {
		if i == selected {
			continue
		}
		if withinPath(m.mount, mounts[selected].mount) && withinPath(target, m.mount) {
			return ""
		}
		if withinPath(mounts[selected].mount, m.mount) && !ancestors[m.id] {
			return ""
		}
		if shadowed != nil {
			if m.mount == path.Join(target, "cpu.max") {
				shadowed[0] = true
			}
			if m.mount == path.Join(target, "memory.max") {
				shadowed[1] = true
			}
		}
	}
	return target
}

func cgroupLimits(cgroup, mountinfo string) (*string, *string) {
	var shadowed [2]bool
	dir := resolveCgroupDir(cgroup, mountinfo, &shadowed)
	if dir == "" {
		return nil, nil
	}
	var cpu, memory *string
	if !shadowed[0] {
		cpu = cpuMax(readBounded(path.Join(dir, "cpu.max"), 256))
	}
	if !shadowed[1] {
		memory = memoryMax(readBounded(path.Join(dir, "memory.max"), 256))
	}
	return cpu, memory
}
func cpuMax(s string) *string {
	f := strings.Fields(s)
	if len(f) != 2 || (f[0] != "max" && positiveNumber(f[0], ^uint64(0)) == nil) || positiveNumber(f[1], ^uint64(0)) == nil {
		return nil
	}
	v := f[0] + " " + f[1]
	return &v
}
func memoryMax(s string) *string {
	s = strings.TrimSpace(s)
	if s != "max" && s != "0" && positiveNumber(s, ^uint64(0)) == nil {
		return nil
	}
	return &s
}
func goMaxProcs(s string) *string {
	if len(s) == 0 || len(s) > 11 {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 32)
	if err != nil || n <= 0 || n > 1<<20 {
		return nil
	}
	return &s
}

func goGC(s string) *string {
	if s == "off" {
		return &s
	}
	if len(s) == 0 || len(s) > 11 {
		return nil
	}
	if _, err := strconv.ParseInt(s, 10, 32); err != nil {
		return nil
	}
	return &s
}

func goMemLimit(s string) *string {
	if s == "off" {
		return &s
	}
	if len(s) == 0 || len(s) > 22 {
		return nil
	}
	number := s
	multiplier := uint64(1)
	for _, unit := range []struct {
		suffix string
		factor uint64
	}{{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40}, {"B", 1}} {
		if strings.HasSuffix(s, unit.suffix) {
			number = strings.TrimSuffix(s, unit.suffix)
			multiplier = unit.factor
			break
		}
	}
	if len(number) == 0 {
		return nil
	}
	for _, r := range number {
		if r < '0' || r > '9' {
			return nil
		}
	}
	n, err := strconv.ParseUint(number, 10, 64)
	if err != nil || n > uint64(math.MaxInt64)/multiplier {
		return nil
	}
	return &s
}
func collectMachine() machineV1 {
	var m machineV1
	m.Version = 1
	m.Runtime.GoVersion = runtime.Version()
	m.Runtime.OS = runtime.GOOS
	m.Runtime.Arch = runtime.GOARCH
	m.Runtime.LogicalCPUs = runtime.NumCPU()
	m.Runtime.CPUModel = cpuModel(readBounded("/proc/cpuinfo", 1<<20))
	m.Cgroup.CPUMax, m.Cgroup.MemoryMax = cgroupLimits(
		readBounded("/proc/self/cgroup", 65536), readBounded("/proc/self/mountinfo", 1<<20),
	)
	m.Host.CPUModel = boundedText(os.Getenv("BENCH_HOST_CPU_MODEL"), 256)
	m.Host.LogicalCPUs = positiveNumber(os.Getenv("BENCH_HOST_LOGICAL_CPUS"), 1<<20)
	m.Host.RAMMiB = positiveNumber(os.Getenv("BENCH_HOST_RAM_MIB"), 1<<40)
	m.Host.OS = boundedText(os.Getenv("BENCH_HOST_OS"), 128)
	m.Host.Arch = boundedText(os.Getenv("BENCH_HOST_ARCH"), 128)
	m.Settings.GOMAXPROCS = goMaxProcs(os.Getenv("GOMAXPROCS"))
	m.Settings.GOMEMLIMIT = goMemLimit(os.Getenv("GOMEMLIMIT"))
	m.Settings.GOGC = goGC(os.Getenv("GOGC"))
	return m
}
func machineLine() string {
	data, err := json.Marshal(collectMachine())
	if err != nil {
		return "Machine-v1: `" + `{"version":1}` + "`"
	}
	return "Machine-v1: `" + strings.ReplaceAll(string(data), "`", `\u0060`) + "`"
}
