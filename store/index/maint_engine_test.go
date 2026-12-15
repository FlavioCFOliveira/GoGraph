package index_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Maintenance, recheck and builds of the property indexes over the paged
// engine (task 3502, proving tasks 3438 and 3444): D9a candidates filtered at
// the reader's snapshot, rollback removing exactly the entries the aborted
// transaction inserted, purge reclaiming stale entries, the populating and
// ONLINE-timestamp gates, and CREATE INDEX concurrent with writers.

// openGraphOpts opens an in-memory weightless store with opts and closes it
// with t.
func openGraphOpts(t *testing.T, opts *paged.Options) *graphT {
	t.Helper()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}
	g, err := paged.OpenInMemory(context.Background(), cfg, opts)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// iv is an integer property value.
func iv(i int64) value.PropertyValue { return value.Int64Value(i) }

// mustSeek is seekEq failing t on error.
func mustSeek(ctx context.Context, t *testing.T, p *index.PropIndex, v value.PropertyValue, s mvcc.Snapshot) []uint64 {
	t.Helper()
	got, err := seekEq(ctx, p, v, s)
	if err != nil {
		t.Fatalf("SeekEqual(%v): %v", v, err)
	}
	return got
}

// TestPropIndexRecheckAndPurge proves D9a on the write paths: an uncommitted
// insert is a raw entry that only its own transaction sees; an overwrite, a
// label removal and a delete leave the old entry as a candidate that newer
// snapshots filter out while an older snapshot still finds it; purge then
// removes exactly the unjustified entries once no snapshot needs them.
func TestPropIndexRecheckAndPurge(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "rp", "L", "p", record.SchemaNodes, kindBTree)
	var nOver, nUnlabel, nDelete uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		if nOver, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(9)}}); err != nil {
			return err
		}
		if nUnlabel, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(20)}}); err != nil {
			return err
		}
		nDelete, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(30)}})
		return err
	})

	t.Run("uncommitted insert", func(t *testing.T) {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		id, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(7)}})
		if err != nil {
			t.Fatal(err)
		}
		if !rawEntry(ctx, t, g, p, iv(7), id) {
			t.Fatal("writer inserted no entry")
		}
		s, done := newestSnapshot(ctx, t, g)
		if got := mustSeek(ctx, t, p, iv(7), s); len(got) != 0 {
			t.Fatalf("reader sees uncommitted entry: %v", got)
		}
		done()
		if got := mustSeek(ctx, t, p, iv(7), tx.Snapshot()); !slices.Equal(got, []uint64{id}) {
			t.Fatalf("own transaction: %v, want [%d]", got, id)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if rawEntry(ctx, t, g, p, iv(7), id) {
			t.Fatal("rollback left the aborted transaction's entry")
		}
	})

	t.Run("old snapshot keeps candidates", func(t *testing.T) {
		old, closeOld := newestSnapshot(ctx, t, g)
		ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[int, float64]) error {
			if err := tx.SetNodeProperty(ctx, nOver, "p", iv(10)); err != nil {
				return err
			}
			if _, err := tx.RemoveLabel(ctx, nUnlabel, "L"); err != nil {
				return err
			}
			return tx.DeleteNode(ctx, nDelete)
		})
		if err != nil {
			t.Fatal(err)
		}
		cur, closeCur := newestSnapshot(ctx, t, g)
		tests := []struct {
			name     string
			v        int64
			old, cur []uint64
		}{
			{"overwritten value", 9, []uint64{nOver}, nil},
			{"new value", 10, nil, []uint64{nOver}},
			{"label removed", 20, []uint64{nUnlabel}, nil},
			{"node deleted", 30, []uint64{nDelete}, nil},
		}
		for _, tc := range tests {
			if got := mustSeek(ctx, t, p, iv(tc.v), old); !slices.Equal(got, tc.old) {
				t.Errorf("%s at the old snapshot: %v, want %v", tc.name, got, tc.old)
			}
			if got := mustSeek(ctx, t, p, iv(tc.v), cur); !slices.Equal(got, tc.cur) {
				t.Errorf("%s at the new snapshot: %v, want %v", tc.name, got, tc.cur)
			}
		}
		// The old snapshot pins the stale entries.
		for _, e := range []struct {
			v  int64
			id uint64
		}{{9, nOver}, {20, nUnlabel}, {30, nDelete}} {
			if !rawEntry(ctx, t, g, p, iv(e.v), e.id) {
				t.Fatalf("entry (%d, %d) removed while a snapshot needs it", e.v, e.id)
			}
		}
		closeOld()
		closeCur()
		awaitPurged(t, g, ts)
		for _, e := range []struct {
			v    int64
			id   uint64
			want bool
		}{{9, nOver, false}, {10, nOver, true}, {20, nUnlabel, false}, {30, nDelete, false}} {
			if got := rawEntry(ctx, t, g, p, iv(e.v), e.id); got != e.want {
				t.Errorf("after purge entry (%d, %d) present %v, want %v", e.v, e.id, got, e.want)
			}
		}
	})
}

// TestPropIndexAbortedMaintenance proves that a rolled-back transaction
// leaves no visible and no raw entry of its own, and that the rollback
// keeps an entry the transaction re-wrote but did not insert (the insert of
// an existing entry writes no IDXINS undo).
func TestPropIndexAbortedMaintenance(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "ab", "A", "p", record.SchemaNodes, kindHash)
	var n uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		n, err = tx.CreateNode(ctx, []string{"A"}, []paged.Property{{Key: "p", Value: iv(5)}})
		return err
	})
	tests := []struct {
		name string
		run  func(tx *paged.Tx[int, float64]) (uint64, error) // returns a created id or 0
	}{
		{"create", func(tx *paged.Tx[int, float64]) (uint64, error) {
			return tx.CreateNode(ctx, []string{"A"}, []paged.Property{{Key: "p", Value: iv(6)}})
		}},
		{"set and set back", func(tx *paged.Tx[int, float64]) (uint64, error) {
			if err := tx.SetNodeProperty(ctx, n, "p", iv(6)); err != nil {
				return 0, err
			}
			return 0, tx.SetNodeProperty(ctx, n, "p", iv(5))
		}},
		{"label added", func(tx *paged.Tx[int, float64]) (uint64, error) {
			id, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: iv(6)}})
			if err != nil {
				return 0, err
			}
			_, err = tx.AddLabel(ctx, id, "A")
			return id, err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			id, err := tc.run(tx)
			if err != nil {
				t.Fatal(err)
			}
			if id != 0 && !rawEntry(ctx, t, g, p, iv(6), id) {
				t.Fatal("no entry before the rollback")
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			s, done := newestSnapshot(ctx, t, g)
			defer done()
			if got := mustSeek(ctx, t, p, iv(6), s); len(got) != 0 {
				t.Fatalf("aborted value visible: %v", got)
			}
			if id != 0 && rawEntry(ctx, t, g, p, iv(6), id) {
				t.Fatal("rollback left an entry")
			}
			if rawEntry(ctx, t, g, p, iv(6), n) {
				t.Fatal("rollback left the entry of the overwritten value")
			}
			if !rawEntry(ctx, t, g, p, iv(5), n) {
				t.Fatal("rollback removed the committed entry")
			}
			if got := mustSeek(ctx, t, p, iv(5), s); !slices.Equal(got, []uint64{n}) {
				t.Fatalf("committed value: %v, want [%d]", got, n)
			}
		})
	}
}

// TestPropIndexGates proves the reader gates of tasks 3444 and DECISION 554:
// a populating index is maintained by writers but used by no reader, and an
// index is usable only at snapshots at or after its ONLINE commit.
func TestPropIndexGates(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	k := g.Kernel()

	t.Run("online timestamp", func(t *testing.T) {
		_, p := createIndex(ctx, t, g, "gate", "G", "p", record.SchemaNodes, kindBTree)
		ts := p.OnlineTS()
		if ts == 0 || p.Populating() {
			t.Fatalf("OnlineTS %d, populating %v after CreateIndex", ts, p.Populating())
		}
		d := p.Def()
		for _, tc := range []struct {
			start uint64
			want  bool
		}{{ts - 1, false}, {ts, true}, {ts + 1, true}} {
			if got := p.UsableAt(tc.start); got != tc.want {
				t.Errorf("UsableAt(%d) = %v, want %v (online at %d)", tc.start, got, tc.want, ts)
			}
			_, found := k.FindIndex(mvcc.Snapshot{StartTS: tc.start}, d.Entity, d.Token, d.PropKey)
			if found != tc.want {
				t.Errorf("FindIndex at %d = %v, want %v", tc.start, found, tc.want)
			}
		}
	})

	t.Run("populating", func(t *testing.T) {
		lbl, err := g.TokenIDs().InternLabel(ctx, "Pop")
		if err != nil {
			t.Fatal(err)
		}
		key, err := g.TokenIDs().InternPropertyKey(ctx, "p")
		if err != nil {
			t.Fatal(err)
		}
		const tree = btree.FirstUserTree + 3000
		x := g.Components().Indexes
		if err := g.Components().Directory.Create(ctx, tree, index.PropertyDescriptor()); err != nil {
			t.Fatal(err)
		}
		def := index.PropDef{TreeID: tree, Token: uint32(lbl) + 1, PropKey: uint32(key) + 1, Entity: index.EntityNode}
		p, err := x.RegisterPopulating(ctx, def)
		if err != nil {
			t.Fatal(err)
		}
		defer x.Unregister(tree)
		var id uint64
		ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[int, float64]) error {
			var err error
			id, err = tx.CreateNode(ctx, []string{"Pop"}, []paged.Property{{Key: "p", Value: iv(1)}})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !rawEntry(ctx, t, g, p, iv(1), id) {
			t.Fatal("writer did not maintain the populating index")
		}
		if p.UsableAt(ts) || !p.Populating() {
			t.Fatal("populating index usable")
		}
		if _, found := k.FindIndex(mvcc.Snapshot{StartTS: ts}, index.EntityNode, def.Token, def.PropKey); found {
			t.Fatal("FindIndex returned a populating index")
		}
		x.MarkOnline(tree, ts+1)
		if p.Populating() || p.UsableAt(ts) || !p.UsableAt(ts+1) {
			t.Fatalf("after MarkOnline(%d): populating %v, usable at %d %v, at %d %v",
				ts+1, p.Populating(), ts, p.UsableAt(ts), ts+1, p.UsableAt(ts+1))
		}
	})
}

// TestCreateIndexConcurrentWriters proves the online build (task 3444
// DECISIONs 4951, 4980): CREATE INDEX runs while writers create nodes,
// overwrite and remove the indexed property, unlabel and delete nodes; once
// it returns, every seek at a newer snapshot equals the final committed
// state, so every write committed during the build was captured and every
// stale value is filtered. The writers run until the build returns (at most
// maxOps each). Run under -race with seeded fsync latency.
func TestCreateIndexConcurrentWriters(t *testing.T) {
	ctx := context.Background()
	g := openGraphOpts(t, &paged.Options{PageCacheBytes: 16 << 20, SyncLatency: synclatency.ForTest(t)})
	const (
		writers   = 4
		perWriter = 40
		values    = 13
		maxOps    = 400
	)
	// Each writer owns its nodes; final[w][id] is the last committed value
	// (absent: no indexed value).
	final := make([]map[uint64]int64, writers)
	owned := make([][]uint64, writers)
	for w := range writers {
		final[w] = make(map[uint64]int64)
		update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
			owned[w] = owned[w][:0]
			for i := range perWriter {
				v := int64((w*perWriter + i) % values)
				id, err := tx.CreateNode(ctx, []string{"C"}, []paged.Property{{Key: "p", Value: iv(v)}})
				if err != nil {
					return err
				}
				owned[w] = append(owned[w], id)
			}
			return nil
		})
		for i, id := range owned[w] {
			final[w][id] = int64((w*perWriter + i) % values)
		}
	}
	start, stop := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := range writers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 3502)) //nolint:gosec // G404: a seeded, reproducible workload, not a secret
			<-start
			for range maxOps {
				select {
				case <-stop:
					return
				default:
				}
				id := owned[w][rng.IntN(len(owned[w]))]
				_, live := final[w][id]
				op, v := rng.IntN(5), int64(rng.IntN(values))
				var created uint64
				ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[int, float64]) error {
					created = 0
					switch {
					case op == 4 || !live:
						id, err := tx.CreateNode(ctx, []string{"C"}, []paged.Property{{Key: "p", Value: iv(v)}})
						created = id
						return err
					case op <= 1:
						return tx.SetNodeProperty(ctx, id, "p", iv(v))
					case op == 2:
						_, err := tx.RemoveNodeProperty(ctx, id, "p")
						return err
					}
					return tx.DeleteNode(ctx, id)
				})
				if err == nil {
					// Session order: the writer's next transaction must see
					// this commit (a later snapshot may start below it while
					// an older commit is still being published).
					err = g.AwaitVisible(ctx, ts)
				}
				if err != nil {
					errs <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
				switch {
				case created != 0:
					owned[w] = append(owned[w], created)
					final[w][created] = v
				case op <= 1:
					final[w][id] = v
				default:
					delete(final[w], id)
				}
			}
		})
	}
	close(start)
	_, p := createIndex(ctx, t, g, "conc", "C", "p", record.SchemaNodes, kindBTree)
	close(stop) // the writers ran for the whole build
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	s, done := newestSnapshot(ctx, t, g)
	defer done()
	for v := range int64(values) {
		var want []uint64
		for w := range writers {
			for id, fv := range final[w] {
				if fv == v {
					want = append(want, id)
				}
			}
		}
		slices.Sort(want)
		if got := mustSeek(ctx, t, p, iv(v), s); !slices.Equal(got, want) {
			t.Fatalf("value %d: index %v, committed state %v", v, got, want)
		}
	}
}

// TestPopulateIndexResumeCatchUp proves the resume path of an interrupted
// build (task 3444 FINDING 4994): a POPULATING index already registered
// skips the bulk phase, so its catch-up scan alone must insert the values
// written before the registration (never maintained) beside those written
// after it (maintained by writers). PopulateIndex refuses a definition that
// is not POPULATING.
func TestPopulateIndexResumeCatchUp(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	ts := g.Tokens()
	lbl, err := ts.Create(ctx, record.TokenLabel, "Res")
	if err != nil {
		t.Fatal(err)
	}
	key, err := ts.Create(ctx, record.TokenPropKey, "p")
	if err != nil {
		t.Fatal(err)
	}
	var id uint32
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		id, err = tx.CreateSchema(ctx, record.SchemaDef{
			Name: "res", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: kindBTree,
			TokenID: lbl, PropKeyID: key, State: record.SchemaPopulating,
		})
		return err
	})
	create := func(v int64) uint64 {
		var n uint64
		update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
			var err error
			n, err = tx.CreateNode(ctx, []string{"Res"}, []paged.Property{{Key: "p", Value: iv(v)}})
			return err
		})
		return n
	}
	before := create(1) // no index registered: no entry
	tree := schemaTree(ctx, t, g, id)
	p, err := g.Components().Indexes.RegisterPopulating(ctx, index.PropDef{TreeID: tree, Token: lbl, PropKey: key, Entity: index.EntityNode})
	if err != nil {
		t.Fatal(err)
	}
	after := create(1) // maintained
	if rawEntry(ctx, t, g, p, iv(1), before) || !rawEntry(ctx, t, g, p, iv(1), after) {
		t.Fatal("setup: unexpected maintenance before PopulateIndex")
	}
	if err := g.PopulateIndex(ctx, id); err != nil {
		t.Fatal(err)
	}
	s, done := newestSnapshot(ctx, t, g)
	defer done()
	want := []uint64{before, after}
	slices.Sort(want)
	if got := mustSeek(ctx, t, p, iv(1), s); !slices.Equal(got, want) {
		t.Fatalf("after resume: %v, want %v", got, want)
	}
	if !p.UsableAt(s.StartTS) {
		t.Fatal("resumed index not ONLINE")
	}
	if err := g.PopulateIndex(ctx, id); !errors.Is(err, paged.ErrNotPopulating) {
		t.Fatalf("PopulateIndex of an ONLINE index: %v, want ErrNotPopulating", err)
	}
}
