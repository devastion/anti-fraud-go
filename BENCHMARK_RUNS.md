
## 2026-12-05T20:05:56Z

Command: `go test -run ^$ -bench . -benchmem ./internal/...`

Status: success (exit 0)

```
PASS
ok  	github.com/devastion/anti-fraud-go/internal/api	0.237s
PASS
ok  	github.com/devastion/anti-fraud-go/internal/gen	0.237s
PASS
ok  	github.com/devastion/anti-fraud-go/internal/ingest	0.246s
PASS
ok  	github.com/devastion/anti-fraud-go/internal/integration	0.291s
?   	github.com/devastion/anti-fraud-go/internal/metrics	[no test files]
PASS
ok  	github.com/devastion/anti-fraud-go/internal/money	0.206s
?   	github.com/devastion/anti-fraud-go/internal/pathguard	[no test files]
goos: darwin
goarch: arm64
pkg: github.com/devastion/anti-fraud-go/internal/rules
cpu: Apple M5
BenchmarkDecision-10    	46054906	        29.51 ns/op	       0 B/op	       0 allocs/op
PASS
ok  	github.com/devastion/anti-fraud-go/internal/rules	1.571s
PASS
ok  	github.com/devastion/anti-fraud-go/internal/sqlitestore	0.220s
goos: darwin
goarch: arm64
pkg: github.com/devastion/anti-fraud-go/internal/state
cpu: Apple M5
BenchmarkApply-10    	    2578	    554505 ns/op	       277.3 ns/event	  134924 B/op	      19 allocs/op
PASS
ok  	github.com/devastion/anti-fraud-go/internal/state	2.179s

```
