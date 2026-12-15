// Command testjsonsum summarizes a `go test -json` stream offline.
//
// It reports package, test, subtest, elapsed_ms, and result from the JSON
// itself. Package totals use top-level tests only: a sequential subtest's
// elapsed time is already included in its parent, and parallel overlap is
// reported separately so those intervals are not added twice.
//
//	go run ./scripts/testjsonsum -top 20 sched.json loop.json
//	go test -json ./internal/sched -count=1 | go run ./scripts/testjsonsum
package main
