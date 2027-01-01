package btree

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// entriesOf yields es as a bulk-load source; when failAt >= 0 it yields
// errSrc at that position.
func entriesOf(es []kv, failAt int, errSrc error) iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		for i, e := range es {
			if i == failAt {
				yield(Entry{}, errSrc)
				return
			}
			if !yield(Entry{Key: e.k, Value: e.v, Flags: e.f}, nil) {
				return
			}
		}
	}
}

// drawSorted draws up to n distinct valid entries of g in t's key order.
func drawSorted(rt *rapid.T, t *Tree, g keyGen, n int) []kv {
	m := newModel(t)
	for range rapid.IntRange(0, n).Draw(rt, "n") {
		e := Entry{Key: g.key(rt), Flags: g.flags(rt)}
		e.Value = g.value(rt, e.Key)
		if tooLarge(t, e) {
			continue
		}
		m.m[string(e.Key)] = kv{k: e.Key, v: e.Value, f: e.Flags}
	}
	return m.sorted()
}

// checkFill verifies the bulk-load fill factors of every page of a tree
// that was just bulk loaded: no page above 90 % (leaves) or 70 % (internal
// pages) of its body unless it holds a single entry.
func checkFill(src pageSource, k pagefile.FileKind, pages []uint64) error {
	for _, p := range pages {
		img, err := src(k, p)
		if err != nil {
			return err
		}
		n := imgNode(img)
		fill := bulkInnerFill
		if n.isLeaf() {
			fill = bulkLeafFill
		}
		u := int(n.count) * int(n.entryWidth)
		if n.layout == LayoutSlotted {
			u = (PageSize - int(n.upper)) + 2*int(n.count)
		}
		if u > fill && n.count > 1 {
			return errors.New("bulk-loaded page above its fill factor")
		}
	}
	return nil
}

// TestBulkLoadModel bulk loads random sorted entries into empty SLOTTED and
// FIXED trees, verifies structure, content and fill factors, then keeps
// mutating the tree under the model.
func TestBulkLoadModel(t *testing.T) {
	for _, tc := range []struct {
		name string
		sub  Descriptor
		n    int
	}{
		{"slotted", Descriptor{}, 600},
		{"fixed-deep", deepFixed, 30}, // 3 per leaf, 2 per internal page: several levels
		{"dense", DenseDescriptor(true), 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t, 5*time.Minute)
			h := newHarness(t, harnessOpts{frames: 512, sub: tc.sub})
			var st modelStats
			node := uint64(1)
			rapid.Check(t, func(rt *rapid.T) {
				var tr *Tree
				var g keyGen
				k := pagefile.FileKindDense
				if tc.sub == (Descriptor{}) {
					k = pagefile.FileKindIndex
					tr, g = h.userTree(ctx, FirstUserTree), slottedGen()
					defer func() {
						if err := h.dirs.Drop(ctx, tr.id); err != nil {
							rt.Errorf("drop: %v", err)
						}
						if err := h.dirs.Release(ctx, tr.id); err != nil {
							rt.Errorf("release: %v", err)
						}
					}()
				} else {
					tr, g = h.subtree(ctx, node), fixedGenN(tc.sub, uint64(tc.n))
					node++
					defer func() {
						if err := h.dropSubtree(ctx, tr); err != nil {
							rt.Errorf("drop: %v", err)
						}
					}()
				}
				es := drawSorted(rt, tr, g, tc.n)
				if err := tr.BulkLoad(ctx, entriesOf(es, -1, nil)); err != nil {
					rt.Fatalf("bulk load of %d entries: %v", len(es), err)
				}
				check := func() ([]kv, int, error) {
					if k == pagefile.FileKindDense {
						return h.checkSubtree(ctx, tr.node)
					}
					return checkDirTreeShape(h.liveSource(ctx), tr, h.allocs[k].Extent())
				}
				got, height, err := check()
				if err != nil {
					rt.Fatalf("after bulk load: %v", err)
				}
				st.maxHeight = max(st.maxHeight, height)
				if err := sameEntries(got, es); err != nil {
					rt.Fatalf("after bulk load: %v", err)
				}
				var root uint64
				if k == pagefile.FileKindDense {
					var vb [8]byte
					key := nodeKey(tr.node)
					v, _, _, err := h.forest.layer.Get(ctx, key[:], vb[:0])
					if err != nil {
						rt.Fatal(err)
					}
					root = le.Uint64(v)
				} else if root, _, err = dirEntry(h.liveSource(ctx), tr.id); err != nil {
					rt.Fatal(err)
				}
				_, pages, err := checkTreeAt(h.liveSource(ctx), k, tr, root, h.allocs[k].Extent())
				if err != nil {
					rt.Fatal(err)
				}
				if err := checkFill(h.liveSource(ctx), k, pages); err != nil {
					rt.Fatal(err)
				}
				runModelFrom(ctx, rt, h, tr, g, es, &st, check)
			})
			if st.maxHeight < 2 {
				t.Fatalf("bulk loads reached height %d, want >= 2", st.maxHeight)
			}
			if d := h.reclaim.duplicates(); len(d) > 0 {
				t.Fatalf("pages retired twice: %v", d)
			}
		})
	}
}

// TestBulkLoadFailures verifies that every failed bulk load leaves the tree
// unchanged and hands every page it built to the Reclaimer, RETIRED in the
// space map; and that an empty root leaf is replaced and retired.
func TestBulkLoadFailures(t *testing.T) {
	big := func(i int) kv {
		k := append([]byte{byte(i >> 8), byte(i)}, bytes.Repeat([]byte{'k'}, 1000)...)
		return kv{k: k, v: bytes.Repeat([]byte{'v'}, 1000)}
	}
	many := make([]kv, 400) // several leaves and two internal levels
	for i := range many {
		many[i] = big(i)
	}
	errSrc := errors.New("source failed")
	tooBig := slices.Clone(many[:50])
	tooBig = append(tooBig, kv{k: []byte{0xff}, v: make([]byte, MaxEntryBytes)})
	for _, tc := range []struct {
		name    string
		es      []kv
		failAt  int
		cancel  int // cancel the context after this many entries (0: never)
		want    error
		prefill bool
	}{
		{"unsorted", []kv{many[1], many[0]}, -1, 0, ErrUnsorted, false},
		{"unsorted-late", append(slices.Clone(many), many[3]), -1, 0, ErrUnsorted, false},
		{"duplicate", []kv{many[0], many[0]}, -1, 0, ErrUnsorted, false},
		{"source-error", many, 300, 0, errSrc, false},
		{"too-large", tooBig, -1, 0, ErrEntryTooLarge, false},
		{"cancelled", many, -1, 250, context.Canceled, false},
		{"not-empty", many[:3], -1, 0, ErrNotEmpty, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t, time.Minute)
			h := newHarness(t, harnessOpts{})
			tr := h.userTree(ctx, FirstUserTree)
			lg := h.leafLogger()
			if tc.prefill {
				if err := tr.Insert(ctx, Entry{Key: []byte("present"), Value: []byte("v")}, lg); err != nil {
					t.Fatal(err)
				}
			}
			before, err := scanAll(ctx, tr, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			rootBefore, _, err := dirEntry(h.liveSource(ctx), tr.id)
			if err != nil {
				t.Fatal(err)
			}
			src := entriesOf(tc.es, tc.failAt, errSrc)
			if tc.cancel > 0 {
				bctx, cancel := context.WithCancel(ctx)
				defer cancel()
				n := 0
				inner := src
				src = func(yield func(Entry, error) bool) {
					for e, err := range inner {
						n++
						if n == tc.cancel {
							cancel()
						}
						if !yield(e, err) {
							return
						}
					}
				}
				err = tr.BulkLoad(bctx, src)
			} else {
				err = tr.BulkLoad(ctx, src)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("BulkLoad: %v, want %v", err, tc.want)
			}
			after, err := scanAll(ctx, tr, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := sameEntries(after, before); err != nil {
				t.Fatalf("tree changed by a failed bulk load: %v", err)
			}
			rootAfter, _, err := dirEntry(h.liveSource(ctx), tr.id)
			if err != nil {
				t.Fatal(err)
			}
			if rootAfter != rootBefore {
				t.Fatalf("root changed from %d to %d", rootBefore, rootAfter)
			}
			if _, _, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent()); err != nil {
				t.Fatal(err)
			}
			retired := h.reclaim.list(pagefile.FileKindIndex)
			if errors.Is(tc.want, ErrNotEmpty) {
				if len(retired) != 0 {
					t.Fatalf("ErrNotEmpty retired pages %v", retired)
				}
				return
			}
			if len(retired) == 0 {
				t.Fatal("the pages of the failed bulk load were not retired")
			}
			if err := checkAllocated(h.liveSource(ctx), pagefile.FileKindIndex, retired, pagefile.SpaceRetired); err != nil {
				t.Fatal(err)
			}
			if d := h.reclaim.duplicates(); len(d) > 0 {
				t.Fatalf("pages retired twice: %v", d)
			}
		})
	}

	t.Run("empty-root-replaced", func(t *testing.T) {
		ctx := testCtx(t, time.Minute)
		h := newHarness(t, harnessOpts{})
		tr := h.userTree(ctx, FirstUserTree)
		lg := h.leafLogger()
		if err := tr.Insert(ctx, Entry{Key: []byte("a"), Value: []byte("v")}, lg); err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Delete(ctx, []byte("a"), lg); err != nil {
			t.Fatal(err)
		}
		old, _, err := dirEntry(h.liveSource(ctx), tr.id)
		if err != nil || old == 0 {
			t.Fatalf("empty root leaf: %d, %v", old, err)
		}
		if err := tr.BulkLoad(ctx, entriesOf(many, -1, nil)); err != nil {
			t.Fatal(err)
		}
		got, _, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
		if err != nil {
			t.Fatal(err)
		}
		if err := sameEntries(got, many); err != nil {
			t.Fatal(err)
		}
		if r := h.reclaim.list(pagefile.FileKindIndex); !slices.Equal(r, []uint64{old}) {
			t.Fatalf("retired %v, want the old root [%d]", r, old)
		}
		if err := checkAllocated(h.liveSource(ctx), pagefile.FileKindIndex, []uint64{old}, pagefile.SpaceRetired); err != nil {
			t.Fatal(err)
		}
		if err := tr.BulkLoad(ctx, entriesOf(many[:1], -1, nil)); !errors.Is(err, ErrNotEmpty) {
			t.Fatalf("second bulk load: %v, want ErrNotEmpty", err)
		}
	})

	t.Run("empty-source", func(t *testing.T) {
		ctx := testCtx(t, time.Minute)
		h := newHarness(t, harnessOpts{})
		tr := h.userTree(ctx, FirstUserTree)
		if err := tr.BulkLoad(ctx, entriesOf(nil, -1, nil)); err != nil {
			t.Fatal(err)
		}
		if root, _, _ := dirEntry(h.liveSource(ctx), tr.id); root != 0 {
			t.Fatalf("an empty bulk load created root %d", root)
		}
	})
}
