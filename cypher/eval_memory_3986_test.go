package cypher_test

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// peakHeap runs f and returns the highest growth of the heap it saw meanwhile.
func peakHeap(f func()) uint64 {
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var peak atomic.Uint64
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		var now runtime.MemStats
		for {
			runtime.ReadMemStats(&now)
			if now.HeapAlloc > before.HeapAlloc {
				peak.Store(max(peak.Load(), now.HeapAlloc-before.HeapAlloc))
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	f()
	close(stop)
	<-stopped
	return peak.Load()
}

// bigString is a WITH that binds s to a string of 2^doublings × len(unit) bytes.
func bigString(unit string, doublings int) string {
	return fmt.Sprintf("WITH reduce(s = '%s', i IN range(1, %d) | s + s) AS s ", unit, doublings)
}

// TestFunctionResultsCountForTheStatement pins that the strings and lists an expression
// builds are memory of the statement: each query builds more than 32 MiB from a string of
// a few, keeps none of it, and had no limit but one of 1 GiB for each row.
func TestFunctionResultsCountForTheStatement(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !cypher.InOwnProcess(t) {
		return
	}
	const mib = 1 << 20
	queries := map[string]string{
		"split":            bigString("a,", 21) + "RETURN size(split(s, ',')) AS x",
		"replace":          bigString("a", 21) + "RETURN size(replace(s, 'a', 'twenty characters...')) AS x",
		"toLower":          bigString("A", 21) + "RETURN size([i IN range(1, 100) | toLower(s)]) AS x",
		"toUpper":          bigString("a", 21) + "RETURN size([i IN range(1, 100) | toUpper(s)]) AS x",
		"reverse":          bigString("a", 21) + "RETURN size([i IN range(1, 100) | reverse(s)]) AS x",
		"substring":        bigString("a", 21) + "RETURN size([i IN range(1, 100) | substring(s, 1)]) AS x",
		"left":             bigString("a", 21) + "RETURN size([i IN range(1, 100) | left(s, 2000000)]) AS x",
		"concatenation":    bigString("a", 21) + "RETURN size([i IN range(1, 100) | s + 'x']) AS x",
		"range":            "RETURN size(range(1, 9000000)) AS x",
		"nested ranges":    "RETURN size([i IN range(1, 100) | range(i, 90000)]) AS x",
		"list copies":      "WITH range(1, 90000) AS l RETURN size([i IN range(1, 100) | tail(l)]) AS x",
		"list slices":      "WITH range(1, 90000) AS l RETURN size([i IN range(1, 100) | l[0..80000]]) AS x",
		"reduced list":     "RETURN size(reduce(l = [], i IN range(1, 40) | l + range(1, 100000))) AS x",
		"in a filter":      bigString("a,", 21) + "WITH s WHERE size(split(s, ',')) > 1 RETURN 1 AS x",
		"in a node filter": "MATCH (n) WHERE size(range(1, 9000000)) > 1 RETURN 1 AS x",
		"in a write":       bigString("a,", 21) + "CREATE (:N {x: size(split(s, ','))})",
	}
	for _, limit := range []struct {
		name string
		opts cypher.EngineOptions
		want error
	}{
		{"statement limit", cypher.EngineOptions{MaxStatementMemory: 32 * mib}, cypher.ErrStatementMemoryExceeded},
		{"pool", cypher.EngineOptions{MemoryBudget: 32 * mib}, cypher.ErrMemoryPoolExhausted},
	} {
		e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), limit.opts)
		if err := finishShape(e.RunInTx(t.Context(), "CREATE (:A)", nil)); err != nil {
			t.Fatal(err)
		}
		for name, q := range queries {
			t.Run(limit.name+"/"+name, func(t *testing.T) {
				testfw.Begin(t)
				var err error
				peak := peakHeap(func() { err = finishShape(e.RunInTx(t.Context(), q, nil)) })
				if !errors.Is(err, limit.want) {
					t.Errorf("%v, want %v", err, limit.want)
				}
				// Between two collections the heap holds the garbage of the string too.
				if peak > 160*mib {
					t.Errorf("the heap grew by %d MiB", peak/mib)
				}
			})
		}
		// Every byte came back: the pool serves a statement that needs half of it.
		if err := finishShape(e.RunInTx(t.Context(), bigString("a", 23)+"RETURN size(s) AS x", nil)); err != nil {
			t.Errorf("%s: after the refusals: %v", limit.name, err)
		}
		if res, err := e.Run(t.Context(), "MATCH (n:N) RETURN n", nil); err != nil {
			t.Error(err)
		} else {
			if res.Next() {
				t.Errorf("%s: the refused write left a node", limit.name)
			}
			_ = res.Close()
		}
	}
}

// TestEvaluationHoldsWhatItKeeps pins that a loop is charged for what it keeps and not
// for what it drops: each query builds far more than the limit in total.
func TestEvaluationHoldsWhatItKeeps(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{MaxStatementMemory: 32 << 20})
	for name, q := range map[string]string{
		"string built by appending": "RETURN size(reduce(s = '', i IN range(1, 10000) | s + 'abcdefgh')) AS x",
		"list built by appending":   "RETURN size(reduce(l = [], i IN range(1, 4000) | l + i)) AS x",
		"predicate":                 bigString("a", 20) + "RETURN size([i IN range(1, 100) WHERE size(toUpper(s)) > i]) AS x",
		"projection to a number":    bigString("a", 20) + "RETURN size([i IN range(1, 100) | size(toUpper(s))]) AS x",
		"quantifier":                bigString("a", 20) + "RETURN all(i IN range(1, 100) WHERE size(toUpper(s)) > i) AS x",
		"rows":                      bigString("a", 20) + "UNWIND range(1, 100) AS i RETURN sum(size(toUpper(s))) AS x",
	} {
		if err := finishShape(e.RunInTx(t.Context(), q, nil)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestFunctionResultsWithoutLimit pins the limit an engine with default options has: a
// function result counts for the 1 GiB of strings one evaluation may build.
func TestFunctionResultsWithoutLimit(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	err := finishShape(e.Run(t.Context(), bigString("A", 22)+"RETURN size([i IN range(1, 10000) | size(reverse(s))]) AS x", nil))
	if err == nil || !strings.Contains(err.Error(), "string bytes") {
		t.Errorf("%v, want the limit of string bytes", err)
	}
}
