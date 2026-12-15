package count_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The durable count store (task 3502, proving task 3442; decision D24):
// exact-or-nothing reads at a snapshot, Fold / Trim / Replay, the negative
// count invariant, concurrent publication, and counts that survive a clean
// restart and a crash of the paged engine. Store directories follow TMPDIR
// (the RAM drive in targeted runs).

// rig is a Counts over the COUNTS tree of an in-memory paged store through
// which nothing is written, with its own clock and horizon, so a test sets
// every timestamp. reopen builds a fresh Counts over the same tree: the RAM
// state a restart loses, with the folded entries kept.
type rig struct {
	g       *paged.Graph[int, float64]
	clock   *mvcc.Clock
	horizon *mvcc.Horizon
	budget  *memtrack.Budget
	c       *count.Counts
	n       int
}

func newRig(t testing.TB) *rig {
	t.Helper()
	ctx := context.Background()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	b, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{g: g, clock: &mvcc.Clock{}, horizon: &mvcc.Horizon{}, budget: b}
	r.reopen(t)
	return r
}

func (r *rig) reopen(t testing.TB) {
	t.Helper()
	comp := r.g.Components()
	tree, err := comp.Directory.Open(context.Background(), btree.TreeCounts)
	if err != nil {
		t.Fatal(err)
	}
	r.n++
	acct, err := r.budget.Account("counts-test-" + string(rune('a'+r.n)))
	if err != nil {
		t.Fatal(err)
	}
	r.c, err = count.NewCounts(count.CountsConfig{Tree: tree, Logger: comp.Logger, WAL: comp.WAL, Clock: r.clock, Horizon: r.horizon, Account: acct})
	if err != nil {
		t.Fatal(err)
	}
}

// apply publishes delta on k at commit ts through Prepare and Apply.
func (r *rig) apply(t testing.TB, stream int, ts uint64, k count.Key, delta int64) {
	t.Helper()
	var td count.TxDeltas
	td.Add(k, delta)
	if err := r.c.Prepare(&td); err != nil {
		t.Fatal(err)
	}
	r.c.Apply(stream, ts, &td)
}

// count reads k at s, failing on error.
func (r *rig) count(t testing.TB, k count.Key, s uint64, own *count.TxDeltas) (int64, bool) {
	t.Helper()
	n, ok, err := r.c.Count(context.Background(), k, s, own)
	if err != nil {
		t.Fatal(err)
	}
	return n, ok
}

// commitView encodes a COMMIT main of ts carrying deltas.
func commitView(t *testing.T, ts uint64, deltas map[count.Key]int64) wal.CommitView {
	t.Helper()
	var td count.TxDeltas
	for k, d := range deltas {
		td.Add(k, d)
	}
	main, err := wal.AppendCommitMain(nil, wal.CommitMain{CommitTS: ts, Deltas: td.AppendWAL(nil)})
	if err != nil {
		t.Fatal(err)
	}
	v, err := wal.DecodeCommitMain(main)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

type read struct {
	s    uint64
	want int64
	ok   bool
}

// check asserts every read of k.
func (r *rig) check(t *testing.T, step string, k count.Key, reads []read) {
	t.Helper()
	for _, rd := range reads {
		n, ok := r.count(t, k, rd.s, nil)
		if ok != rd.ok || (ok && n != rd.want) {
			t.Errorf("%s: Count at %d = %d, %v; want %d, %v", step, rd.s, n, ok, rd.want, rd.ok)
		}
	}
}

// TestCountsExactOrNothing walks one counter through publication, fold,
// trim, a pinned reader and a restart (D24): every read is the exact value
// at its snapshot plus the reader's own deltas, or a decline when the RAM
// log no longer holds the snapshot's state — never a wrong number.
func TestCountsExactOrNothing(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	k := count.NodesByLabelKey(5)
	other := count.EdgesKey(count.AnyType)
	r.apply(t, 1, 10, k, 3)
	r.apply(t, 2, 20, k, 2)
	r.apply(t, 3, 20, other, 1)
	r.clock.RatchetTo(20)
	r.check(t, "published", k, []read{{5, 0, true}, {10, 3, true}, {15, 3, true}, {20, 5, true}, {99, 5, true}})
	var own count.TxDeltas
	own.Add(k, -1)
	if n, ok := r.count(t, k, 20, &own); !ok || n != 4 {
		t.Fatalf("own deltas: %d, %v; want 4", n, ok)
	}

	// A reader pinned at 12 keeps the log above it.
	slot := r.horizon.Enter(12)
	if err := r.c.Fold(ctx, r.clock.ReadTS()); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Trim(ctx); err != nil {
		t.Fatal(err)
	}
	r.check(t, "folded, reader at 12", k, []read{{5, 0, false}, {10, 3, true}, {12, 3, true}, {20, 5, true}})
	r.horizon.Leave(slot)

	// Nobody pinned: the counter is evicted; older snapshots decline.
	if err := r.c.Trim(ctx); err != nil {
		t.Fatal(err)
	}
	if st := r.c.Stats(); st.Folds == 0 || st.Evictions == 0 {
		t.Fatalf("stats after fold and trim: %+v", st)
	}
	r.check(t, "evicted", k, []read{{19, 0, false}, {20, 5, true}, {30, 5, true}})
	r.apply(t, 4, 30, k, 4)
	r.clock.RatchetTo(30)
	r.check(t, "reloaded", k, []read{{19, 0, false}, {25, 5, true}, {30, 9, true}})
	if err := r.c.Fold(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if r.c.Stats().Declines == 0 {
		t.Fatal("declines not counted")
	}

	// Restart: the RAM log is lost; the folded entry holds (9, 30).
	r.reopen(t)
	r.check(t, "restarted", k, []read{{29, 0, false}, {30, 9, true}})
}

// TestCountsReplay proves the recovery rule (task 3442 DECISION 4522): a
// recovered delta enters RAM iff its commit ts is above the entry's
// lastChangeTS, so replaying the WAL tail after a crash in the middle of a
// fold counts every commit exactly once; invalid records are corruption.
func TestCountsReplay(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	a, b := count.NodesByLabelKey(1), count.TripleKey(1, 2, 3)
	r.apply(t, 0, 10, a, 5)
	r.apply(t, 0, 10, b, 1)
	r.apply(t, 0, 20, a, 2)
	r.clock.RatchetTo(20)
	if err := r.c.Fold(ctx, 20); err != nil { // a: (7, 20), b: (1, 10)
		t.Fatal(err)
	}
	r.reopen(t)
	tail := []struct {
		ts     uint64
		deltas map[count.Key]int64
	}{
		{10, map[count.Key]int64{a: 5, b: 1}},   // folded into both
		{20, map[count.Key]int64{a: 2}},         // folded into a
		{25, map[count.Key]int64{a: 1, b: 10}},  // after both folds
		{30, map[count.Key]int64{a: -3, b: -1}}, // after both folds
	}
	for _, c := range tail {
		if err := r.c.Replay(ctx, commitView(t, c.ts, c.deltas)); err != nil {
			t.Fatalf("Replay %d: %v", c.ts, err)
		}
	}
	r.clock.RatchetTo(30)
	r.check(t, "replayed a", a, []read{{30, 5, true}, {99, 5, true}})
	r.check(t, "replayed b", b, []read{{30, 10, true}})
	// Replaying the same tail twice (a second crash before any fold) after
	// a restart gives the same counts.
	r.reopen(t)
	for _, c := range tail {
		if err := r.c.Replay(ctx, commitView(t, c.ts, c.deltas)); err != nil {
			t.Fatal(err)
		}
	}
	r.check(t, "replayed again", a, []read{{30, 5, true}})

	bad := []struct {
		name string
		v    wal.CommitView
	}{
		{"timestamp in the txid range", commitView(t, mvcc.TxIDBase, map[count.Key]int64{a: 1})},
		{"invalid key", commitView(t, 40, map[count.Key]int64{{0xFF << 56, 0, 0}: 1})},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if err := r.c.Replay(ctx, tc.v); !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("err = %v, want corruption", err)
			}
		})
	}
}

// TestCountsNegativeFoldFailsStop proves the invariant check of a fold: a
// counter that would fold below zero is ErrCountInvariant (a corruption),
// and the entry on disk keeps its last valid value.
func TestCountsNegativeFoldFailsStop(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	k := count.NodesKey()
	r.apply(t, 0, 10, k, 2)
	if err := r.c.Fold(ctx, 10); err != nil {
		t.Fatal(err)
	}
	r.apply(t, 0, 20, k, -3)
	err := r.c.Fold(ctx, 20)
	if !errors.Is(err, count.ErrCountInvariant) || !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("Fold = %v, want ErrCountInvariant", err)
	}
	r.reopen(t)
	r.check(t, "after the refused fold", k, []read{{10, 2, true}})
}

// TestCountsConcurrentPublication publishes deltas of one hot counter and
// of private counters from 8 goroutines while readers read, then folds and
// trims while a second wave publishes above the fold frontier: every
// snapshot at or above the frontier reads the exact sum of the deltas at or
// below it. Run under -race.
func TestCountsConcurrentPublication(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	hot := count.EdgesKey(7)
	const (
		workers = 8
		per     = 200
	)
	// Commit timestamps are unique: worker w publishes ts = 1 + w + workers*i.
	// The delta of ts is ts%5 - 2, so every prefix sum is known.
	delta := func(ts uint64) int64 { return int64(ts%5) - 2 + 3 } // positive: no negative fold
	sumTo := func(s uint64) int64 {
		var n int64
		for ts := uint64(1); ts <= s; ts++ {
			n += delta(ts)
		}
		return n
	}
	wave := func(from, to int) {
		var wg sync.WaitGroup
		for w := range workers {
			wg.Go(func() {
				for i := from; i < to; i++ {
					ts := uint64(1 + w + workers*i)
					var td count.TxDeltas
					td.Add(hot, delta(ts))
					td.Add(count.NodesByLabelKey(uint32(w+1)), 1)
					if err := r.c.Prepare(&td); err != nil {
						t.Error(err)
						return
					}
					r.c.Apply(w, ts, &td)
				}
			})
		}
		wg.Go(func() { // a concurrent reader: reads must not fail or race
			for range per {
				if _, _, err := r.c.Count(ctx, hot, uint64(workers*to), nil); err != nil {
					t.Error(err)
					return
				}
			}
		})
		wg.Wait()
	}
	wave(0, per/2)
	frontier := uint64(workers * per / 2)
	r.clock.RatchetTo(frontier)
	var wg sync.WaitGroup
	wg.Go(func() { wave(per/2, per) })
	wg.Go(func() {
		if err := r.c.Fold(ctx, frontier); err != nil {
			t.Error(err)
		}
		if err := r.c.Trim(ctx); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	end := uint64(workers * per)
	rng := rand.New(rand.NewPCG(3502, 3442)) //nolint:gosec // G404: a seeded, reproducible workload, not a secret
	for range 50 {
		s := frontier + rng.Uint64N(end-frontier+1)
		n, ok := r.count(t, hot, s, nil)
		if !ok || n != sumTo(s) {
			t.Fatalf("Count at %d = %d, %v; want %d", s, n, ok, sumTo(s))
		}
	}
	for w := range workers {
		if n, ok := r.count(t, count.NodesByLabelKey(uint32(w+1)), end, nil); !ok || n != per {
			t.Fatalf("worker %d counter = %d, %v; want %d", w, n, ok, per)
		}
	}
	r.clock.RatchetTo(end)
	if err := r.c.Fold(ctx, end); err != nil {
		t.Fatal(err)
	}
	r.reopen(t)
	if n, ok := r.count(t, hot, end, nil); !ok || n != sumTo(end) {
		t.Fatalf("after fold and restart: %d, %v; want %d", n, ok, sumTo(end))
	}
}

// --- engine level: counts through transactions, checkpoints and restarts ---

type pOpened = store.Opened[int, float64]

func openStore(t *testing.T, dir string) *pOpened {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), dir, store.Options[int, float64]{Codec: txn.NewIntCodec()},
		&paged.Options{PageCacheBytes: 8 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40, Streams: 16})
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	return o
}

// labelCount reads the node count of label at the newest snapshot.
func labelCount(t *testing.T, g *paged.Graph[int, float64], label string) (int64, bool, uint64) {
	t.Helper()
	ctx := context.Background()
	id, found, err := g.TokenIDs().Label(ctx, label)
	if err != nil || !found {
		t.Fatalf("label %s: %v %v", label, found, err)
	}
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	s := v.(*paged.ReadView[int, float64]).PagedSnapshot().StartTS
	n, ok, err := g.Components().Counts.Count(ctx, count.NodesByLabelKey(uint32(id)+1), s, nil)
	if err != nil {
		t.Fatal(err)
	}
	return n, ok, s
}

// createLabelled commits n nodes labelled label and returns the commit ts.
func createLabelled(t *testing.T, g *paged.Graph[int, float64], label string, n int) uint64 {
	t.Helper()
	ctx := context.Background()
	ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[int, float64]) error {
		for range n {
			if _, err := tx.CreateNode(ctx, []string{label}, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// TestCountsEngineRestart proves D24 end to end on the paged engine: a
// transaction's own creates are counted for it alone; after a checkpoint
// folds and evicts the counter, a snapshot older than its last change
// declines and a newer one reads it exactly; the count survives a clean
// restart, and a crash image taken after more commits (no checkpoint)
// recovers the exact count by replay.
func TestCountsEngineRestart(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dir := filepath.Join(base, "db")
	o := openStore(t, dir)
	g := o.Paged()
	ts1 := createLabelled(t, g, "Cnt", 3)
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.CreateNode(ctx, []string{"Cnt"}, nil); err != nil {
		t.Fatal(err)
	}
	lid, _, _ := g.TokenIDs().Label(ctx, "Cnt")
	k := count.NodesByLabelKey(uint32(lid) + 1)
	if n, ok, err := g.Components().Counts.Count(ctx, k, tx.StartTS(), tx.CountDeltas()); err != nil || !ok || n != 4 {
		t.Fatalf("own view: %d, %v, %v; want 4", n, ok, err)
	}
	if n, ok, _ := labelCount(t, g, "Cnt"); !ok || n != 3 {
		t.Fatalf("other reader sees %d, %v; want 3", n, ok)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	ts2 := createLabelled(t, g, "Cnt", 2)
	if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n, ok, err := g.Components().Counts.Count(ctx, k, ts1, nil); err != nil || ok {
		t.Fatalf("snapshot %d older than the last change %d: %d, %v, %v; want a decline", ts1, ts2, n, ok, err)
	}
	if n, ok, _ := labelCount(t, g, "Cnt"); !ok || n != 5 {
		t.Fatalf("after checkpoint: %d, %v; want 5", n, ok)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}

	o = openStore(t, dir)
	g = o.Paged()
	if n, ok, _ := labelCount(t, g, "Cnt"); !ok || n != 5 {
		t.Fatalf("after clean restart: %d, %v; want 5", n, ok)
	}
	createLabelled(t, g, "Cnt", 4)
	update := func() {
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			id, err := tx.CreateNode(ctx, []string{"Cnt"}, nil)
			if err != nil {
				return err
			}
			return tx.DeleteNode(ctx, id) // net zero in one transaction
		}); err != nil {
			t.Fatal(err)
		}
	}
	update()
	crash := filepath.Join(base, "crash")
	crashCopy(t, dir, crash)
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	o = openStore(t, crash)
	defer func() {
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	}()
	if n, ok, _ := labelCount(t, o.Paged(), "Cnt"); !ok || n != 9 {
		t.Fatalf("after crash recovery: %d, %v; want 9", n, ok)
	}
}

// crashCopy copies the open, quiescent store directory src to dst as a
// kill -9 image (store/recovery's crash model): the data files under pages/
// first, then the WAL and control files.
func crashCopy(t *testing.T, src, dst string) {
	t.Helper()
	var data, rest []string
	err := filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rel, pagefile.PagesDir+string(filepath.Separator)) {
			data = append(data, rel)
		} else {
			rest = append(rest, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range append(data, rest...) {
		b, err := os.ReadFile(filepath.Join(src, rel)) //nolint:gosec // G304: a file of the test's own t.TempDir store
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, rel), b, 0o600); err != nil { //nolint:gosec // G703: rel is relative to the test's own t.TempDir store
			t.Fatal(err)
		}
	}
}
