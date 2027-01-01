package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// model is the reference ordered map a tree is compared with.
type model struct {
	t *Tree
	m map[string]kv
}

func newModel(t *Tree) *model { return &model{t: t, m: map[string]kv{}} }

// sorted returns the model's entries in the tree's key order.
func (m *model) sorted() []kv {
	out := make([]kv, 0, len(m.m))
	for _, e := range m.m {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b kv) int { return m.t.cmpKeys(a.k, b.k) })
	return out
}

// rangeOf returns the model entries with lo <= key < hi (nil: open).
func (m *model) rangeOf(lo, hi []byte) []kv {
	var out []kv
	for _, e := range m.sorted() {
		if (lo == nil || m.t.cmpKeys(e.k, lo) >= 0) && (hi == nil || m.t.cmpKeys(e.k, hi) < 0) {
			out = append(out, e)
		}
	}
	return out
}

// scanAll returns every entry of t through a cursor over [lo, hi).
func scanAll(ctx context.Context, t *Tree, lo, hi []byte) ([]kv, error) {
	c := t.Seek(ctx, lo, hi)
	defer c.Close()
	var out []kv
	for c.Next() {
		out = append(out, kv{k: bytes.Clone(c.Key()), v: bytes.Clone(c.Value()), f: c.Flags()})
	}
	return out, c.Err()
}

// verdictOf is the UniqueCheck of the model tests: an existing value that
// starts with 'C' conflicts, with 'W' asks to wait.
func verdictOf(v []byte) UniqueVerdict {
	switch {
	case len(v) > 0 && v[0] == 'C':
		return UniqueConflict
	case len(v) > 0 && v[0] == 'W':
		return UniqueWait
	}
	return UniqueOK
}

// keyGen draws keys and values for one tree shape.
type keyGen struct {
	key   func(rt *rapid.T) []byte
	value func(rt *rapid.T, key []byte) []byte
	flags func(rt *rapid.T) EntryFlags
	// prefix returns a unique-prefix length for key.
	prefix func(rt *rapid.T, key []byte) int
}

// slottedGen draws SLOTTED BYTES keys from a small alphabet with lengths up
// to MaxKeyBytes, so internal pages split after a few separators, and values
// whose size sometimes exceeds MaxEntryBytes (ErrEntryTooLarge).
func slottedGen() keyGen {
	lens := []int{0, 1, 7, 9, 120, 1500, MaxKeyBytes - 2}
	vlens := []int{0, 1, 8, 300, 1200, 3000, MaxEntryBytes}
	return keyGen{
		key: func(rt *rapid.T) []byte {
			a := rapid.ByteRange(0, 5).Draw(rt, "k0")
			b := rapid.ByteRange(0, 9).Draw(rt, "k1")
			n := rapid.SampledFrom(lens).Draw(rt, "klen")
			return append([]byte{a, b}, bytes.Repeat([]byte{'x'}, n)...)
		},
		value: func(rt *rapid.T, _ []byte) []byte {
			n := rapid.SampledFrom(vlens).Draw(rt, "vlen")
			first := rapid.SampledFrom([]byte{'a', 'C', 'W'}).Draw(rt, "v0")
			v := bytes.Repeat([]byte{rapid.Byte().Draw(rt, "vb")}, n)
			if n > 0 {
				v[0] = first
			}
			return v
		},
		flags: func(rt *rapid.T) EntryFlags {
			return rapid.SampledFrom([]EntryFlags{0, 0, FlagOversize, FlagValueChain, FlagOversize | FlagValueChain}).Draw(rt, "flags")
		},
		prefix: func(rt *rapid.T, key []byte) int {
			return rapid.IntRange(1, len(key)).Draw(rt, "prefix")
		},
	}
}

// fixedGen draws FIXED WORDS keys of d: the first two words small, the rest
// zero, so lexicographic word order is exercised; values are the leaf width
// minus the key.
func fixedGen(d Descriptor) keyGen { return fixedGenN(d, 40) }

// fixedGenN is fixedGen with first key words drawn from [0, span].
func fixedGenN(d Descriptor, span uint64) keyGen {
	vw := int(d.EntryWidth - d.KeyWidth)
	return keyGen{
		key: func(rt *rapid.T) []byte {
			k := make([]byte, d.KeyWidth)
			le.PutUint64(k, rapid.Uint64Range(0, span).Draw(rt, "w0"))
			if len(k) >= 16 {
				le.PutUint64(k[8:], rapid.Uint64Range(0, 3).Draw(rt, "w1"))
			}
			return k
		},
		value: func(rt *rapid.T, _ []byte) []byte {
			v := make([]byte, vw)
			if vw > 0 {
				v[0] = rapid.SampledFrom([]byte{'a', 'C', 'W'}).Draw(rt, "v0")
				for i := 1; i < vw; i += 97 {
					v[i] = rapid.Byte().Draw(rt, "vb")
				}
			}
			return v
		},
		flags: func(*rapid.T) EntryFlags { return 0 },
		prefix: func(rt *rapid.T, key []byte) int {
			return 8 * rapid.IntRange(1, len(key)/8).Draw(rt, "prefix")
		},
	}
}

// tooLarge reports whether e exceeds the SLOTTED entry limits.
func tooLarge(t *Tree, e Entry) bool {
	return t.desc.Layout == LayoutSlotted && (len(e.Key) > MaxKeyBytes || slottedEntrySize(len(e.Key), len(e.Value)) > MaxEntryBytes)
}

// modelStats records what a model run exercised, so a test can assert that
// its workload reached the structure modifications it claims to cover.
type modelStats struct {
	maxHeight int
	inserts   int
}

// runModel drives t through rapid-drawn operations and compares every result,
// skipLeaves reads [lo, hi) with SkipLeaf after some of the entries, and requires that the cursor
// stands on the entry that its count names, all being the entries of the range.
func skipLeaves(ctx context.Context, rt *rapid.T, t *Tree, lo, hi []byte, all []kv) {
	c := t.Seek(ctx, lo, hi)
	defer c.Close()
	at := 0
	for c.Next() {
		at++
		if rapid.Bool().Draw(rt, "skip") {
			at += c.SkipLeaf()
		}
		if at > len(all) || !bytes.Equal(c.Key(), all[at-1].k) || !bytes.Equal(c.Value(), all[at-1].v) || c.Flags() != all[at-1].f {
			rt.Fatalf("seek [%x, %x): SkipLeaf stands on %x after %d of %d entries", lo, hi, c.Key(), at, len(all))
		}
	}
	if c.Err() != nil || at != len(all) {
		rt.Fatalf("seek [%x, %x): %d of %d entries with SkipLeaf, %v", lo, hi, at, len(all), c.Err())
	}
}

// and the whole tree at the end (and every 16 steps), with the model.
func runModel(ctx context.Context, rt *rapid.T, h *harness, t *Tree, g keyGen, st *modelStats, check func() ([]kv, int, error)) {
	runModelFrom(ctx, rt, h, t, g, nil, st, check)
}

// runModelFrom is runModel over a tree that already holds init.
func runModelFrom(ctx context.Context, rt *rapid.T, h *harness, t *Tree, g keyGen, init []kv, st *modelStats, check func() ([]kv, int, error)) {
	m := newModel(t)
	for _, e := range init {
		m.m[string(e.k)] = e
	}
	lg := h.leafLogger()
	steps := 0
	verify := func(what string) {
		got, height, err := check()
		st.maxHeight = max(st.maxHeight, height)
		if err != nil {
			rt.Fatalf("%s: structure: %v", what, err)
		}
		if err := sameEntries(got, m.sorted()); err != nil {
			rt.Fatalf("%s: content: %v", what, err)
		}
		scan, err := scanAll(ctx, t, nil, nil)
		if err != nil {
			rt.Fatalf("%s: scan: %v", what, err)
		}
		if err := sameEntries(scan, m.sorted()); err != nil {
			rt.Fatalf("%s: scan content: %v", what, err)
		}
	}
	insert := func(rt *rapid.T, e Entry) {
		e.Value = g.value(rt, e.Key)
		err := t.Insert(ctx, e, lg)
		_, exists := m.m[string(e.Key)]
		switch {
		case tooLarge(t, e):
			if !errors.Is(err, ErrEntryTooLarge) {
				rt.Fatalf("insert of %d+%d bytes: %v, want ErrEntryTooLarge", len(e.Key), len(e.Value), err)
			}
		case exists:
			if !errors.Is(err, ErrKeyExists) {
				rt.Fatalf("insert of a present key: %v", err)
			}
		case err != nil:
			rt.Fatalf("insert: %v", err)
		default:
			st.inserts++
			m.m[string(e.Key)] = kv{k: e.Key, v: e.Value, f: e.Flags}
		}
	}
	rt.Repeat(map[string]func(*rapid.T){
		"insert": func(rt *rapid.T) {
			insert(rt, Entry{Key: g.key(rt), Flags: g.flags(rt)})
		},
		"insertMany": func(rt *rapid.T) {
			for range rapid.IntRange(1, 40).Draw(rt, "n") {
				insert(rt, Entry{Key: g.key(rt), Flags: g.flags(rt)})
			}
		},
		"update": func(rt *rapid.T) {
			e := Entry{Key: g.key(rt), Flags: g.flags(rt)}
			e.Value = g.value(rt, e.Key)
			if rapid.Bool().Draw(rt, "existing") && len(m.m) > 0 {
				e.Key = rapid.SampledFrom(m.sorted()).Draw(rt, "pick").k
			}
			err := t.Update(ctx, e, lg)
			_, exists := m.m[string(e.Key)]
			switch {
			case tooLarge(t, e):
				if !errors.Is(err, ErrEntryTooLarge) {
					rt.Fatalf("update too large: %v", err)
				}
			case !exists:
				if !errors.Is(err, ErrKeyNotFound) {
					rt.Fatalf("update of an absent key: %v", err)
				}
			case err != nil:
				rt.Fatalf("update: %v", err)
			default:
				m.m[string(e.Key)] = kv{k: e.Key, v: e.Value, f: e.Flags}
			}
		},
		"delete": func(rt *rapid.T) {
			key := g.key(rt)
			if rapid.IntRange(0, 3).Draw(rt, "existing") > 0 && len(m.m) > 0 {
				key = rapid.SampledFrom(m.sorted()).Draw(rt, "pick").k
			}
			found, err := t.Delete(ctx, key, lg)
			if err != nil {
				rt.Fatalf("delete: %v", err)
			}
			_, exists := m.m[string(key)]
			if found != exists {
				rt.Fatalf("delete found %v, model %v", found, exists)
			}
			delete(m.m, string(key))
		},
		"get": func(rt *rapid.T) {
			key := g.key(rt)
			if rapid.Bool().Draw(rt, "existing") && len(m.m) > 0 {
				key = rapid.SampledFrom(m.sorted()).Draw(rt, "pick").k
			}
			v, f, found, err := t.Get(ctx, key, nil)
			if err != nil {
				rt.Fatalf("get: %v", err)
			}
			want, exists := m.m[string(key)]
			if found != exists || (found && (!bytes.Equal(v, want.v) || f != want.f)) {
				rt.Fatalf("get %x: %x/%d/%v, want %v/%v", key, v, f, found, want, exists)
			}
		},
		"seek": func(rt *rapid.T) {
			var lo, hi []byte
			if rapid.Bool().Draw(rt, "hasLo") {
				lo = g.key(rt)
			}
			if rapid.Bool().Draw(rt, "hasHi") {
				hi = g.key(rt)
			}
			got, err := scanAll(ctx, t, lo, hi)
			if err != nil {
				rt.Fatalf("seek: %v", err)
			}
			if err := sameEntries(got, m.rangeOf(lo, hi)); err != nil {
				rt.Fatalf("seek [%x, %x): %v", lo, hi, err)
			}
			skipLeaves(ctx, rt, t, lo, hi, got)
		},
		"insertUnique": func(rt *rapid.T) {
			e := Entry{Key: g.key(rt), Flags: g.flags(rt)}
			e.Value = g.value(rt, e.Key)
			if len(e.Key) == 0 {
				return
			}
			pl := g.prefix(rt, e.Key)
			err := t.InsertUnique(ctx, e, pl, func(x Entry) UniqueVerdict {
				if !bytes.HasPrefix(x.Key, e.Key[:pl]) {
					panic(fmt.Sprintf("check called on %x outside prefix %x", x.Key, e.Key[:pl]))
				}
				return verdictOf(x.Value)
			}, lg)
			want := error(nil)
			if tooLarge(t, e) {
				want = ErrEntryTooLarge
			} else {
				for _, x := range m.sorted() {
					if !bytes.HasPrefix(x.k, e.Key[:pl]) {
						continue
					}
					if v := verdictOf(x.v); v == UniqueConflict {
						want = ErrUniqueViolation
						break
					} else if v == UniqueWait {
						want = ErrUniqueWait
						break
					}
				}
				if _, exists := m.m[string(e.Key)]; want == nil && exists {
					want = ErrKeyExists
				}
			}
			if want == nil {
				if err != nil {
					rt.Fatalf("insertUnique: %v", err)
				}
				m.m[string(e.Key)] = kv{k: e.Key, v: e.Value, f: e.Flags}
			} else if !errors.Is(err, want) {
				rt.Fatalf("insertUnique: %v, want %v", err, want)
			}
		},
		"": func(rt *rapid.T) {
			steps++
			if steps%16 == 0 {
				verify(fmt.Sprintf("step %d", steps))
			}
		},
	})
	verify("end")
}

// TestTreeModelSlotted compares a SLOTTED BYTES user tree with a reference
// ordered map under random inserts, updates (growing ones split), deletes
// (merges, root shrinks), point reads, range cursors and unique inserts; the
// tree's structure is verified against every invariant of §11 as it goes. The
// operations start from an empty tree and from one whose internal pages have
// split: how far they grow an empty tree is left to the draw.
func TestTreeModelSlotted(t *testing.T) {
	t.Run("empty", func(t *testing.T) { testTreeModelSlotted(t, 0) })
	t.Run("deep", func(t *testing.T) { testTreeModelSlotted(t, 3) })
}

// testTreeModelSlotted runs the model on trees filled up to minHeight first.
func testTreeModelSlotted(t *testing.T, minHeight int) {
	ctx := testCtx(t, 5*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	var st modelStats
	rapid.Check(t, func(rt *rapid.T) {
		// Every iteration drops and releases its tree, so the id is reused
		// and Release runs over every shape the model builds.
		tr := h.userTree(ctx, FirstUserTree)
		defer func() {
			if err := h.dirs.Drop(ctx, tr.id); err != nil {
				rt.Errorf("drop: %v", err)
			}
			if err := h.dirs.Release(ctx, tr.id); err != nil {
				rt.Errorf("release: %v", err)
			}
		}()
		check := func() ([]kv, int, error) {
			return checkDirTreeShape(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
		}
		var init []kv
		if minHeight > 0 {
			init = fillSlotted(ctx, rt, h, tr)
		}
		runModelFrom(ctx, rt, h, tr, slottedGen(), init, &st, check)
	})
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
	// The workload must reach internal-page splits (height 3) to prove them.
	if st.maxHeight < minHeight {
		t.Fatalf("model runs reached height %d, want >= %d (%d inserts)", st.maxHeight, minHeight, st.inserts)
	}
}

// fillSlotted inserts the 60 longest keys of slottedGen, in an order drawn by rt,
// into the empty tree tr and returns the entries. A page holds about four of
// them, so its internal pages split.
func fillSlotted(ctx context.Context, rt *rapid.T, h *harness, tr *Tree) []kv {
	es := make([]kv, 60)
	for i := range es {
		k := append([]byte{byte(i / 10), byte(i % 10)}, bytes.Repeat([]byte{'x'}, MaxKeyBytes-2)...)
		es[i] = kv{k: k, v: []byte{'a'}}
	}
	es = rapid.Permutation(es).Draw(rt, "fill")
	lg := h.leafLogger()
	for _, e := range es {
		if err := tr.Insert(ctx, Entry{Key: e.k, Value: e.v}, lg); err != nil {
			rt.Fatalf("fill: %v", err)
		}
	}
	return es
}

// deepFixed is a FIXED shape with four leaf and four internal entries per
// page, so a few dozen keys build trees of four or five levels and every SMO
// (split at every level, merge, root grow and shrink) runs often.
var deepFixed = Descriptor{Layout: LayoutFixed, KeyFormat: KeyWords, KeyWidth: bodyBytes/4 - childBytes, EntryWidth: bodyBytes / 4}

// TestTreeModelFixedDeep runs the model test on dense sub-trees of the
// deepFixed shape (multi-root forest, FIXED WORDS keys of 509 words).
func TestTreeModelFixedDeep(t *testing.T) {
	ctx := testCtx(t, 5*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512, sub: deepFixed})
	node := uint64(1)
	var st modelStats
	rapid.Check(t, func(rt *rapid.T) {
		tr := h.subtree(ctx, node)
		node++
		defer func() {
			if err := h.dropSubtree(ctx, tr); err != nil {
				rt.Errorf("drop: %v", err)
			}
		}()
		runModel(ctx, rt, h, tr, fixedGen(deepFixed), &st, func() ([]kv, int, error) {
			return h.checkSubtree(ctx, tr.node)
		})
	})
	// Splits at three levels and merges (pages retired) must have run.
	if st.maxHeight < 4 {
		t.Fatalf("model runs reached height %d, want >= 4 (%d inserts)", st.maxHeight, st.inserts)
	}
	if n := len(h.reclaim.list(pagefile.FileKindDense)); n == 0 {
		t.Fatal("no page was retired: no merge or root shrink ran")
	}
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
}

// TestTreeModelSystemShapes runs the model test on every FIXED system-tree
// shape of §12.1 (token indexes, counts, free ids) and on the dense
// adjacency shapes, each in a fresh harness.
func TestTreeModelSystemShapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   uint32
		sub  Descriptor
	}{
		{"label-index", TreeLabelIndex, Descriptor{}},
		{"reltype-index", TreeRelTypeIndex, Descriptor{}},
		{"counts", TreeCounts, Descriptor{}},
		{"free-node-ids", TreeFreeNodeIDs, Descriptor{}},
		{"dense", 0, DenseDescriptor(false)},
		{"dense-weight", 0, DenseDescriptor(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t, 5*time.Minute)
			h := newHarness(t, harnessOpts{sub: tc.sub})
			var tr *Tree
			if tc.id != 0 {
				tr = h.sysTree(ctx, tc.id)
			}
			node := uint64(1)
			var st modelStats
			rapid.Check(t, func(rt *rapid.T) {
				cur := tr
				if cur == nil {
					cur = h.subtree(ctx, node)
					node++
					defer func() {
						if err := h.dropSubtree(ctx, cur); err != nil {
							rt.Errorf("drop: %v", err)
						}
					}()
				} else if err := clearTree(ctx, h, cur); err != nil {
					rt.Fatalf("clear: %v", err)
				}
				runModel(ctx, rt, h, cur, fixedGen(cur.desc), &st, func() ([]kv, int, error) {
					if cur.where == rootInLayer {
						return h.checkSubtree(ctx, cur.node)
					}
					return checkDirTreeShape(h.liveSource(ctx), cur, h.allocs[pagefile.FileKindIndex].Extent())
				})
			})
		})
	}
}

// clearTree deletes every entry of t.
func clearTree(ctx context.Context, h *harness, t *Tree) error {
	all, err := scanAll(ctx, t, nil, nil)
	if err != nil {
		return err
	}
	for _, e := range all {
		if _, err := t.Delete(ctx, e.k, h.leafLogger()); err != nil {
			return err
		}
	}
	return nil
}
