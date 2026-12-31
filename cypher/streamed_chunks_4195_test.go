package cypher

// streamed_chunks_4195_test.go — a streamed read takes its rows from the batches that Run fills
// (rmp #4195). The revocation of the snapshot in the middle, the limits and the release on every
// path are in streamed_test.go.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStreamedReadsLikeRun_4195 counts the reads of nodes besides those of the scan: none, as in
// Run. One row at a time costs one for each node.
func TestStreamedReadsLikeRun_4195(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seed4171(t, e)
	c := countNodeReads(t, e)
	const q = "MATCH (n:L) RETURN n.a, n.b"
	for _, stream := range []bool{false, true} {
		c.reset()
		run := e.Run
		if stream {
			run = e.RunStreamed
		}
		rows, err := drain4171(run(t.Context(), q, nil))
		if err != nil || len(rows) != nodes4171 {
			t.Fatalf("streamed %v: %d rows (%v)", stream, len(rows), err)
		}
		if got := c.whole.Load() + c.existence.Load(); got != 0 {
			t.Errorf("streamed %v: %d reads besides those of the scan", stream, got)
		}
	}
}

// TestStreamedRowsAgree_4195 compares the rows and their order over plans of every shape, for
// row numbers around the ends of the batches.
func TestStreamedRowsAgree_4195(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seedPeople4193(t, e)
	for _, q := range []string{
		"CREATE (:Mix {v: 1}), (:Mix {v: 'one'}), (:Mix {v: 1.5}), (:Mix), (:Mix {v: [1, 2]}), (:Mix {v: date('2024-01-01')})",
		"UNWIND range(1, 2500) AS i CREATE (:Big {v: i})",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	queries := append(make([]string, 0, 18),
		"MATCH (n:Mix) RETURN n.v",
		"MATCH (n:Big) RETURN n.v",
		"MATCH (n:Big) WHERE n.v % 1000 = 0 RETURN n.v",
		"MATCH (n:Big) WHERE n.v > 2490 RETURN n.v AS v",
		"MATCH (n:Never) RETURN n.v",
		"MATCH (p:Person)-[:R]->(f) RETURN p.i, f.name",
		"MATCH (p:Person)-[:R]->(f:Person) WHERE f.age > 10 RETURN f.i, f.age",
		"MATCH (n:Person) RETURN n.i, n.missing",
		"MATCH (n:Person) RETURN n, n.i",
		"MATCH (n:Person) RETURN DISTINCT n.name",
	)
	for _, limit := range []int{0, 1, 2, 3, 7, 8, 31, 33} {
		queries = append(queries, fmt.Sprintf("MATCH (n:Big) RETURN n.v LIMIT %d", limit))
	}
	for _, q := range queries {
		answers := [2][]string{}
		for i, run := range []func() (*Result, error){
			func() (*Result, error) { return e.Run(t.Context(), q, nil) },
			func() (*Result, error) { return e.RunStreamed(t.Context(), q, nil) },
		} {
			res, err := run()
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			rows, err := streamDrain(res)
			if err := errors.Join(err, res.Close()); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			answers[i] = rows
		}
		if !slices.Equal(answers[0], answers[1]) {
			t.Errorf("%s: %d rows of Run and %d streamed ones, or other values", q, len(answers[0]), len(answers[1]))
		}
	}
}

// TestStreamedReadAhead_4195: the first row waits for no other, what is read ahead is at most as
// much as was taken, and a consumer that stops, or whose context ends, gets no row more.
func TestStreamedReadAhead_4195(t *testing.T) {
	testfw.Begin(t)
	e, g := streamGraph(t, 3000, &EngineOptions{DisableParallelScan: true})
	base := portCActiveReaders(g)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const q = "MATCH (n:N) RETURN n.v, n.k"
	open := func(ctx context.Context) *Result {
		t.Helper()
		r, err := e.RunStreamed(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r.life.chunks == nil {
			t.Fatal("the plan gives rows, not batches")
		}
		return r
	}
	r := open(ctx)
	read := 0
	for taken := 1; taken <= 2100; taken++ {
		if !r.Next() {
			t.Fatal(r.Err())
		}
		if r.life.chunks.next == 1 {
			read += r.life.chunks.rows
		}
		if read > 2*taken || r.life.chunks.rows > streamChunkMax {
			t.Fatalf("%d rows read for %d taken, %d at once", read, taken, r.life.chunks.rows)
		}
	}
	if r.life.chunks.next == r.life.chunks.rows {
		t.Fatal("no row is left in the batch: the test proves nothing")
	}
	cancel()
	if r.Next() || !errors.Is(r.Err(), context.Canceled) {
		t.Errorf("after the end of the context: %v", r.Err())
	}
	_ = r.Close()

	r = open(t.Context())
	if !r.Next() {
		t.Fatal(r.Err())
	}
	if err := r.Close(); err != nil || r.Next() {
		t.Errorf("a closed stream gives a row (%v)", err)
	}
	if got := portCActiveReaders(g); got != base {
		t.Errorf("%d snapshots are held, want %d", got, base)
	}
}

// TestStreamedLimitInBatch_4195: a limit reached inside a batch ends the stream after the rows
// below it.
func TestStreamedLimitInBatch_4195(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		opts EngineOptions
		rows int
		err  error
	}{
		{EngineOptions{MaxResultRows: 21}, 21, ErrResultRowsExceeded},
		{EngineOptions{MaxResultBytes: 21*perValueOverhead + 1}, 21, ErrResultBytesExceeded},
	} {
		e, _ := streamGraph(t, 60, &tc.opts)
		r, err := e.RunStreamed(t.Context(), "MATCH (n:N) RETURN n.v", nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := streamDrain(r)
		_ = r.Close()
		if len(rows) != tc.rows || !errors.Is(err, tc.err) {
			t.Errorf("%d rows and %v, want %d and %v", len(rows), err, tc.rows, tc.err)
		}
	}
}

// TestStreamedReadAheadIsOptional_4195: a limit of memory that a plan of single rows keeps does
// not fail the same stream because it reads ahead, whether the statement or the engine sets it,
// nor when one value alone is above it.
func TestStreamedReadAheadIsOptional_4195(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	const nodes = 2000
	text := strings.Repeat("x", 1<<10)
	seed := NewEngine(g)
	for _, q := range []string{
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:N {i: i, s: $s})", nodes),
		"MATCH (n:N {i: 700}) SET n.s = $s + $large",
	} {
		params := map[string]expr.Value{"s": expr.StringValue(text), "large": expr.StringValue(strings.Repeat("y", 700<<10))}
		if _, err := drain4171(seed.RunInTx(t.Context(), q, params)); err != nil {
			t.Fatal(err)
		}
	}
	for name, opts := range map[string]EngineOptions{
		"statement": {MaxStatementMemory: 512 << 10, DisableParallelScan: true},
		"pool":      {MemoryBudget: 512 << 10, DisableParallelScan: true},
		"no limit":  {DisableParallelScan: true},
	} {
		e := NewEngineWithOptions(g, opts)
		r, err := e.RunStreamed(t.Context(), "MATCH (n:N) RETURN n.s", nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.life.chunks == nil {
			t.Fatalf("%s: the plan gives rows, not batches", name)
		}
		rows := 0
		for r.Next() {
			if s, ok := r.ValueAt(0).(expr.StringValue); !ok || len(s) < len(text) {
				t.Fatalf("%s: row %d holds %T", name, rows, r.ValueAt(0))
			}
			rows++
		}
		if err := errors.Join(r.Err(), r.Close()); err != nil || rows != nodes {
			t.Errorf("%s: %d rows of %d (%v)", name, rows, nodes, err)
		}
	}
}

// TestStreamedHostCalls_4195: the host sees a procedure called for the rows that were taken and
// no other.
func TestStreamedHostCalls_4195(t *testing.T) {
	testfw.Begin(t)
	e, _ := streamGraph(t, 50, &EngineOptions{DisableParallelScan: true})
	calls := 0
	sig := procs.Signature{
		Namespace: []string{"host"}, Name: "seen", Inputs: []expr.Kind{expr.KindInteger}, InputNames: []string{"value"},
		Outputs: []procs.NamedType{{Name: "v", Kind: expr.KindInteger}},
	}
	if err := e.Procs().Register(sig, func(_ context.Context, args []expr.Value) ([][]expr.Value, error) {
		calls++
		return [][]expr.Value{{args[0]}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	const taken = 9
	for _, q := range []string{
		"MATCH (n:N) CALL host.seen(n.v) YIELD v RETURN v",
		"MATCH (n:N) CALL host.seen(n.v) YIELD v RETURN n.k, n.v",
	} {
		calls = 0
		r, err := e.RunStreamed(t.Context(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		for range taken {
			if !r.Next() {
				t.Fatal(r.Err())
			}
		}
		if err := r.Close(); err != nil || calls != taken {
			t.Errorf("%s: %d calls for %d rows (%v)", q, calls, taken, err)
		}
	}
}
