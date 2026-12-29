package cypher

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// openMutator3599 begins a transaction and the mutator adapter of one statement
// of it; the transaction is rolled back with t.
func openMutator3599(t *testing.T, eng *Engine) (*pagedMutatorAdapter, *paged.Tx[string, float64]) {
	t.Helper()
	pg := pagedGraphOf(eng.g)
	tx, err := pg.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // already ended when the test committed it
	return newPagedMutator(t.Context(), eng, pg, tx, nil), tx
}

// newEngine3599 returns an engine over an empty in-memory graph.
func newEngine3599(t *testing.T) *Engine {
	t.Helper()
	eng := NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

// bigProps3599 is a property set whose node body does not fit in the slot, so
// that it lies in a dynamic run.
func bigProps3599() []paged.Property {
	props := make([]paged.Property, 0, 8)
	for i := range 8 {
		props = append(props, paged.Property{Key: "k" + strconv.Itoa(i), Value: value.StringValue(strings.Repeat("x", 64))})
	}
	return props
}

// The write path's existence check follows the transaction's own uncommitted
// writes, in any order, and sees nothing of another transaction (rmp #3599).
func TestMutatorNodeExists_FollowsOwnWrites_3599(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	eng := newEngine3599(t)

	seedA, seed := openMutator3599(t, eng)
	want := map[uint64]bool{}
	var ids []uint64
	create := func(tx *paged.Tx[string, float64]) uint64 {
		t.Helper()
		var props []paged.Property
		if r.IntN(2) == 0 {
			props = bigProps3599()
		}
		id, err := tx.CreateNode(t.Context(), []string{"A"}, props)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		return id
	}
	check := func(a *pagedMutatorAdapter, id uint64, want bool, when string) {
		t.Helper()
		got, err := a.nodeExists(id)
		if err != nil || got != want {
			t.Fatalf("%s: nodeExists(%d) = %v, %v; want %v", when, id, got, err, want)
		}
		if a.IsTombstoned(graph.NodeID(id)) == want {
			t.Fatalf("%s: IsTombstoned(%d) = %v", when, id, want)
		}
	}
	for range 8 {
		id := create(seed)
		check(seedA, id, true, "created by the transaction")
		ids = append(ids, id)
		want[id] = true
	}
	if err := seed.Commit(t.Context()); err != nil {
		t.Fatalf("commit: %v", err)
	}

	other, _ := openMutator3599(t, eng) // its snapshot precedes every write below
	a, tx := openMutator3599(t, eng)
	committed := len(ids)
	for range testfw.AtLeast(r, 60) {
		switch id := testfw.Pick(r, ids); {
		case r.IntN(3) == 0:
			id = create(tx)
			ids = append(ids, id)
			want[id] = true
			check(a, id, true, "created")
		case !want[id]: // deleted already
		case r.IntN(2) == 0:
			if err := tx.DeleteNode(t.Context(), id); err != nil {
				t.Fatalf("delete: %v", err)
			}
			want[id] = false
			check(a, id, false, "deleted")
		default:
			if err := tx.SetNodeProperty(t.Context(), id, "p", value.Int64Value(r.Int64())); err != nil {
				t.Fatalf("set: %v", err)
			}
			check(a, id, true, "updated")
		}
		if r.IntN(4) == 0 {
			tx.NextStatement()
		}
	}
	for i, id := range ids {
		check(a, id, want[id], "at the end")
		check(other, id, i < committed, "another transaction")
	}
	check(a, math.MaxUint64, false, "an id outside the id space")
}

// The check reads the node's slot and not its body: one page access, where the
// full read of a node with an out-of-line body makes more (rmp #3599).
func TestMutatorNodeExists_ReadsNoBody_3599(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3599(t)
	a, tx := openMutator3599(t, eng)
	id, err := tx.CreateNode(t.Context(), nil, bigProps3599())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	pager := pagedGraphOf(eng.g).Components().Pager
	// The pager counts the accesses of every goroutine, so the least of several
	// runs is the probe's own count.
	fewest := uint64(math.MaxUint64)
	for i := 0; i < 64 && fewest > 1; i++ {
		if i > 0 {
			time.Sleep(time.Millisecond) // let the background work finish
		}
		before := pager.Stats()
		ok, err := a.nodeExists(id)
		after := pager.Stats()
		if err != nil || !ok {
			t.Fatalf("nodeExists = %v, %v; want true", ok, err)
		}
		fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
	}
	if fewest != 1 {
		t.Fatalf("nodeExists made %d page accesses, want 1", fewest)
	}
}

// BenchmarkMutatorNodeExists measures the write path's existence check of a
// node with an out-of-line body; pages/op is the page accesses of one check.
func BenchmarkMutatorNodeExists(b *testing.B) {
	eng := NewEngine(lpgtest.StringFloat64(b))
	defer func() { _ = eng.Close() }()
	pg := pagedGraphOf(eng.g)
	tx, err := pg.Begin(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // nothing to keep
	id, err := tx.CreateNode(b.Context(), nil, bigProps3599())
	if err != nil {
		b.Fatal(err)
	}
	a := newPagedMutator(b.Context(), eng, pg, tx, nil)
	pager := pg.Components().Pager
	before := pager.Stats()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if ok, err := a.nodeExists(id); err != nil || !ok {
			b.Fatal(ok, err)
		}
	}
	after := pager.Stats()
	b.ReportMetric(float64(after.Hits+after.Faults-before.Hits-before.Faults)/float64(b.N), "pages/op")
}
