package main

import (
	"strings"
	"testing"
)

func TestParseRun(t *testing.T) {
	tests := []struct {
		name, input, expected, id, accepted string
		bad                                 bool
	}{
		{name: "valid", input: "RUN_ID=abc_1-x\nACCEPTED=42\n", expected: "abc_1-x", id: "abc_1-x", accepted: "42"},
		{name: "invalid line", input: "RUN_ID=x\nACCEPTED=3\nOTHER=1\n", bad: true},
		{name: "injection", input: "RUN_ID=x';DROP\nACCEPTED=3\n", bad: true},
		{name: "bad count", input: "RUN_ID=x\nACCEPTED=-1\n", bad: true},
		{name: "mismatch", input: "RUN_ID=x\nACCEPTED=1\n", expected: "y", bad: true},
		{name: "missing", input: "RUN_ID=x\n", bad: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, n, err := parseRun(strings.NewReader(tt.input), tt.expected)
			if (err != nil) != tt.bad || (!tt.bad && (id != tt.id || n != tt.accepted)) {
				t.Fatalf("got %q %q %v", id, n, err)
			}
		})
	}
}
func TestLifecycleOK(t *testing.T) {
	for _, tt := range []struct {
		before, after string
		want          bool
	}{{"a oom=false", "a oom=false", true}, {"a oom=false", "b oom=false", false}, {"a oom=true", "a oom=true", false}} {
		if got := lifecycleOK(tt.before, tt.after); got != tt.want {
			t.Errorf("%q %q: %v", tt.before, tt.after, got)
		}
	}
}
func TestCountParameterized(t *testing.T) {
	if !strings.Contains(countScript, "(len(prefix), prefix)") || !strings.Contains(countScript, "mode=ro") || !strings.Contains(countScript, "sys.argv[1]") {
		t.Fatal("count must use a read-only database and bound prefix")
	}
}
