package index_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Regression tests of rmp #3962: transactions that run while the commit of a
// DROP is held right after its publication. A transaction that starts there
// does not hold purge back from releasing the tree of the dropped index, so it
// must not find the index. It did, because the index left the registry only
// after the publication, and it failed once the tree was gone.

// dropCases are the two definitions with a property-index tree.
var dropCases = []struct {
	name   string
	unique bool
}{{"index", false}, {"unique constraint", true}}

// dropped3962 is a store with an index on (L, a) and the definition on (L, b)
// that the test drops.
type dropped3962 struct {
	g        *graphT
	kept     *index.PropIndex
	dropped  *index.PropIndex
	schemaID uint32
	held     atomic.Pointer[heldDrop]
}

// heldDrop is the DROP whose commit is held: the hook runs for every commit of
// the store and must act on this one only.
type heldDrop struct {
	txid uint64
	run  func()
	ran  bool // written by the committing goroutine, read after its commit
}

func openDrop3962(ctx context.Context, t *testing.T, unique bool) *dropped3962 {
	t.Helper()
	d := new(dropped3962)
	d.g = openGraphOpts(t, &paged.Options{CommitHooks: &commithold.Hooks{AfterPublish: func(txid, _ uint64) {
		if h := d.held.Load(); h != nil && h.txid == txid {
			h.ran = true
			h.run()
		}
	}}})
	_, d.kept = createIndex(ctx, t, d.g, "kept", "L", "a", record.SchemaNodes, kindBTree)
	if unique {
		d.schemaID = createConstraint(ctx, t, d.g, "gone", "L", "b", index.ConstraintUnique, "")
		p, ok := d.g.Components().Indexes.Property(schemaTree(ctx, t, d.g, d.schemaID))
		if !ok {
			t.Fatal("UNIQUE backing index not registered")
		}
		d.dropped = p
	} else {
		d.schemaID, d.dropped = createIndex(ctx, t, d.g, "gone", "L", "b", record.SchemaNodes, kindBTree)
	}
	must3962(t, d.create(ctx, 1))
	return d
}

// create creates a node that both indexes cover.
func (d *dropped3962) create(ctx context.Context, v int64) error {
	return d.g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "a", Value: iv(v)}, {Key: "b", Value: iv(v)}})
		return err
	})
}

// drop commits the DROP and runs held after its publication.
func (d *dropped3962) drop(ctx context.Context, t *testing.T, held func()) {
	t.Helper()
	tx, err := d.g.Begin(ctx)
	must3962(t, err)
	must3962(t, tx.DropSchema(ctx, d.schemaID))
	h := &heldDrop{txid: tx.TxID(), run: held}
	d.held.Store(h)
	must3962(t, tx.Commit(ctx))
	if !h.ran {
		t.Fatal("the commit was not held")
	}
}

// awaitReleased waits until purge has released the dropped tree.
func (d *dropped3962) awaitReleased(ctx context.Context, t *testing.T) {
	t.Helper()
	d.await(t, "purge to release the dropped tree", func() bool {
		_, err := d.g.Components().Directory.Open(ctx, d.dropped.Def().TreeID)
		return errors.Is(err, btree.ErrTreeNotFound)
	})
}

func (d *dropped3962) await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	p := d.g.Components().Purger
	for end := time.Now().Add(20 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if err := p.Err(); err != nil || time.Now().After(end) {
			t.Fatalf("waiting for %s: purge error %v", what, err)
		}
		p.Notify()
	}
}

func must3962(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// leafOf returns the frame of the only leaf of p's tree, exclusively latched.
func (d *dropped3962) leafOf(ctx context.Context, t *testing.T, p *index.PropIndex) uint32 {
	t.Helper()
	c := d.g.Components()
	var img [pagefile.PageSize / 8]uint64
	for no := range c.Allocs[pagefile.FileKindIndex].Extent() {
		if _, resident := c.Pages.Lookup(uint8(pagefile.FileKindIndex), no); !resident {
			continue // the cache is large enough that no index page was evicted
		}
		must3962(t, c.Pager.ReadPage(ctx, pagefile.FileKindIndex, no, &img))
		h := pagefile.HeaderFromWords([4]uint64(img[:4]))
		if h.Type == pagefile.PageTypeBTreeLeaf && h.Owner == uint64(p.Def().TreeID) {
			f, err := c.Pager.LatchExclusive(ctx, pagefile.FileKindIndex, no)
			must3962(t, err)
			return f
		}
	}
	t.Fatal("the index has no leaf")
	return 0
}

// TestWriteDuringDrop starts a write while the DROP is held. The write stops at
// the first of the two indexes, after it has read which indexes cover the
// node, and goes on when purge has released the tree of the second.
func TestWriteDuringDrop(t *testing.T) {
	for _, tc := range dropCases {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			d := openDrop3962(ctx, t, tc.unique)
			frames := d.g.Components().Frames
			f := d.leafOf(ctx, t, d.kept)
			written := make(chan error, 1)
			d.drop(ctx, t, func() {
				go func() { written <- d.create(ctx, 2) }()
				d.await(t, "the write to reach the first index", func() bool { return frames.State(f).Waiters() })
			})
			d.awaitReleased(ctx, t)
			frames.ExclusiveRelease(f)
			if err := <-written; err != nil {
				t.Errorf("a write during the DROP: %v", err)
			}
			s, done := newestSnapshot(ctx, t, d.g)
			defer done()
			if got := mustSeek(ctx, t, d.kept, iv(2), s); len(got) != 1 {
				t.Errorf("the kept index finds %v for the written value, want one node", got)
			}
		})
	}
}

// TestLookupDuringDrop looks the index up while the DROP is held and seeks it
// when purge has released the tree. A reader that finds no index scans.
func TestLookupDuringDrop(t *testing.T) {
	for _, tc := range dropCases {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			d := openDrop3962(ctx, t, tc.unique)
			var v *paged.ReadView[int, float64]
			var p *index.PropIndex
			var found bool
			d.drop(ctx, t, func() {
				v = view(ctx, t, d.g)
				def := d.dropped.Def()
				p, found = d.g.Kernel().FindIndex(v.PagedSnapshot(), index.EntityNode, def.Token, def.PropKey)
			})
			defer v.Close()
			d.awaitReleased(ctx, t)
			if !found {
				return
			}
			if _, err := seekEq(ctx, p, iv(1), v.PagedSnapshot()); err != nil {
				t.Errorf("seek of an index found during the DROP: %v", err)
			}
		})
	}
}

// TestDropHoldsPurge checks what keeps the tree while the dropping transaction
// is still inside its commit: its own horizon slot.
func TestDropHoldsPurge(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	d := openDrop3962(ctx, t, false)
	d.drop(ctx, t, func() {
		p := d.g.Components().Purger
		passes := p.Stats().Passes
		d.await(t, "purge to run", func() bool { return p.Stats().Passes >= passes+3 })
		if _, err := d.g.Components().Directory.Open(ctx, d.dropped.Def().TreeID); err != nil {
			t.Errorf("the tree of the dropped index during its commit: %v", err)
		}
	})
	d.awaitReleased(ctx, t)
}
