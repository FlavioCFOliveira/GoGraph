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

func TestRelKeys_Bound(t *testing.T) {
	testfw.Begin(t)
	labels := func(n int) []uint32 {
		out := make([]uint32, n)
		for i := range out {
			out[i] = uint32(i + 1)
		}
		return out
	}
	for _, tc := range []struct{ src, dst, want int }{{0, 0, 2}, {1, 1, 8}, {32, 32, 2178}, {33, 32, 66}, {32, 33, 66}, {3000, 3000, 2}} {
		n := 0
		for range count.RelKeys(labels(tc.src), 7, labels(tc.dst), true) {
			n++
		}
		if n != tc.want {
			t.Errorf("%d and %d labels: %d counters, want %d", tc.src, tc.dst, n, tc.want)
		}
	}
}

// TestCounts_ReplayedWideNodes: the counters of a label that a wide node carries decline from
// the replay of its commit on, before any fold.
func TestCounts_ReplayedWideNodes(t *testing.T) {
	testfw.Begin(t)
	r := newRig(t)
	ts := r.clock.NextCommitTS()
	v := commitView(t, ts, map[count.Key]int64{count.WideKey(count.AnyLabel): 1, count.WideKey(5): 1, count.DegreeSumKey(6, 1, count.DirOut): 3})
	if err := r.c.Replay(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	r.clock.PublishCommitTS(ts)
	r.check(t, "wide label", count.DegreeSumKey(5, 1, count.DirOut), []read{{s: ts}})
	r.check(t, "wide end", count.TripleKey(6, 1, 5), []read{{s: ts}})
	r.check(t, "narrow label", count.DegreeSumKey(6, 1, count.DirOut), []read{{s: ts, want: 3, ok: true}})
}
