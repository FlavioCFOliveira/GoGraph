package count_test

// The bounds of a transaction's count deltas (rmp #4060). Layer: short.

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestTxDeltas_ChargesTheStatement(t *testing.T) {
	testfw.Begin(t)
	pool := memtrack.NewPool(0)
	_, st, err := pool.Begin(t.Context(), 0, 0, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	var td count.TxDeltas
	td.BindStatement(st)
	n := 0
	for ; td.Err() == nil && n < 1<<20; n++ {
		td.Add(count.DegreeKey(uint64(n), 1, count.DirOut), 1)
	}
	if err := td.Err(); !errors.Is(err, memtrack.ErrStatementExceeded) || !strings.Contains(err.Error(), "split the work") {
		t.Fatalf("after %d counters: %v, want ErrStatementExceeded and advice", n, err)
	}
	if n < 10_000 || st.Peak() > 4<<20 {
		t.Errorf("refused after %d counters with a peak of %d bytes", n, st.Peak())
	}
	had := td.Len()
	td.Add(count.NodesKey(), 1)
	if td.Len() != had || td.Get(count.NodesKey()) != 0 {
		t.Error("a delta was taken after the refusal")
	}
	td.Reset()
	if td.Err() != nil || !td.Empty() || st.Used() != 0 {
		t.Errorf("after Reset: %v, empty %v, %d bytes in use", td.Err(), td.Empty(), st.Used())
	}
	st.Close()
	if pool.Used() != 0 {
		t.Errorf("the pool holds %d bytes", pool.Used())
	}
}

// TestTxDeltas_DropsWhatCancelsOut: changes that a transaction takes back do not add up.
func TestTxDeltas_DropsWhatCancelsOut(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	pool := memtrack.NewPool(0)
	_, st, err := pool.Begin(t.Context(), 0, 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var td count.TxDeltas
	td.BindStatement(st)
	want := map[count.Key]int64{}
	for i := range 200_000 {
		k := count.DegreeKey(uint64(i), 1, count.DirOut)
		td.Add(k, 1)
		if i%100 == 0 {
			d := 1 + r.Int64N(3)
			td.Add(k, d)
			want[k] = 1 + d
			continue
		}
		td.Add(k, -1)
	}
	if err := td.Err(); err != nil {
		t.Fatal(err)
	}
	got := td.AppendWAL(nil)
	if len(got) != len(want) || td.Len() != len(want) {
		t.Fatalf("%d deltas, Len %d, want %d", len(got), td.Len(), len(want))
	}
	for _, d := range got {
		if k := count.KeyFromBytes(d.Key); d.Delta != want[k] || td.Get(k) != want[k] {
			t.Fatalf("delta of %v = %d, Get %d, want %d", k, d.Delta, td.Get(k), want[k])
		}
	}
}

func TestTxDeltas_Limit(t *testing.T) {
	testfw.Begin(t)
	var td count.TxDeltas
	for i := range uint64(count.MaxTxDeltas) {
		td.Add(count.DegreeKey(i, 1, count.DirOut), 1)
	}
	if err := td.Err(); err != nil || td.Len() != count.MaxTxDeltas {
		t.Fatalf("at the limit: %v, %d deltas", err, td.Len())
	}
	td.Add(count.DegreeKey(1, 1, count.DirOut), 1) // a counter it has
	if err := td.Err(); err != nil {
		t.Fatal(err)
	}
	td.Add(count.NodesKey(), 1)
	if err := td.Err(); !errors.Is(err, count.ErrTooManyDeltas) || !strings.Contains(err.Error(), "524288") {
		t.Fatalf("past the limit: %v, want ErrTooManyDeltas", err)
	}
}

// TestRetiredCounters_4247: the counters by label pair of a store of an earlier revision. Its
// tree holds entries and its log deltas of them; they are valid keys, decline at every
// snapshot, and neither replay nor fold touches them.
func TestRetiredCounters_4247(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	r := newRig(t)
	keys := []count.Key{retiredKey(count.CounterDegreeSum, 1, count.DirOut, 6, 0), retiredKey(count.CounterTriple, 1, 0, 6, 5)}
	// The entries of the earlier revision, written as its fold wrote them.
	for _, k := range keys {
		r.apply(t, 0, 5, k, 3)
	}
	r.clock.RatchetTo(5)
	if err := r.c.Fold(ctx, 5); err != nil {
		t.Fatal(err)
	}
	r.reopen(t)
	deltas := map[count.Key]int64{count.EdgesKey(1): 1}
	for _, k := range keys {
		if !k.Valid() || !k.Retired() {
			t.Errorf("%v: valid %v, retired %v, want both", k, k.Valid(), k.Retired())
		}
		deltas[k] = -100 // what a stale entry can come to: a fold of it would be refused as corrupt
	}
	if err := r.c.Replay(ctx, commitView(t, 9, deltas)); err != nil {
		t.Fatal(err)
	}
	r.clock.RatchetTo(9)
	for _, k := range keys {
		r.check(t, "retired", k, []read{{s: 5}, {s: 9}})
	}
	r.check(t, "beside them", count.EdgesKey(1), []read{{9, 1, true}})
	folds := r.c.Stats().Folds
	if err := r.c.Fold(ctx, 9); err != nil {
		t.Fatal(err)
	}
	if got := r.c.Stats().Folds - folds; got != 1 {
		t.Errorf("the fold wrote %d entries, want that of the type alone", got)
	}
	for _, k := range []count.Key{count.NodesKey(), count.NodesByLabelKey(1), count.EdgesKey(1), count.WideKey(1), count.DegreeKey(1, 1, count.DirIn)} {
		if k.Retired() {
			t.Errorf("%v is retired", k)
		}
	}
}

// retiredKey returns the key of a counter by label pair (docs/storage-format-v1.md §12.7).
func retiredKey(kind count.CounterKind, rt uint32, dir count.KeyDir, w1, w2 uint64) count.Key {
	return count.Key{uint64(kind)<<56 | uint64(rt)<<24 | uint64(dir), w1, w2}
}
