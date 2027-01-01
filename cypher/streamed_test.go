package cypher

// streamed_test.go — streamed read Results (rmp #3224 step 3): rows, release on
// every path, the quota and its fallback, revocation, retention under an idle
// stream, the caps mid-stream, and the finalizer.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// streamGraph returns a graph of n :N nodes k0..k(n-1) with v = their index,
// a :M node linked from k0, and an engine over it.
func streamGraph(t *testing.T, n int, opts *EngineOptions) (*Engine, *lpg.Graph[string, float64]) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	seed := NewEngine(g)
	r, err := seed.RunInTx(context.Background(),
		"UNWIND range(0, $n - 1) AS i CREATE (:N {v: i, k: 'k' + toString(i)})", map[string]expr.Value{"n": expr.IntegerValue(n)})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	r, err = seed.RunInTx(context.Background(), "MATCH (a:N {v: 0}) CREATE (a)-[:T {w: 1}]->(:M {name: 'm'})", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	// The engine under test is built over the seeded graph, so its caps do not
	// apply to the seeding statements.
	return NewEngineWithOptions(g, *opts), g
}

// drainRows drains r into rendered rows and returns them with the iteration error.
func streamDrain(r *Result) ([]string, error) {
	var out []string
	for r.Next() {
		row := ""
		for i := range r.Columns() {
			row += fmt.Sprintf("%v|", r.ValueAt(i))
		}
		out = append(out, row)
	}
	return out, r.Err()
}

func TestStreamed_RowsMatchRun(t *testing.T) {
	t.Parallel()
	eng, _ := streamGraph(t, 50, &EngineOptions{})
	ctx := context.Background()
	for _, q := range []string{
		"MATCH (n:N) RETURN n.v AS v, n.k AS k",
		"MATCH (n:N) WHERE n.v % 7 = 0 RETURN n ORDER BY n.v",
		"MATCH (a)-[r:T]->(b) RETURN a, r, b",
		"MATCH p = (a)-[:T]->(b) RETURN p",
		"MATCH (n:N) RETURN count(n) AS c, collect(n.v)[0..3] AS head",
		"MATCH (n:N) RETURN n.v AS v ORDER BY v DESC LIMIT 5",
		"UNWIND range(1, 4) AS x RETURN x, x * $m AS y",
	} {
		params := map[string]expr.Value{"m": expr.IntegerValue(3)}
		want, err := eng.Run(ctx, q, params)
		if err != nil {
			t.Fatalf("%s: Run: %v", q, err)
		}
		wantRows, werr := streamDrain(want)
		_ = want.Close()
		got, err := eng.RunStreamed(ctx, q, params)
		if err != nil {
			t.Fatalf("%s: RunStreamed: %v", q, err)
		}
		if got.life == nil {
			t.Fatalf("%s: RunStreamed returned a materialised Result", q)
		}
		gotRows, gerr := streamDrain(got)
		_ = got.Close()
		if werr != nil || gerr != nil {
			t.Fatalf("%s: errors %v / %v", q, werr, gerr)
		}
		if !slices.Equal(wantRows, gotRows) {
			t.Fatalf("%s:\n Run      %v\n streamed %v", q, wantRows, gotRows)
		}
	}
	if got := eng.deferred.Load(); got != 0 {
		t.Fatalf("%d quota units held after every stream ended", got)
	}
}

// TestStreamed_ReleasedOnEveryPath: exhaustion, Close before the first row, Close
// mid-stream, a cancelled context and an error each release the snapshot and the
// quota unit.
func TestStreamed_ReleasedOnEveryPath(t *testing.T) {
	t.Parallel()
	eng, g := streamGraph(t, 20, &EngineOptions{})
	base := portCActiveReaders(g)
	check := func(name string) {
		t.Helper()
		if got := portCActiveReaders(g); got != base {
			t.Fatalf("%s: %d active snapshots, want %d", name, got, base)
		}
		if got := eng.deferred.Load(); got != 0 {
			t.Fatalf("%s: %d quota units held", name, got)
		}
	}
	open := func(ctx context.Context, q string) *Result {
		t.Helper()
		r, err := eng.RunStreamed(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if portCActiveReaders(g) != base+1 || eng.deferred.Load() != 1 {
			t.Fatal("an open stream holds no snapshot or no quota unit")
		}
		return r
	}

	r := open(context.Background(), "MATCH (n:N) RETURN n.v")
	if _, err := streamDrain(r); err != nil {
		t.Fatal(err)
	}
	check("exhaustion") // released before Close
	_ = r.Close()

	_ = open(context.Background(), "MATCH (n:N) RETURN n.v").Close()
	check("close before the first row")

	r = open(context.Background(), "MATCH (n:N) RETURN n.v")
	r.Next()
	_ = r.Close()
	check("close mid-stream")

	ctx, cancel := context.WithCancel(context.Background())
	r = open(ctx, "MATCH (n:N) RETURN n.v")
	r.Next()
	cancel()
	for r.Next() {
	}
	if !errors.Is(r.Err(), context.Canceled) {
		t.Fatalf("cancelled stream: err = %v", r.Err())
	}
	check("cancelled context")
	_ = r.Close()

	r = open(context.Background(), "MATCH (n:N) RETURN 10 / (n.v - 5) AS x")
	if _, err := streamDrain(r); err == nil {
		t.Fatal("division by zero not reported")
	}
	check("statement error")
	_ = r.Close()
}

// TestStreamed_QuotaFallsBackToMaterialise: past MaxDeferredResults a streamed
// call materialises and still answers; a negative cap never streams.
func TestStreamed_QuotaFallsBackToMaterialise(t *testing.T) {
	t.Parallel()
	eng, g := streamGraph(t, 10, &EngineOptions{MaxDeferredResults: 2})
	ctx := context.Background()
	a, _ := eng.RunStreamed(ctx, "MATCH (n:N) RETURN n.v", nil)
	b, _ := eng.RunStreamed(ctx, "MATCH (n:N) RETURN n.v", nil)
	c, err := eng.RunStreamed(ctx, "MATCH (n:N) RETURN n.v", nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.life == nil || b.life == nil || c.life != nil {
		t.Fatalf("streamed = %v %v %v, want true true false", a.life != nil, b.life != nil, c.life != nil)
	}
	if rows, err := streamDrain(c); err != nil || len(rows) != 10 {
		t.Fatalf("the materialised fallback returned %d rows (err %v), want 10", len(rows), err)
	}
	if got := portCActiveReaders(g); got != 2 {
		t.Fatalf("%d active snapshots with two open streams, want 2", got)
	}
	_ = a.Close()
	d, _ := eng.RunStreamed(ctx, "MATCH (n:N) RETURN n.v", nil)
	if d.life == nil {
		t.Fatal("a freed quota unit was not reused")
	}
	for _, r := range []*Result{b, c, d} {
		_ = r.Close()
	}

	off, _ := streamGraph(t, 3, &EngineOptions{MaxDeferredResults: -1})
	r, _ := off.RunStreamed(ctx, "MATCH (n:N) RETURN n.v", nil)
	if r.life != nil {
		t.Fatal("MaxDeferredResults < 0 still streamed")
	}
	_ = r.Close()
}

// TestStreamed_RevocationEndsTheStreamWithExactRows: a stream whose snapshot the
// retention budget revokes stops with ErrSnapshotTooOld, and every row it
// delivered shows the state at its start, although every node was rewritten.
func TestStreamed_RevocationEndsTheStreamWithExactRows(t *testing.T) {
	t.Parallel()
	eng, g := streamGraph(t, 200, &EngineOptions{})
	r, err := eng.RunStreamed(context.Background(), "MATCH (n:N) RETURN n.k AS k, n.v AS v", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if !r.Next() {
		t.Fatal(r.Err())
	}
	portCSetRetention(g, 1)
	defer portCSetRetention(g, 0)
	for i := int64(0); portCRevoked(g) == 0; i++ {
		if i > 2_000_000 {
			t.Fatalf("no snapshot revoked: %+v", portCRetentionStats(g))
		}
		k := fmt.Sprintf("k%d", i%200)
		if _, err := eng.RunInTx(context.Background(), "MATCH (n:N {k: $k}) SET n.v = -1", map[string]expr.Value{"k": expr.StringValue(k)}); err != nil {
			t.Fatal(err)
		}
	}
	rows := 1
	for r.Next() {
		if v := r.ValueAt(1).(expr.IntegerValue); v < 0 {
			t.Fatalf("row %d of a revoked stream shows a write made after its start (v = %d)", rows, v)
		}
		rows++
	}
	if !errors.Is(r.Err(), mvcc.ErrSnapshotTooOld) {
		t.Fatalf("err = %v after %d rows, want ErrSnapshotTooOld", r.Err(), rows)
	}
	if eng.deferred.Load() != 0 {
		t.Fatal("a revoked stream kept its quota unit")
	}
}

// TestStreamed_IdleStreamDoesNotDefeatRetention: an open, idle stream does not
// hold versions past the budget — the vacuum revokes it and frees them.
func TestStreamed_IdleStreamDoesNotDefeatRetention(t *testing.T) {
	t.Parallel()
	eng, g := streamGraph(t, 1, &EngineOptions{})
	r, err := eng.RunStreamed(context.Background(), "MATCH (n:N) RETURN n.v", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	const budget = 64 << 10
	portCSetRetention(g, budget)
	defer portCSetRetention(g, 0)
	revoked := false
	for i := int64(0); i < 20_000; i++ {
		if err := g.SetNodeProperty("a", "w", lpg.Int64Value(i)); err != nil {
			// The graph's only node key is generated; write through Cypher instead.
			if _, err := eng.RunInTx(context.Background(), "MATCH (n:N) SET n.w = $i", map[string]expr.Value{"i": expr.IntegerValue(i)}); err != nil {
				t.Fatal(err)
			}
		}
		if portCRevoked(g) > 0 {
			revoked = true
			break
		}
	}
	if !revoked {
		t.Fatalf("the idle stream was never revoked; retained %d bytes against a budget of %d", portCLiveUndo(g), budget)
	}
	// With the stream revoked the watermark passes it: retention falls back
	// under the budget within a bounded number of further writes.
	for i := 0; portCLiveUndo(g) > budget; i++ {
		if i > 20_000 {
			t.Fatalf("retained %d bytes after the stream was revoked, budget %d", portCLiveUndo(g), budget)
		}
		if _, err := eng.RunInTx(context.Background(), "MATCH (n:N) SET n.w = 0", nil); err != nil {
			t.Fatal(err)
		}
	}
	if r.Next() || !errors.Is(r.Err(), mvcc.ErrSnapshotTooOld) {
		t.Fatalf("the revoked idle stream: err = %v, want ErrSnapshotTooOld", r.Err())
	}
}

// TestStreamed_CapsEndTheStreamAfterTheRowsBelowThem is decision D5.
func TestStreamed_CapsEndTheStreamAfterTheRowsBelowThem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, _ := streamGraph(t, 10, &EngineOptions{MaxResultRows: 4})
	r, _ := eng.RunStreamed(ctx, "MATCH (n:N) RETURN n.v", nil)
	rows, err := streamDrain(r)
	_ = r.Close()
	if len(rows) != 4 || !errors.Is(err, ErrResultRowsExceeded) {
		t.Fatalf("row cap: %d rows, err %v; want 4 rows then ErrResultRowsExceeded", len(rows), err)
	}
	eng, _ = streamGraph(t, 10, &EngineOptions{MaxResultBytes: 4*perValueOverhead + 1})
	r, _ = eng.RunStreamed(ctx, "MATCH (n:N) RETURN n.v", nil)
	rows, err = streamDrain(r)
	_ = r.Close()
	if len(rows) == 0 || len(rows) >= 10 || !errors.Is(err, ErrResultBytesExceeded) {
		t.Fatalf("byte cap: %d rows, err %v; want some rows then ErrResultBytesExceeded", len(rows), err)
	}
	if eng.deferred.Load() != 0 {
		t.Fatal("a capped stream kept its quota unit")
	}
}

// TestStreamed_RowAtServesOnlyTheCurrentRow is decision D2.
func TestStreamed_RowAtServesOnlyTheCurrentRow(t *testing.T) {
	t.Parallel()
	eng, _ := streamGraph(t, 5, &EngineOptions{})
	r, _ := eng.RunStreamed(context.Background(), "MATCH (n:N) RETURN n.v ORDER BY n.v", nil)
	defer func() { _ = r.Close() }()
	r.Next()
	r.Next()
	if v := r.RowAt(1)[0]; v != expr.IntegerValue(1) {
		t.Fatalf("RowAt(current) = %v, want 1", v)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("RowAt of a past row did not panic")
		}
	}()
	_ = r.RowAt(0)
}

// TestStreamed_WritesStayMaterialised: RunAnyStreamed materialises a writing
// statement (decision D6) and streams a read after the session's own write.
func TestStreamed_WritesStayMaterialised(t *testing.T) {
	t.Parallel()
	eng, _ := streamGraph(t, 3, &EngineOptions{})
	sess := eng.NewSession()
	ctx := context.Background()
	w, err := sess.RunAnyStreamed(ctx, "CREATE (n:N {v: 99}) RETURN n.v AS v", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w.life != nil {
		t.Fatal("a writing statement was streamed")
	}
	_ = w.Close()
	r, err := sess.RunAnyStreamed(ctx, "MATCH (n:N) WHERE n.v = 99 RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.life == nil || !r.Next() || r.ValueAt(0) != expr.IntegerValue(1) {
		t.Fatalf("the streamed read after the session's write: %v (err %v)", r.ValueAt(0), r.Err())
	}
	_ = r.Close()
}

// TestStreamed_FinalizerReleasesADroppedStream: a stream dropped without Close is
// released by the finalizer, which must not block.
func TestStreamed_FinalizerReleasesADroppedStream(t *testing.T) {
	eng, g := streamGraph(t, 20, &EngineOptions{})
	base := portCActiveReaders(g)
	func() {
		r, err := eng.RunStreamed(context.Background(), "MATCH (n:N) RETURN n.v", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Next()
	}()
	for i := 0; eng.deferred.Load() != 0 || portCActiveReaders(g) != base; i++ {
		if i > 200 {
			t.Fatalf("a dropped stream was not released: %d quota units, %d snapshots", eng.deferred.Load(), portCActiveReaders(g))
		}
		runtime.GC()
		runtime.Gosched()
	}
}

// TestStreamed_DirectEntities: a Result switched to direct entity reads exposes
// the RETURN projection's nodes and relationships as Entities whose identity,
// labels, type and properties are those of the boxed values Run returns
// (rmp #1825), and still boxes them for ValueAt.
func TestStreamed_DirectEntities(t *testing.T) {
	t.Parallel()
	eng, _ := streamGraph(t, 6, &EngineOptions{})
	ctx := context.Background()
	for _, q := range []string{
		"MATCH (n:N) RETURN n",
		"MATCH (a)-[r:T]->(b) RETURN a, r, b",
		"MATCH (b)<-[r:T]-(a) RETURN r",
	} {
		want, err := eng.Run(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := eng.RunStreamed(ctx, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !r.ReadEntitiesDirectly() {
			t.Fatalf("%s: not a streamed result", q)
		}
		rows := 0
		for r.Next() {
			if !want.Next() {
				t.Fatalf("%s: more streamed rows than Run's", q)
			}
			for i := range r.Columns() {
				e, ok := r.EntityAt(i)
				if !ok {
					t.Fatalf("%s: column %d is not a direct entity", q, i)
				}
				got := entityAsValue(e)
				if err := r.CheckRow(); err != nil {
					t.Fatal(err)
				}
				if fmt.Sprintf("%#v", got) != fmt.Sprintf("%#v", want.ValueAt(i)) {
					t.Fatalf("%s col %d:\n direct %#v\n Run    %#v", q, i, got, want.ValueAt(i))
				}
				if fmt.Sprintf("%#v", r.ValueAt(i)) != fmt.Sprintf("%#v", want.ValueAt(i)) {
					t.Fatalf("%s col %d: ValueAt %#v, want %#v", q, i, r.ValueAt(i), want.ValueAt(i))
				}
			}
			rows++
		}
		if err := r.Err(); err != nil || rows == 0 || want.Next() {
			t.Fatalf("%s: %d rows, err %v", q, rows, err)
		}
		_ = r.Close()
		_ = want.Close()
	}
}

// entityAsValue rebuilds the boxed value an Entity stands for, from its accessors.
func entityAsValue(e Entity) expr.Value {
	var props expr.MapValue
	err := e.Properties(func(k string, v lpg.PropertyValue) {
		if props == nil {
			props = expr.MapValue{}
		}
		props[k] = PropertyToValue(v)
	})
	if err != nil {
		return expr.StringValue(err.Error()) // equal to no entity
	}
	if e.IsRelationship() {
		return expr.RelationshipValue{ID: e.ID(), StartID: e.StartID(), EndID: e.EndID(), Type: e.Type(), Properties: props}
	}
	return expr.NodeValue{ID: e.ID(), Labels: e.Labels(), Properties: props}
}

// TestStreamed_DirectEntitiesRevocationAndCap: CheckRow fails a row whose
// entities were read after a revocation, and the byte cap trips at the row it
// trips at when the entities are boxed.
func TestStreamed_DirectEntitiesRevocationAndCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, g := streamGraph(t, 50, &EngineOptions{})
	r, _ := eng.RunStreamed(ctx, "MATCH (n:N) RETURN n", nil)
	r.ReadEntitiesDirectly()
	if !r.Next() {
		t.Fatal(r.Err())
	}
	portCSetRetention(g, 1)
	for i := int64(0); portCRevoked(g) == 0; i++ {
		if i > 2_000_000 {
			t.Fatal("no revocation")
		}
		if _, err := eng.RunInTx(ctx, "MATCH (n:N {v: 1}) SET n.w = $i", map[string]expr.Value{"i": expr.IntegerValue(i)}); err != nil {
			t.Fatal(err)
		}
	}
	portCSetRetention(g, 0)
	e, _ := r.EntityAt(0)
	e.Labels()
	if err := r.CheckRow(); !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Fatalf("CheckRow after revocation = %v, want ErrSnapshotTooOld", err)
	}
	if r.Next() || !errors.Is(r.Err(), mvcc.ErrSnapshotTooOld) {
		t.Fatalf("the revoked direct stream went on (err %v)", r.Err())
	}
	_ = r.Close()

	capRows := func(direct bool) (int, error) {
		eng, _ := streamGraph(t, 30, &EngineOptions{MaxResultBytes: 1000})
		r, _ := eng.RunStreamed(ctx, "MATCH (n:N) RETURN n", nil)
		defer func() { _ = r.Close() }()
		if direct {
			r.ReadEntitiesDirectly()
		}
		rows := 0
		for r.Next() {
			if direct {
				e, _ := r.EntityAt(0)
				_ = entityAsValue(e)
				if r.CheckRow() != nil {
					break
				}
			}
			rows++
		}
		return rows, r.Err()
	}
	boxedRows, boxedErr := capRows(false)
	directRows, directErr := capRows(true)
	if !errors.Is(boxedErr, ErrResultBytesExceeded) || !errors.Is(directErr, ErrResultBytesExceeded) || boxedRows != directRows {
		t.Fatalf("byte cap: boxed %d rows (%v), direct %d rows (%v)", boxedRows, boxedErr, directRows, directErr)
	}
}

// TestStreamed_ParallelScanWindow (rmp #3228): a streamed read above the
// parallel threshold runs the parallel scan through its streaming window; its
// rows are the serial plan's rows in the serial plan's order, and closing it
// mid-stream stops every worker (the package's goleak check).
func TestStreamed_ParallelScanWindow(t *testing.T) {
	eng, g := streamGraph(t, 3000, &EngineOptions{ParallelScanThreshold: 10})
	serial := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	ctx := context.Background()
	q := "MATCH (n:N) WHERE n.v % 3 = 0 RETURN n.v AS v"
	want, _ := serial.RunStreamed(ctx, q, nil)
	wantRows, _ := streamDrain(want)
	_ = want.Close()
	before := parallelScanProjectBuildCount.Load()
	r, err := eng.RunStreamed(ctx, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if parallelScanProjectBuildCount.Load() == before {
		t.Fatal("the streamed read did not plan the parallel scan; this test proves nothing")
	}
	gotRows, err := streamDrain(r)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(wantRows) != 1000 || !slices.Equal(wantRows, gotRows) {
		t.Fatalf("windowed %d rows, serial %d rows: not the same sequence", len(gotRows), len(wantRows))
	}

	r, _ = eng.RunStreamed(ctx, "MATCH (n:N) RETURN n.v AS v", nil)
	r.Next()
	_ = r.Close()
}
