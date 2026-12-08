package execution_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/execution"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

// counterBackend counts the metrics counters.
type counterBackend struct {
	mu sync.Mutex
	c  map[string]uint64
}

func (b *counterBackend) IncCounter(name string, d uint64) {
	b.mu.Lock()
	b.c[name] += d
	b.mu.Unlock()
}
func (*counterBackend) ObserveLatency(string, time.Duration) {}
func (*counterBackend) SetGauge(string, float64)             {}

func (b *counterBackend) get(name string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.c[name]
}

// countersOf runs a script with body after a memory engine and a two-pass,
// width-1 feed of the read queries, and returns its metrics counters.
// Callers must not be parallel: the metrics backend is process-global, and
// no parallel test of the package runs while a sequential one does.
func countersOf(t *testing.T, body string) *counterBackend {
	t.Helper()
	b := &counterBackend{c: map[string]uint64{}}
	script := filepath.Join(testbin.TempDir(t), "plan.bench")
	src := "seed = 20261207\nscale = tiny\n---\nCypherEngine(target: \"memory\")\nCypherQueries(golden: \"\", width: 1, reps: 2)\n" + body
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	metrics.SetBackend(b)
	code, stderr, _ := run(t, script)
	metrics.SetBackend(nil)
	if code != cli.ExitOK {
		t.Fatalf("exit %d:\n%s", code, stderr)
	}
	return b
}

// TestPlanTasksMeasureAWarmCache: CypherExplain and CypherProfile compile
// every query once in their unmeasured setup, so their measured executions
// all hit the plan cache: beyond the engine's own statements, the misses are
// exactly the priming compiles and the hits exactly the executions. Before,
// the first execution of each query compiled inside its timed region (rmp
// #3277, R2).
func TestPlanTasksMeasureAWarmCache(t *testing.T) {
	base := countersOf(t, "")
	h0, m0 := base.get("cypher.plan_cache.hits"), base.get("cypher.plan_cache.misses")
	queries := uint64(len(strings.Split(execution.DefaultReadQueries, ",")))
	executions := 2 * queries // reps: 2
	for _, task := range []string{"CypherExplain", "CypherProfile"} {
		b := countersOf(t, "{ "+task+" } : *\n")
		if dh, dm := b.get("cypher.plan_cache.hits")-h0, b.get("cypher.plan_cache.misses")-m0; dh != executions || dm != queries {
			t.Errorf("%s: %d plan-cache hits and %d misses beyond the engine's own; want %d hits (every execution) and %d misses (the priming compiles)", task, dh, dm, executions, queries)
		}
	}
}

// TestReadQueriesUseTheCSRPairCache: the read queries expand relationships
// through the engine's CSR pair cache, which the header declares on: every
// execution consults it at least once. The label scans the set replaced
// consulted it never (rmp #3278, F6).
func TestReadQueriesUseTheCSRPairCache(t *testing.T) {
	consults := func(b *counterBackend) uint64 {
		return b.get("cypher.csr_pair_cache.hits") + b.get("cypher.csr_pair_cache.misses")
	}
	c0 := consults(countersOf(t, ""))
	const executions = 8
	if d := consults(countersOf(t, "{ CypherQuery } : *\n")) - c0; d < executions {
		t.Fatalf("%d executions consulted the CSR pair cache %d times; want at least once each", executions, d)
	}
}
