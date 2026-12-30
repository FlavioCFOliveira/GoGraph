package cypher_test

// A read that decides on a plan and fails ends the statement: it does not make the planner
// choose the scan of a whole label (rmp #4096).

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// planReads4096 has, for each decision of the planner that reads pages, a statement that takes it.
var planReads4096 = []string{
	"MATCH (n:N {i: 77}) RETURN n.s",
	"MATCH (n:N) WHERE n.i > 10 AND n.i < 20 RETURN n.s",
	"MATCH (n:N) WHERE n.k STARTS WITH 'k77' RETURN n.s",
	"MATCH (n:N) WHERE n.i < 90 AND n.j < 90 RETURN n.s",
	"UNWIND ['k5', 'k900'] AS k MATCH (n:N {k: k}) RETURN n.s",
	"MATCH (n:N) WHERE n.k = 'k5' OR n.k = 'k900' RETURN n.s",
	"MATCH (a:N)-[r:R]->(b) WHERE r.w > 5 AND r.w < 9 RETURN b.i",
	"MATCH (a:M), (b:N) WHERE a.i = b.i RETURN b.j",
	"MATCH (n:N:X) RETURN n.s",
	"MATCH (n:N:X) WHERE n.j > 5 RETURN n.s",
	"MATCH (a:N)-[:S]->(b:M) RETURN a.i, b.i",
	"MATCH (n:N), (m:M) RETURN count(*)",
	"MATCH (n:N) RETURN n.i",
}

func openPlanReads4096(t *testing.T, dir string, parallel bool) *readFaultStore {
	t.Helper()
	o := cypher.EngineOptions{DisableParallelScan: !parallel, ParallelScanThreshold: 1}
	s := openReadFault(t, dir, 64*pagefile.PageSize, &o)
	for _, q := range []string{
		"CREATE INDEX FOR (n:N) ON (n.i)",
		"CREATE INDEX FOR (n:N) ON (n.j)",
		"CREATE INDEX FOR (n:N) ON (n.k)",
		"CREATE INDEX FOR ()-[r:R]-() ON (r.w) OPTIONS {indexType: 'btree'}",
		"UNWIND range(1, 1500) AS i CREATE (:N {i: i, j: i, k: 'k' + i, s: reduce(s = 'text', x IN range(1, 9) | s + s)})",
		"UNWIND range(1, 100) AS i CREATE (:M {i: i})",
		"MATCH (n:N) WHERE n.i % 10 = 0 SET n:X",
		"MATCH (a:N), (b:N) WHERE b.i = a.i + 1 CREATE (a)-[:R {w: a.i}]->(b)",
		"MATCH (a:N), (b:M) WHERE b.i = a.i CREATE (a)-[:S]->(b)",
		"UNWIND range(1, 90) AS i CREATE (:F {t: reduce(s = toString(i + 10), x IN range(1, 13) | s + s)})",
	} {
		if _, _, err := drainFault(s.eng.RunInTx(t.Context(), q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return s
}

// planning returns the function of the planner that waits for the read made by callers, or "".
func planning(callers []string) string {
	built := slices.ContainsFunc(callers, func(f string) bool {
		return strings.HasSuffix(f, ").buildReadPhysicalNotes") || strings.HasSuffix(f, "/cypher.explainWithIndexesNode") || strings.HasSuffix(f, "/cypher.buildPlanWithMutatorFull")
	})
	if !built {
		return ""
	}
	i := slices.IndexFunc(callers, func(f string) bool { return strings.Contains(f, "/GoGraph/cypher.") })
	return callers[i][strings.LastIndex(callers[i], "/cypher.")+len("/cypher."):]
}

// TestFailedPlanReadEndsStatement_4096: each page read of the planner fails, one at a time.
func TestFailedPlanReadEndsStatement_4096(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// The short layer takes a random third of the pairs of a statement and a way to plan it, in
	// which every statement still meets four or five of the seven ways, those with one worker being
	// others than those with several; the soak layer takes all.
	every := 3
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	shift := env.Rand().IntN(every)
	decisions := map[string]int{}
	missing := []string{"pagedRangeCountFn.func1", "pagedPostingCountWithinBudget", "readNodeCount",
		"pagedNumericIndexCoversScan", "pagedRelRangeSelective", "pagedLabelsCountBound", "pagedRelCountEstimate"}
	seen := func(by string) bool { return decisions[by] > 0 }
	// A third can miss one of them, and so can all three of a store: a page that is in the cache when
	// the planner looks at it is not read, and what the small cache holds differs from run to run. Then
	// the next third is taken too, each in a store of its own, up to three times all of them.
	for part := 0; part < 3*every && len(missing) > 0; part++ {
		takePlanReads4096(t, env, part, every, shift+part, decisions)
		missing = slices.DeleteFunc(missing, seen)
	}
	env.Logf("failed reads by decision: %v", decisions)
	if len(missing) > 0 {
		t.Errorf("no failed read of %v; there are %v", missing, slices.Sorted(maps.Keys(decisions)))
	}
}

// takePlanReads4096 runs one of every parts of the pairs, and counts the failed reads of each decision.
func takePlanReads4096(t *testing.T, env *testfw.Env, part, every, shift int, decisions map[string]int) {
	ctx := t.Context()
	// Reads of a run statement after the failed one; the label :N alone has over 100 pages. A
	// rendering runs no statement, and has no limit.
	const most = 12
	var after atomic.Int64 // without the reads of the store itself
	for mode, parallel := range []bool{false, true} {
		dir := filepath.Join(env.TempDir(), fmt.Sprintf("part%d-parallel-%v", part, parallel))
		s := openPlanReads4096(t, dir, parallel)
		s.fs.watch.Store(new(func([]string) {
			if s.fs.hits.Load() > 0 {
				after.Add(1)
			}
		}))
		ways := map[string]func(q string) error{
			"Run":            func(q string) error { _, _, err := drainFault(s.eng.Run(ctx, q, nil)); return err },
			"RunInTx":        func(q string) error { _, _, err := drainFault(s.eng.RunInTx(ctx, q, nil)); return err },
			"Explain":        func(q string) error { _, err := s.eng.ExplainCtx(ctx, q, nil); return err },
			"ExplainLogical": func(q string) error { _, err := s.eng.ExplainLogicalCtx(ctx, q, nil); return err },
			"ExplainTable":   func(q string) error { _, err := s.eng.ExplainTableCtx(ctx, q, nil); return err },
			"Explain of a write": func(q string) error {
				match, _, _ := strings.Cut(q, " RETURN ")
				_, err := s.eng.ExplainCtx(ctx, match+" CREATE (:Z)", nil)
				return err
			},
			"EXPLAIN of a write": func(q string) error {
				match, _, _ := strings.Cut(q, " RETURN ")
				_, _, err := drainFault(s.eng.RunInTx(ctx, "EXPLAIN "+match+" CREATE (:Z)", nil))
				return err
			},
		}
		for i, name := range slices.Sorted(maps.Keys(ways)) {
			run := ways[name]
			for j, q := range planReads4096 {
				if (mode+i+j+shift)%every != 0 {
					continue
				}
				for k, planned := int64(0), false; ; k++ {
					s.chill(t)
					_, _ = s.failedReads()
					s.fs.hits.Store(0)
					after.Store(0)
					s.fs.left.Store(k)
					err := run(q)
					s.fs.left.Store(-1)
					s.fs.who.mu.Lock()
					calls := s.fs.who.calls
					s.fs.who.mu.Unlock()
					if len(calls) == 0 {
						break
					}
					by := planning(calls[0])
					if by == "" {
						if planned {
							break // the plan is made
						}
						continue
					}
					planned = true
					decisions[by]++
					runs := name == "Run" || name == "RunInTx"
					if !errors.Is(err, syscall.EIO) || runs && after.Load() > most {
						t.Errorf("%s: %s: read %d failed, made by %s: %d more reads, error %v", name, q, k, by, after.Load(), err)
					}
				}
			}
		}
	}
}

// TestFailedStatisticsReadEndsStatement_4096: the first statement of an engine reads the
// statistics of the store, and each page read of that fails, one at a time.
func TestFailedStatisticsReadEndsStatement_4096(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	s := openPlanReads4096(t, filepath.Join(env.TempDir(), "db"), false)
	if err := s.eng.RefreshStatistics(t.Context()); err != nil {
		t.Fatal(err)
	}
	failed := 0
	// Each read in the soak layer; in the short one the first eight, where the reads of the
	// statistics are, and then a random one of every four. How many of them miss the small cache
	// differs from run to run, from one to six, so that one of every four alone could hit none.
	const first = 8
	every := int64(4)
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	skip := env.Rand().Int64N(every)
	for k := int64(0); ; k++ {
		if k >= first && k%every != skip {
			continue
		}
		s.chill(t) // twice: the pages of the statistics were just read, and one sweep may spare them
		s.chill(t)
		_, _ = s.failedReads()
		e := cypher.NewEngineWithOptions(s.g, cypher.EngineOptions{DisableParallelScan: true})
		s.fs.left.Store(k)
		_, _, err := drainFault(e.Run(t.Context(), "MATCH (a:N {s: 'x'}), (b:M) RETURN count(*)", nil))
		s.fs.left.Store(-1)
		who, n := s.failedReads()
		if n == 0 {
			break
		}
		if strings.Contains(who, "pagedStatisticsCollector") {
			failed++
			if !errors.Is(err, syscall.EIO) {
				t.Errorf("read %d failed: %v", k, err)
			}
		}
	}
	if failed == 0 {
		t.Error("no read of the statistics failed")
	}
}

// TestCancelledPlanCount_4096: a statement that is cancelled while the planner counts ends there.
func TestCancelledPlanCount_4096(t *testing.T) {
	env := testfw.Begin(t)
	s := openPlanReads4096(t, filepath.Join(env.TempDir(), "db"), false)
	for name, run := range map[string]func(context.Context, string) error{
		"Run": func(ctx context.Context, q string) error { _, _, err := drainFault(s.eng.Run(ctx, q, nil)); return err },
		"RunInTx": func(ctx context.Context, q string) error {
			_, _, err := drainFault(s.eng.RunInTx(ctx, q, nil))
			return err
		},
	} {
		s.chill(t)
		ctx, cancel := context.WithCancel(t.Context())
		counting, after := false, 0
		s.fs.watch.Store(new(func(callers []string) {
			if counting {
				after++
			} else if counting = planning(callers) == "pagedRangeCountFn.func1"; counting {
				cancel()
			}
		}))
		err := run(ctx, "MATCH (n:N) WHERE n.i > 10 AND n.i < 150 RETURN n.s")
		s.fs.watch.Store(nil)
		cancel()
		if !counting || !errors.Is(err, context.Canceled) || after > 1 {
			t.Errorf("%s: counted %v, %d reads after the cancellation, error %v", name, counting, after, err)
		}
	}
}
