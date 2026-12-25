package paged_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// undoFullFS refuses to let undo.bin grow while full is set, as a full disk does.
type undoFullFS struct {
	*pagefile.OSFS
	full atomic.Bool
}

type undoFullFile struct {
	pagefile.File
	fs *undoFullFS
}

func (f *undoFullFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	x, err := f.OSFS.OpenFile(path, flag, mode)
	if err != nil || filepath.Base(path) != pagefile.FileKindUndo.String() {
		return x, err
	}
	return undoFullFile{x, f}, nil
}

func (f undoFullFile) Truncate(n int64) error {
	if fi, err := f.Stat(); f.fs.full.Load() && (err != nil || n > fi.Size()) {
		return &os.PathError{Op: "truncate", Path: "undo.bin", Err: syscall.ENOSPC}
	}
	return f.File.Truncate(n)
}

// counts4091 counts what the tests ask for.
type counts4091 struct{ unrecorded, undoPages atomic.Uint64 }

func (c *counts4091) IncCounter(name string, d uint64) {
	switch name {
	case "index.undone.unrecorded":
		c.unrecorded.Add(d)
	case "undo.pages.allocated":
		c.undoPages.Add(d)
	}
}
func (*counts4091) ObserveLatency(string, time.Duration) {}
func (*counts4091) SetGauge(string, float64)             {}

type (
	graph4091 = paged.Graph[string, int64]
	tx4091    = paged.Tx[string, int64]
)

// write4091 is a write that needs index entries that are there already: away takes their
// values away, back brings them back, and steps is the number of its index entries.
type write4091 struct {
	name       string
	steps      int
	away, back func(ctx context.Context, tx *tx4091, id uint64) error
	rel        bool
}

func writes4091() []write4091 {
	val := value.Int64Value
	return []write4091{
		{name: "label with two property indexes", steps: 3,
			away: func(ctx context.Context, tx *tx4091, id uint64) error {
				_, err := tx.RemoveLabel(ctx, id, "X")
				return err
			},
			back: func(ctx context.Context, tx *tx4091, id uint64) error {
				_, err := tx.AddLabel(ctx, id, "X")
				return err
			}},
		{name: "node property", steps: 1,
			away: func(ctx context.Context, tx *tx4091, id uint64) error {
				return tx.SetNodeProperty(ctx, id, "q", val(-1))
			},
			back: func(ctx context.Context, tx *tx4091, id uint64) error {
				return tx.SetNodeProperty(ctx, id, "q", val(7))
			}},
		{name: "relationship property", steps: 1, rel: true,
			away: func(ctx context.Context, tx *tx4091, id uint64) error {
				return tx.SetRelProperty(ctx, id, "q", val(-1))
			},
			back: func(ctx context.Context, tx *tx4091, id uint64) error { return tx.SetRelProperty(ctx, id, "q", val(7)) }},
	}
}

// rig4091 is a store whose undo file can be made full.
type rig4091 struct {
	t       *testing.T
	dir     string
	streams int
	fs      *undoFullFS
	n       *counts4091
	o       *store.Opened[string, int64]
	g       *graph4091
	defs    map[string]uint32 // the indexes by name
	eaters  []*tx4091
}

func newRig4091(t *testing.T, streams int) *rig4091 {
	t.Helper()
	r := &rig4091{t: t, dir: filepath.Join(t.TempDir(), "s"), streams: streams, fs: &undoFullFS{OSFS: pagefile.NewOSFS(nil)}, n: new(counts4091), defs: map[string]uint32{}}
	metrics.SetBackend(r.n)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	r.open(r.dir)
	r.indexes()
	return r
}

// indexes creates the property indexes.
func (r *rig4091) indexes() {
	r.t.Helper()
	for _, s := range []paged.IndexSpec{
		{Name: "xq", Token: "X", PropKey: "q", Entity: record.SchemaNodes, Kind: 2},
		{Name: "xr", Token: "X", PropKey: "r", Entity: record.SchemaNodes, Kind: 2},
		{Name: "tq", Token: "T", PropKey: "q", Entity: record.SchemaRelationships, Kind: 4},
	} {
		id, err := r.g.CreateIndex(r.t.Context(), s)
		r.must(err)
		r.defs[s.Name] = id
	}
}

func (r *rig4091) open(dir string) {
	r.t.Helper()
	o, err := store.OpenPagedCtx(r.t.Context(), dir, store.Options[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()},
		&paged.Options{FS: r.fs, Streams: r.streams, PageCacheBytes: 16 << 20, NoSync: true, CheckpointInterval: 1000 * time.Hour})
	if err != nil {
		r.t.Fatal(err)
	}
	r.o, r.g = o, o.Paged()
	r.t.Cleanup(func() { _ = o.Close() }) // closed already unless the test failed
}

func (r *rig4091) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

// entity creates a node, or a relationship, whose values the indexes hold.
func (r *rig4091) entity(w write4091) (id uint64) {
	r.t.Helper()
	props := []paged.Property{{Key: "q", Value: value.Int64Value(7)}, {Key: "r", Value: value.Int64Value(8)}}
	r.must(r.g.Update(r.t.Context(), func(tx *tx4091) (err error) {
		if !w.rel {
			id, err = tx.CreateNode(r.t.Context(), []string{"X"}, props)
			return err
		}
		a, err := tx.CreateNode(r.t.Context(), nil, nil)
		if err != nil {
			return err
		}
		id, err = tx.CreateRel(r.t.Context(), a, a, "T", 1, props)
		return err
	}))
	return id
}

// purged waits until purge has reached every transaction that ended.
func (r *rig4091) purged() {
	r.t.Helper()
	p := r.g.Components().Purger
	for end := time.Now().Add(time.Minute); p.PurgedThrough() < r.g.Components().Clock.ReadTS(); time.Sleep(time.Millisecond) {
		p.Notify()
		if time.Now().After(end) {
			r.t.Fatalf("purge does not end: %+v", p.Stats())
		}
	}
}

// eat writes in a transaction of its own until no writer gets a page of undo.bin. The
// transaction stays open and keeps them.
func (r *rig4091) eat() {
	r.t.Helper()
	tx, err := r.g.Begin(r.t.Context())
	r.must(err)
	r.eaters = append(r.eaters, tx)
	// An undo record holds the version before, as long as it fits a page.
	const long = 3500
	id, err := tx.CreateNode(r.t.Context(), nil, nil)
	for i := 0; err == nil; i++ {
		tx.NextStatement()
		err = tx.SetNodeProperty(r.t.Context(), id, "z", value.StringValue(string(rune('a'+i%2))+strings.Repeat("z", long)))
	}
	if !errors.Is(err, store.ErrDiskFull) {
		r.t.Fatalf("the eater ended with %v", err)
	}
}

// takeKept holds the pages of undo.bin kept for rollbacks until the function it returns is
// called.
func (r *rig4091) takeKept() (release func()) {
	r.t.Helper()
	a := r.g.Components().Allocs[pagefile.FileKindUndo]
	end, held := make(chan struct{}), make(chan bool)
	var done sync.WaitGroup
	errDrop := errors.New("not used")
	for got := true; got; got = <-held {
		done.Go(func() {
			_, err := a.Alloc(r.t.Context(), 0, func(pagefile.Allocation) error {
				held <- true
				<-end
				return errDrop
			})
			if !errors.Is(err, errDrop) {
				if !errors.Is(err, store.ErrDiskFull) {
					r.t.Error(err)
				}
				held <- false
			}
		})
	}
	return func() { close(end); done.Wait() }
}

// filler places the end of the undo of a transaction: it writes a node of its own, whose
// version, with a string of a chosen length, goes into the undo record of the next write.
type filler struct {
	r   *rig4091
	tx  *tx4091
	pad uint64
	n   int
}

// streams4091 is more than the transactions of a test. As many undo pages are kept for
// rollbacks.
const streams4091 = 128

const padSteps = 4 // strings of 0, 8, 16, 24 bytes more than the shortest: the slot holds them

func (r *rig4091) filler() *filler {
	r.t.Helper()
	tx, err := r.g.Begin(r.t.Context())
	r.must(err)
	f := &filler{r: r, tx: tx}
	f.pad, err = tx.CreateNode(r.t.Context(), nil, []paged.Property{{Key: "p", Value: value.StringValue("b")}})
	r.must(err)
	return f
}

// write writes a version with a string of n bytes more than the shortest and returns the place of its undo record.
func (f *filler) write(n int) undo.Ptr {
	f.r.t.Helper()
	f.tx.NextStatement()
	f.n++ // the same value again would write nothing
	f.r.must(f.tx.SetNodeProperty(f.r.t.Context(), f.pad, "p", value.StringValue(string(rune('a'+f.n%2))+strings.Repeat("p", n))))
	var w [record.NodeSlotWords]uint64
	s, err := f.r.g.Components().Nodes.ReadSlot(f.r.t.Context(), f.pad, &w)
	f.r.must(err)
	return s.Header.UndoPtr
}

// between returns the bytes of the undo record of a version with the shortest string, and of
// what op logs.
func (f *filler) between(op func()) int {
	f.r.t.Helper()
	for {
		f.write(0)
		a := f.write(0)
		op()
		if b := f.write(0); b.Page() == a.Page() {
			return int(b.Offset()) - int(a.Offset())
		}
	}
}

// leave fills the undo page of the transaction until left bytes are free; size is the length
// of the undo record of a version with the shortest string.
func (f *filler) leave(left, size int) {
	f.r.t.Helper()
	const most = 8 * (padSteps - 1) // of one record above size
	var at undo.Ptr
	var n, more int
	f.write(0) // the record of the version that CreateNode wrote is longer
	for {
		at = f.write(0)
		rest := pagefile.PageSize - int(at.Offset()) - size - left
		if n = rest / size; n > 1 {
			if more = rest - n*size; more <= (n-1)*most {
				break
			}
		}
		// Too little room: the next page has more.
	}
	for i := range n {
		l := 0
		if i < n-1 { // the record of the next write holds this version
			l = min(more, most)
			more -= l
		}
		p := f.write(l)
		if p.Page() != at.Page() {
			f.r.t.Fatalf("the undo went to the next page with %d bytes to fill", left)
		}
		at = p
	}
}

// measure returns the length of the undo record of a version with the shortest string, and of
// the records of each write.
func (r *rig4091) measure(writes []write4091) (size int, need []int) {
	r.t.Helper()
	ids := make([]uint64, 0, len(writes))
	for _, w := range writes {
		ids = append(ids, r.entity(w))
	}
	reader := r.g.BeginRead() // keeps the entries
	defer r.g.EndRead(reader)
	for i, w := range writes {
		r.must(r.g.Update(r.t.Context(), func(tx *tx4091) error { return w.away(r.t.Context(), tx, ids[i]) }))
	}
	f := r.filler()
	size = f.between(func() {})
	for i := range padSteps {
		f.write(8 * i)
		a := f.write(8 * i)
		if b := f.write(0); b.Page() == a.Page() && int(b.Offset())-int(a.Offset()) != size+8*i {
			r.t.Fatalf("the undo record of a version with %d bytes more has %d bytes, want %d", 8*i, b.Offset()-a.Offset(), size+8*i)
		}
	}
	for i, w := range writes {
		need = append(need, f.between(func() { r.must(w.back(r.t.Context(), f.tx, ids[i])) })-size)
	}
	r.must(f.tx.Rollback(r.t.Context()))
	return size, need
}

// failed4091 is a transaction whose write of w failed on the full disk.
type failed4091 struct {
	w  write4091
	f  *filler
	id uint64
}

// fail lets the disk refuse the undo of every write at each place where it can: the undo of
// the write is cut after every step bytes. When it returns, purge has passed the versions
// that took the values away, no page for undo is left to a writer, and the transactions are
// to be rolled back.
func (r *rig4091) fail(step int) []*failed4091 {
	r.t.Helper()
	writes := writes4091()
	size, need := r.measure(writes)
	var out []*failed4091
	var left []int
	for i, w := range writes {
		for l := need[i] - 8; l >= 0; l -= step {
			out, left = append(out, &failed4091{w: w, id: r.entity(w)}), append(left, l)
		}
	}
	if len(out)+2 > r.streams {
		r.t.Fatalf("%d transactions for %d streams", len(out), r.streams)
	}
	r.purged()
	reader := r.g.BeginRead() // keeps the entries until the writes bring the values back
	r.must(r.g.Update(r.t.Context(), func(tx *tx4091) error {
		for _, x := range out {
			if err := x.w.away(r.t.Context(), tx, x.id); err != nil {
				return err
			}
		}
		return nil
	}))
	gone := r.g.Components().Clock.ReadTS()
	for i, x := range out {
		x.f = r.filler()
		x.f.leave(left[i], size)
	}
	r.fs.full.Store(true)
	r.eat()
	for i, x := range out {
		if err := x.w.back(r.t.Context(), x.f.tx, x.id); !errors.Is(err, store.ErrDiskFull) {
			r.t.Fatalf("%s with %d of %d bytes of undo = %v, want a full disk", x.w.name, left[i], need, err)
		}
	}
	r.g.EndRead(reader)
	p := r.g.Components().Purger
	for end := time.Now().Add(time.Minute); p.PurgedThrough() < gone; time.Sleep(time.Millisecond) {
		p.Notify()
		if time.Now().After(end) {
			r.t.Fatalf("purge does not reach the versions: %+v", p.Stats())
		}
	}
	r.eat() // the pages that purge gave back
	// Only the rollbacks are left to replay after a kill.
	r.must(r.g.Components().Checkpoint.TriggerCtx(r.t.Context()))
	return out
}

func (r *rig4091) endEaters() {
	r.t.Helper()
	for _, tx := range r.eaters {
		r.must(tx.Rollback(r.t.Context()))
	}
	r.eaters = nil
}

// verify closes the store and checks it.
func (r *rig4091) verify() *check.VerifyReport {
	r.t.Helper()
	r.must(r.o.CloseCtx(r.t.Context()))
	return r.verifyDir(r.dir)
}

func (r *rig4091) verifyDir(dir string) *check.VerifyReport {
	r.t.Helper()
	rep, err := check.Verify(r.t.Context(), dir, check.VerifyOptions{CrossReferences: true})
	r.must(err)
	return rep
}

// TestRollbackKeepsUndoPages_4091: the disk is full at every index step of a write. Its
// rollback still finds undo space for the records that tell purge of the index entries, so
// none stays, neither once there is space again nor after a kill. Without the pages kept for
// rollbacks the entries stayed for good, and the check called the store damaged.
func TestRollbackKeepsUndoPages_4091(t *testing.T) {
	testfw.Begin(t)
	r := newRig4091(t, streams4091)
	txs := r.fail(16)
	before := r.n.undoPages.Load()
	for _, x := range txs {
		r.must(x.f.tx.Rollback(r.t.Context()))
	}
	if n := r.n.undoPages.Load() - before; n < uint64(len(writes4091())) {
		t.Errorf("the rollbacks took %d undo pages: the test proves nothing", n)
	}
	if n := r.n.unrecorded.Load(); n != 0 {
		t.Errorf("%d index entries without a record for purge", n)
	}
	killed := filepath.Join(t.TempDir(), "killed")
	copyStoreDir(t, r.dir, killed)

	r.fs.full.Store(false)
	r.endEaters()
	r.purged()
	if rep := r.verify(); !rep.OK() || len(rep.Findings) != 0 {
		t.Errorf("with space again: %+v", rep)
	}

	r.dir = killed
	r.open(killed)
	r.purged()
	if rep := r.verify(); !rep.OK() || len(rep.Findings) != 0 {
		t.Errorf("after a kill: %+v", rep)
	}
}

// TestStaleEntryIsHarmless_4091: once the pages kept for rollbacks are used up too, entries
// stay in the indexes. The check names and counts them and calls the store sound. Queries do
// not see them, and what docs/persistence.md says removes them.
func TestStaleEntryIsHarmless_4091(t *testing.T) {
	testfw.Begin(t)
	r := newRig4091(t, streams4091)
	txs := r.fail(16)
	release := r.takeKept()
	for _, x := range txs {
		r.must(x.f.tx.Rollback(r.t.Context()))
	}
	release()
	r.endEaters()
	most := r.n.unrecorded.Load() // the write may have logged some of these itself
	r.fs.full.Store(false)
	r.purged()
	rep := r.verify()
	if !rep.OK() || rep.StaleIndexEntries == 0 || rep.StaleIndexEntries > most || uint64(len(rep.Findings)) != min(rep.StaleIndexEntries, 100) {
		t.Fatalf("verify: OK %t, %d stale entries and %d findings for %d entries without a record", rep.OK(), rep.StaleIndexEntries, len(rep.Findings), most)
	}
	rules := map[string]int{}
	for _, f := range rep.Findings {
		if !f.Harmless || f.Rule != "stale-index-entry" {
			t.Errorf("finding %v, harmless %t", f, f.Harmless)
		}
		rules[strings.Join(strings.Fields(f.Text)[:2], " ")]++
	}
	if len(rules) != 4 { // the labels, and three property indexes
		t.Errorf("stale entries in %v, want four indexes", rules)
	}

	r.open(r.dir)
	for _, x := range txs {
		if x.w.rel || x.w.steps == 1 {
			continue
		}
		// Two transactions, as the document says.
		r.must(r.g.Update(r.t.Context(), func(tx *tx4091) error { return x.w.back(r.t.Context(), tx, x.id) }))
		r.must(r.g.Update(r.t.Context(), func(tx *tx4091) error { return x.w.away(r.t.Context(), tx, x.id) }))
	}
	for _, id := range r.defs {
		r.must(r.g.Update(r.t.Context(), func(tx *tx4091) error { return tx.DropSchema(r.t.Context(), id) }))
	}
	r.indexes()
	r.purged()
	if rep := r.verify(); !rep.OK() || rep.StaleIndexEntries != 0 {
		t.Errorf("after the entries were to be removed: %+v", rep)
	}
}
