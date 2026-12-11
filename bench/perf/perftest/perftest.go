// Package perftest is the test helper of the benchmark framework: it runs a
// workload script exactly as gograph-bench run does, in-process, and compares
// the work two runs did.
//
// Responsibility: test plumbing only. Graph data go to the test's
// t.TempDir() (the RAM drive under the project's -exec convention) and
// outputs to an internal/testbin directory, so the storage rules of the CLI
// hold in tests too.
//
// Concurrency: every function is safe for concurrent use by parallel tests;
// they share no state.
package perftest

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

// Run runs script through gograph-bench run with -data t.TempDir(), -out a
// fresh testbin directory, and one -set per override ("key=value"). It fails
// the test unless the run exits 0, and returns the out directory.
func Run(t testing.TB, script string, overrides ...string) string {
	t.Helper()
	out := filepath.Join(testbin.TempDir(t), "out")
	args := make([]string, 0, 6+2*len(overrides))
	args = append(args, "run", "-data", t.TempDir(), "-out", out)
	for _, o := range overrides {
		args = append(args, "-set", o)
	}
	args = append(args, script)
	var stdout, stderr bytes.Buffer
	if code := cli.Main(context.Background(), args, &stdout, &stderr); code != cli.ExitOK {
		t.Fatalf("gograph-bench %v exited %d:\n%s", args, code, stderr.String())
	}
	return out
}

// Record is the part of a records.jsonl record line that identifies an
// execution and the work it did.
//
// A Record is plain data, safe for concurrent reads.
type Record struct {
	Type   string `json:"type"`
	Path   string `json:"path"`
	Round  int    `json:"round"`
	Worker int    `json:"worker"`
	Count  int64  `json:"count"`
	Digest string `json:"digest"`
	Status string `json:"status"`
}

// ReadRecords returns the record lines of dir/records.jsonl (or of the file
// itself when path names one), in file order.
func ReadRecords(path string) ([]Record, error) {
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		path = filepath.Join(path, report.RecordsFile)
	}
	f, err := os.Open(path) //nolint:gosec // G304: the caller's run output
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only file
	var recs []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, fmt.Errorf("perftest: %s: %w", path, err)
		}
		if r.Type == "record" {
			recs = append(recs, r)
		}
	}
	return recs, sc.Err()
}

// workOrder sorts records by (path, round, worker) and keeps each worker's
// file order inside that key, which is its execution order: the resulting
// sequence does not depend on how workers were scheduled.
func workOrder(recs []Record) {
	slices.SortStableFunc(recs, func(a, b Record) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Round, b.Round), cmp.Compare(a.Worker, b.Worker))
	})
}

// RequireIdenticalWork fails the test unless the runs in a and b (out
// directories or records.jsonl files) recorded the same executions with
// identical count and digest columns.
func RequireIdenticalWork(t testing.TB, a, b string) {
	t.Helper()
	ra, err := ReadRecords(a)
	if err != nil {
		t.Fatalf("RequireIdenticalWork: %v", err)
	}
	rb, err := ReadRecords(b)
	if err != nil {
		t.Fatalf("RequireIdenticalWork: %v", err)
	}
	if len(ra) == 0 || len(ra) != len(rb) {
		t.Fatalf("RequireIdenticalWork: %d and %d records", len(ra), len(rb))
	}
	workOrder(ra)
	workOrder(rb)
	for i := range ra {
		x, y := ra[i], rb[i]
		if x.Path != y.Path || x.Round != y.Round || x.Worker != y.Worker || x.Count != y.Count || x.Digest != y.Digest {
			t.Fatalf("RequireIdenticalWork: record %d differs:\n%+v\n%+v", i, x, y)
		}
	}
}
