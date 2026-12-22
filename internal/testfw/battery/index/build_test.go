package index_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	// spillNodes and spillValueBytes size the populated store of
	// TestIndexBuildSpill: about 1.7 MB of index entries, above the sort chunk
	// the hog leaves (spillChunk), so the sort writes at least two runs.
	spillNodes      = 8000
	spillValueBytes = 200
	// spillChunk is the shared-pool memory the hog leaves free: the index
	// build's sort chunk (sortChunk: the pool's free bytes, at least 64 KiB)
	// plus headroom for the metadata the build charges meanwhile.
	spillChunk = 1 << 20
	// spillBatch is the number of nodes one load transaction creates.
	spillBatch = 1000
)

// budgetTune gives a store without a memory bound a finite budget: the page
// cache, the WAL buffer and 64 MiB of shared remainder.
func budgetTune(o *paged.Options) {
	if o.MemoryBudgetBytes > 0 {
		return
	}
	pc, wb := o.PageCacheBytes, o.WALBufferBytes
	if pc == 0 {
		pc = paged.DefaultPageCacheBytes
	}
	if wb == 0 {
		wb = 16 << 20
	}
	o.MemoryBudgetBytes = pc + wb + 64<<20
}

// TestIndexBuildSpill: CreateIndex on a store holding 8 000 nodes with a
// distinct 200-byte indexed value, while a hog account holds all of the shared
// memory pool but 1 MiB, builds the index through the external sort: the build
// creates its run directory (.index-build-*) through the store's data
// filesystem, and the index then holds exactly the nodes: an equality seek of
// every value returns its node alone, and a seek of every string returns all
// of them. (The model duel is not used: its equality-seek oracle compares every
// value with every other, quadratic in the 8 000 values.)
func TestIndexBuildSpill(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env, storetest.WithTune(budgetTune))
	var spills atomic.Int64
	s.Faults().FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindMkdirAll && strings.Contains(op.Path, ".index-build-") {
			spills.Add(1)
		}
		return nil
	})
	g := s.Graph()
	type node struct {
		id  uint64
		val value.PropertyValue
	}
	nodes := make([]node, 0, spillNodes)
	for lo := 0; lo < spillNodes; lo += spillBatch {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		batch := nodes[len(nodes):]
		for i := lo; i < min(lo+spillBatch, spillNodes); i++ {
			v := value.StringValue(spillValue(r, i))
			id, err := tx.CreateNode(ctx, []string{"Sp"}, []paged.Property{{Key: "v", Value: v}})
			if err != nil {
				t.Fatalf("node %d: %v", i, err)
			}
			batch = append(batch, node{id, v})
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit from %d: %v", lo, err)
		}
		nodes = nodes[:len(nodes)+len(batch)]
	}
	budget := g.SharedMemoryBudget()
	pool := budget.Pool()
	if pool.Limit() <= 0 {
		t.Fatalf("the store's memory pool is unbounded (limit %d): the tune did not apply", pool.Limit())
	}
	hog, err := budget.Account("battery-index-hog")
	if err != nil {
		t.Fatal(err)
	}
	held := pool.Limit() - pool.Used() - spillChunk
	if held <= 0 {
		t.Fatalf("the pool has %d bytes free, below the %d-byte chunk", pool.Limit()-pool.Used(), spillChunk)
	}
	if err := hog.Reserve(held); err != nil {
		t.Fatalf("hog reserve %d: %v", held, err)
	}
	spec := paged.IndexSpec{Name: "sp_v", Token: "Sp", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}
	_, err = g.CreateIndex(ctx, spec)
	hog.Release(held)
	if err != nil {
		t.Fatalf("CreateIndex under a %d-byte chunk: %v", spillChunk, err)
	}
	if spills.Load() == 0 {
		t.Fatalf("CreateIndex of %d entries of %d bytes under a %d-byte chunk created no run directory: the external sort did not spill", spillNodes, spillValueBytes, spillChunk)
	}
	tok, _ := tokenID(ctx, t, g, record.TokenLabel, "Sp")
	pk, _ := tokenID(ctx, t, g, record.TokenPropKey, "v")
	rv, done := readView(t, g)
	defer done()
	snap := rv.Snapshot()
	idx, ok := g.Kernel().FindIndex(snap, index.EntityNode, tok, pk)
	if !ok {
		t.Fatal("the spilled index is not usable")
	}
	sc := g.Kernel().IndexSeekCursor()
	defer sc.Close()
	for _, n := range nodes {
		sc.SeekEqual(ctx, snap, idx, n.val)
		var got []uint64
		for sc.Next() {
			got = append(got, sc.ID())
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("seek of node %d's value: %v", n.id, err)
		}
		if len(got) != 1 || got[0] != n.id {
			t.Fatalf("seek of node %d's value returned %v", n.id, got)
		}
	}
	all := map[uint64]bool{}
	sc.SeekRange(ctx, snap, idx, &index.Bound{Value: value.StringValue("")}, nil)
	for sc.Next() {
		all[sc.ID()] = true
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("seek of every string: %v", err)
	}
	if len(all) != len(nodes) {
		t.Fatalf("a seek of every string returned %d nodes, want %d", len(all), len(nodes))
	}
	done()
	env.AddNote(fmt.Sprintf("index.spillDirs=%d", spills.Load()))
	closeStore(ctx, t, s)
}

// spillValue returns the indexed value of node i: spillValueBytes of random
// ASCII, prefixed by i so values are distinct.
func spillValue(r interface{ IntN(int) int }, i int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%06d-", i)
	for b.Len() < spillValueBytes {
		b.WriteByte(byte('a' + r.IntN(26)))
	}
	return b.String()
}

// dropNodes is the number of indexed nodes of TestDropSchemaFreesPages: about
// 300 KB of index entries, a tree of tens of pages.
const dropNodes = 6000

// treePages checks the closed store of s offline at
// storecheck level 2 (every allocated tree page reachable, no page shared,
// space maps against their pages), fails t on a finding, and returns the
// number of B+tree pages reachable.
func treePages(ctx context.Context, t testing.TB, s *storetest.Store[string, int64]) uint64 {
	t.Helper()
	in := storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: s.Dir()}
	if d := s.Disk(); d != nil {
		in.FS, in.WALFS = d.PageFS(), d.WALFS()
	}
	rep, err := storecheck.Check(ctx, in, storecheck.LevelStructure)
	if err != nil {
		t.Fatalf("storecheck: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("storecheck level 2:\n%s", rep)
	}
	return rep.Stats.TreePages
}

// TestDropSchemaFreesPages: an index over 6 000 nodes is created and then
// dropped (Tx.DropSchema); once purge has passed the drop the index is no
// longer usable nor defined, and storecheck level 2 of the closed store finds
// every allocated tree page reachable and the B+tree pages back below what
// the index added: the dropped tree's pages returned to the free set.
func TestDropSchemaFreesPages(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	for lo := 0; lo < dropNodes; lo += spillBatch {
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			for i := lo; i < min(lo+spillBatch, dropNodes); i++ {
				v := value.StringValue(fmt.Sprintf("%06d-%s", i, randgen.String(r, randgen.ASCII, 32)))
				if _, err := tx.CreateNode(ctx, []string{"D"}, []paged.Property{{Key: "p", Value: v}}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("load from %d: %v", lo, err)
		}
	}
	reopen := func() *graphT {
		t.Helper()
		if err := s.Reopen(ctx); err != nil {
			t.Fatalf("reopen: %v", err)
		}
		return s.Graph()
	}
	closeStore(ctx, t, s)
	tp0 := treePages(ctx, t, s)
	g = reopen()
	spec := paged.IndexSpec{Name: "d_p", Token: "D", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}
	id, err := g.CreateIndex(ctx, spec)
	if err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	closeStore(ctx, t, s)
	tp1 := treePages(ctx, t, s)
	built := tp1 - tp0
	if tp1 <= tp0+1 {
		t.Fatalf("the index added %d tree pages (%d → %d): too few to tell a freed tree from a kept one", built, tp0, tp1)
	}
	g = reopen()
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return tx.DropSchema(ctx, id) }); err != nil {
		t.Fatalf("DropSchema: %v", err)
	}
	awaitPurge(ctx, t, g)
	tok, _ := tokenID(ctx, t, g, record.TokenLabel, "D")
	pk, _ := tokenID(ctx, t, g, record.TokenPropKey, "p")
	rv, done := readView(t, g)
	_, usable := g.Kernel().FindIndex(rv.Snapshot(), index.EntityNode, tok, pk)
	done()
	if usable {
		t.Fatal("the dropped index is still usable")
	}
	if liveSchemaNamed(ctx, t, g, spec.Name) {
		t.Fatal("the dropped index still has a committed definition")
	}
	closeStore(ctx, t, s)
	tp2 := treePages(ctx, t, s)
	if tp2 >= tp0+built {
		t.Fatalf("%d tree pages after the drop was purged, %d before the index and %d with it: the dropped tree was not released", tp2, tp0, tp1)
	}
	env.AddNote(fmt.Sprintf("index.drop treePages before=%d with=%d after=%d", tp0, tp1, tp2))
}
