package btree

// edit_4224_test.go — [Tree.Edit] reads and changes one entry in one descent (rmp #4224). Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// editor4224 is an [EntryEditor] made of a function. It counts the calls of the hooks of a [ValueFiller].
type editor4224 struct {
	*RecordLogger
	edit              func(value []byte, found bool) (next []byte, change bool, err error)
	edits, fills      int
	filled, abandoned int
	fill              func(value []byte) error
}

func (e *editor4224) EditEntry(_ context.Context, value []byte, _ EntryFlags, found bool) ([]byte, EntryFlags, bool, error) {
	e.edits++
	next, change, err := e.edit(value, found)
	return next, 0, change, err
}

func (e *editor4224) FillValue(_ context.Context, value []byte) error {
	e.fills++
	if e.fill != nil {
		return e.fill(value)
	}
	return nil
}

func (e *editor4224) AbandonFill() { e.abandoned++ }

func (e *editor4224) LogLeaf(c pagecache.PageChange) error {
	e.filled++
	return e.RecordLogger.LogLeaf(c)
}

func newEditor4224(h *harness, edit func(value []byte, found bool) ([]byte, bool, error)) *editor4224 {
	return &editor4224{RecordLogger: h.leafLogger(), edit: edit}
}

// lookups4224 returns the number of page lookups that fn makes.
func lookups4224(h *harness, fn func()) uint64 {
	n := func() uint64 { s := h.pager.Stats(); return s.Hits + s.Faults }
	before := n()
	fn()
	return n() - before
}

// TestEditIsOneDescent_4224: an edit that inserts, one that replaces and one that leaves the entry look up the pages that
// one Get of the key looks up, and no more, in a tree of several levels.
func TestEditIsOneDescent_4224(t *testing.T) {
	testfw.Begin(t)
	for _, layout := range []Layout{LayoutSlotted, LayoutFixed} {
		t.Run(fmt.Sprint(layout), func(t *testing.T) {
			h := newHarness(t, harnessOpts{})
			ctx := testCtx(t, time.Minute)
			tr, k, val := partsTree(t, h, layout, 1500)
			for i, what := range []string{"insert", "replace", "leave"} {
				key := k(2 * 700)
				if what == "insert" {
					key = k(2*700 + 1)
				}
				get := lookups4224(h, func() {
					if _, _, found, err := tr.Get(ctx, key, nil); err != nil || found != (i > 0) {
						t.Fatalf("%s: found %v, %v", what, found, err)
					}
				})
				if get < 3 {
					t.Fatalf("a descent looks up %d pages: the tree is too low for the test", get)
				}
				ed := newEditor4224(h, func(_ []byte, found bool) ([]byte, bool, error) {
					if found != (i > 0) {
						t.Errorf("%s: found %v", what, found)
					}
					return val(0x77, 24), what != "leave", nil
				})
				if what == "leave" {
					ed.fill = func([]byte) error { t.Error("a value was filled for no change"); return nil }
				}
				var changed bool
				edit := lookups4224(h, func() {
					var err error
					if changed, err = tr.Edit(ctx, key, nil, ed); err != nil {
						t.Fatal(err)
					}
				})
				if edit != get || ed.edits != 1 || changed != (what != "leave") {
					t.Errorf("%s: %d lookups in %d runs, changed %v; a Get makes %d", what, edit, ed.edits, changed, get)
				}
				if got, _, found, err := tr.Get(ctx, key, nil); err != nil || !found || !bytes.Equal(got, val(0x77, 24)) {
					t.Errorf("%s: then %x, %v, %v", what, got, found, err)
				}
			}
		})
	}
}

// TestEditAgainstModel_4224: random edits of random keys, values of all lengths, in both layouts, from the empty tree
// over many splits: the editor always sees the entry of the model, and the tree ends as the model.
func TestEditAgainstModel_4224(t *testing.T) {
	env := testfw.Begin(t)
	for _, layout := range []Layout{LayoutSlotted, LayoutFixed} {
		t.Run(fmt.Sprint(layout), func(t *testing.T) {
			r := env.Fork()
			h := newHarness(t, harnessOpts{})
			ctx := testCtx(t, 2*time.Minute)
			tr, k, val := partsTree(t, h, layout, 0)
			model := map[int][]byte{}
			refused := errors.New("refused")
			var buf []byte
			for range testfw.AtLeast(r, 2500) {
				i := r.IntN(1200)
				old, there := model[i]
				next, how := val(byte(r.Uint32()), 1+r.IntN(300)), r.IntN(12)
				ed := newEditor4224(h, func(value []byte, found bool) ([]byte, bool, error) {
					if found != there || !bytes.Equal(value, old) {
						t.Fatalf("key %d: the editor gets %x, %v, want %x, %v", i, value, found, old, there)
					}
					if how == 0 {
						return nil, false, refused
					}
					return next, how != 1, nil
				})
				if how == 2 {
					ed.fill = func([]byte) error { return refused }
				}
				changed, err := tr.Edit(ctx, k(i), buf[:0], ed)
				if want := how == 0 || how == 2; errors.Is(err, refused) != want || err != nil && !want {
					t.Fatalf("key %d: %v", i, err)
				}
				if changed != (how > 2) || (ed.filled == 1) != changed {
					t.Fatalf("key %d: changed %v, %d records, for case %d", i, changed, ed.filled, how)
				}
				if changed {
					model[i] = next
				}
			}
			c := tr.Seek(ctx, nil, nil)
			defer c.Close()
			n := 0
			for i, v := range sorted4224(model) {
				if !c.Next() || !bytes.Equal(c.Key(), k(i)) || !bytes.Equal(c.Value(), v) {
					t.Fatalf("entry %d of the tree is not key %d (%v)", n, i, c.Err())
				}
				n++
			}
			if c.Next() || c.Err() != nil {
				t.Fatalf("the tree has more than %d entries, or %v", n, c.Err())
			}
		})
	}
}

// sorted4224 iterates over m by ascending key.
func sorted4224(m map[int][]byte) func(yield func(int, []byte) bool) {
	keys := make([]int, 0, len(m))
	for i := range m {
		keys = append(keys, i)
	}
	slices.Sort(keys)
	return func(yield func(int, []byte) bool) {
		for _, i := range keys {
			if !yield(i, m[i]) {
				return
			}
		}
	}
}

// TestEditSeesAChangeBeforeItsLatch_4224: the entry, or another one of its leaf, changes after the editor has read it
// and before the leaf is latched. The editor runs again, with the new value, and nothing is lost. A split of
// the leaf at that moment is the same.
func TestEditSeesAChangeBeforeItsLatch_4224(t *testing.T) {
	testfw.Begin(t)
	for _, layout := range []Layout{LayoutSlotted, LayoutFixed} {
		for _, what := range []string{"same entry", "entry gone", "other entry", "split"} {
			t.Run(fmt.Sprint(layout, " ", what), func(t *testing.T) {
				h := newHarness(t, harnessOpts{})
				ctx := testCtx(t, time.Minute)
				tr, k, val := partsTree(t, h, layout, 20)
				key := k(20)
				var ed *editor4224
				ed = newEditor4224(h, func(value []byte, found bool) ([]byte, bool, error) {
					if ed.edits == 1 { // no latch is held here
						var err error
						switch what {
						case "same entry":
							err = tr.Update(ctx, Entry{Key: key, Value: val(0x51, 24)}, h.leafLogger())
						case "entry gone":
							_, err = tr.Delete(ctx, key, h.leafLogger())
						case "other entry":
							err = tr.Update(ctx, Entry{Key: k(22), Value: val(0x52, 24)}, h.leafLogger())
						case "split":
							for i := 0; i < 1000 && err == nil; i++ {
								err = tr.Insert(ctx, Entry{Key: k(1000 + i), Value: val(1, 24)}, h.leafLogger())
							}
						}
						if err != nil {
							t.Fatal(err)
						}
						return val(0xEE, 24), true, nil // must never reach the tree
					}
					want := val(10, 24)
					if what == "same entry" {
						want = val(0x51, 24)
					}
					if found != (what != "entry gone") || found && !bytes.Equal(value, want) {
						t.Errorf("the second run gets %x, %v", value, found)
					}
					return val(0x53, 24), true, nil
				})
				changed, err := tr.Edit(ctx, key, nil, ed)
				if err != nil || !changed || ed.edits != 2 || ed.filled != 1 {
					t.Fatalf("changed %v, %v, in %d runs with %d records", changed, err, ed.edits, ed.filled)
				}
				if got, _, _, err := tr.Get(ctx, key, nil); err != nil || !bytes.Equal(got, val(0x53, 24)) {
					t.Errorf("the entry is %x, %v", got, err)
				}
				if got, _, _, err := tr.Get(ctx, k(22), nil); what == "other entry" && (err != nil || !bytes.Equal(got, val(0x52, 24))) {
					t.Errorf("the other entry is %x, %v", got, err)
				}
			})
		}
	}
}

// TestEditCounts_4224: goroutines add to shared counters, each an entry of the same leaf. No addition is lost,
// although nothing but the tree orders them.
func TestEditCounts_4224(t *testing.T) {
	env := testfw.Begin(t)
	h := newHarness(t, harnessOpts{})
	ctx := testCtx(t, 2*time.Minute)
	tr := h.userTree(ctx, FirstUserTree)
	const writers, keys = 8, 6
	each := testfw.AtLeast(env.Rand(), 300)
	key := func(i int) []byte { return bytes.Repeat([]byte{byte('a' + i)}, 900) }
	var wg sync.WaitGroup
	var mu sync.Mutex
	want := make([]uint64, keys)
	for range writers {
		r := env.Fork()
		wg.Go(func() {
			for range each {
				i, by := r.IntN(keys), 1+r.Uint64N(5)
				ed := newEditor4224(h, func(value []byte, found bool) ([]byte, bool, error) {
					var n uint64
					if found {
						n = le.Uint64(value)
					}
					return le.AppendUint64(nil, n+by), true, nil
				})
				if _, err := tr.Edit(ctx, key(i), nil, ed); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				want[i] += by
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	for i, n := range want {
		v, _, found, err := tr.Get(ctx, key(i), nil)
		if err != nil || found != (n > 0) || found && le.Uint64(v) != n {
			t.Errorf("counter %d is %x, %v, %v, want %d", i, v, found, err, n)
		}
	}
}

// TestEditRefusals_4224: what Get and Insert refuse is refused, and the credits of the caller stay his.
func TestEditRefusals_4224(t *testing.T) {
	testfw.Begin(t)
	h := newHarness(t, harnessOpts{})
	ctx := testCtx(t, time.Minute)
	tr := h.userTree(ctx, FirstUserTree)
	never := newEditor4224(h, func([]byte, bool) ([]byte, bool, error) {
		t.Error("the editor ran")
		return nil, false, nil
	})
	if _, err := tr.Edit(ctx, make([]byte, MaxKeyBytes+1), nil, never); !errors.Is(err, ErrEntryTooLarge) {
		t.Errorf("a key that is too long: %v", err)
	}
	long := newEditor4224(h, func([]byte, bool) ([]byte, bool, error) { return make([]byte, MaxEntryBytes), true, nil })
	if _, err := tr.Edit(ctx, []byte("k"), nil, long); !errors.Is(err, ErrEntryTooLarge) {
		t.Errorf("a value that is too long: %v", err)
	}
	if _, _, found, err := tr.Get(ctx, []byte("k"), nil); err != nil || found {
		t.Errorf("the refused entry: %v, %v", found, err)
	}
	// Edits that split leaves, with credits that the caller took before.
	var cr wal.Credits
	defer h.wal.ReleaseCredits(&cr)
	for i := range 200 {
		const need = wal.MaxWriteRecordBytes + wal.PagedHeaderSize
		if n := need - cr.Bytes(); n > 0 {
			if err := h.wal.AcquireCredits(ctx, &cr, n); err != nil {
				t.Fatal(err)
			}
		}
		ed := newEditor4224(h, func([]byte, bool) ([]byte, bool, error) { return bytes.Repeat([]byte{1}, 700), true, nil })
		ed.Credits = &cr
		if changed, err := tr.Edit(ctx, fmt.Appendf(nil, "key %04d", i*7919%200), nil, ed); err != nil || !changed {
			t.Fatalf("edit %d: %v, %v", i, changed, err)
		}
	}
}
