package btreeconf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// Workload sizes of the short layer; testfw.AtLeast scales them with the
// multiplier (soak 2, nightly 4).
const (
	seqOps          = 300  // operations of one model row
	verifyEvery     = 50   // operations between two full scans of a model row
	cursorKeys      = 400  // entries of a cursor row's tree
	cursorProbes    = 60   // seeks and ranges of a cursor row
	uniqueSlotted   = 60   // prefix-run entries of the SLOTTED unique row
	reclaimEntries  = 300  // entries of the reclaim row's main tree
	reclaimValue    = 1500 // value length of the reclaim row's entries
	reopenEntries   = 100  // entries of each tree of the reopen row
	reopenSubtrees  = 6    // dense sub-trees of the reopen row
	crashOps        = 150  // operations of each phase of a crash row
	concurrentKeys  = 256  // key space of a concurrent row
	concurrentOps   = 1500 // writer operations of a concurrent row
	readers         = 7    // reader goroutines of a concurrent row (one writer: eight in all)
	reclaimDeadline = 30 * time.Second
)

// treeFor returns the tree a row of layout l exercises: user tree 0, or a new
// dense sub-tree of a random node.
func (w *world) treeFor(l layout) *btree.Tree {
	w.t.Helper()
	if l == slotted {
		return w.userTree(0)
	}
	return w.subtree(1 + w.env.Rand().Uint64N(1<<40))
}

// leafCapacity returns the entries of a FIXED leaf of shape d (§11.2).
func leafCapacity(d btree.Descriptor) int {
	return (btree.PageSize - btree.HeaderBytes) / int(d.EntryWidth)
}

// runModel: random writes and lookups of keys of shape sh against the model.
func runModel(t *testing.T, w *world, l layout, sh shape) {
	r := w.env.Rand()
	ctx := w.ctx()
	tr := w.treeFor(l)
	m := newModel(tr.Descriptor())
	g := newKeyGen(r, tr.Descriptor(), sh, 600)
	lg := w.logger()
	n := testfw.AtLeast(r, seqOps)
	for i := range n {
		switch x := r.IntN(100); {
		case x < 50 || len(m.m) == 0:
			k := g.next()
			v := g.value(k)
			err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg)
			if m.has(k) {
				if !errors.Is(err, btree.ErrKeyExists) {
					t.Fatalf("op %d: Insert of present key %x: %v, want ErrKeyExists", i, k, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("op %d: Insert %x (%d-byte value): %v", i, k, len(v), err)
			}
			m.put(k, v)
		case x < 55:
			k := m.pick(r)
			if err := tr.Insert(ctx, btree.Entry{Key: k, Value: g.value(k)}, lg); !errors.Is(err, btree.ErrKeyExists) {
				t.Fatalf("op %d: Insert of present key %x: %v, want ErrKeyExists", i, k, err)
			}
		case x < 70:
			k := m.pick(r)
			v := g.value(k)
			if err := tr.Update(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
				t.Fatalf("op %d: Update %x (%d-byte value): %v", i, k, len(v), err)
			}
			m.put(k, v)
		case x < 73:
			if k, ok := g.absent(m); ok {
				if err := tr.Update(ctx, btree.Entry{Key: k, Value: g.value(k)}, lg); !errors.Is(err, btree.ErrKeyNotFound) {
					t.Fatalf("op %d: Update of absent key %x: %v, want ErrKeyNotFound", i, k, err)
				}
			}
		case x < 93:
			k := m.pick(r)
			if found, err := tr.Delete(ctx, k, lg); err != nil || !found {
				t.Fatalf("op %d: Delete of present key %x: found %v, %v", i, k, found, err)
			}
			m.del(k)
		case x < 95:
			if k, ok := g.absent(m); ok {
				if found, err := tr.Delete(ctx, k, lg); err != nil || found {
					t.Fatalf("op %d: Delete of absent key %x: found %v, %v", i, k, found, err)
				}
			}
		default:
			k := m.pick(r)
			v, _, ok, err := tr.Get(ctx, k, nil)
			if err != nil || !ok || !bytes.Equal(v, m.m[string(k)]) {
				t.Fatalf("op %d: Get of present key %x: ok %v, %v, value equal %v", i, k, ok, err, bytes.Equal(v, m.m[string(k)]))
			}
			if a, okA := g.absent(m); okA {
				if _, _, ok, err := tr.Get(ctx, a, nil); err != nil || ok {
					t.Fatalf("op %d: Get of absent key %x: ok %v, %v", i, a, ok, err)
				}
			}
		}
		if (i+1)%verifyEvery == 0 {
			w.verify(tr, m, fmt.Sprintf("after %d operations", i+1))
		}
	}
	w.verify(tr, m, "end of sequence")
}

// runBoundaries: entries at the size limits of the layout, and trees filled
// to, just over and several times a leaf's capacity, then emptied.
func runBoundaries(t *testing.T, w *world, l layout) {
	r := w.env.Rand()
	ctx := w.ctx()
	tr := w.treeFor(l)
	d := tr.Descriptor()
	m := newModel(d)
	lg := w.logger()
	insert := func(k, v []byte) {
		t.Helper()
		if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
			t.Fatalf("Insert %d-byte key, %d-byte value: %v", len(k), len(v), err)
		}
		m.put(k, v)
	}
	refuse := func(k, v []byte, want error) {
		t.Helper()
		if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); !errors.Is(err, want) {
			t.Fatalf("Insert %d-byte key, %d-byte value: %v, want %v", len(k), len(v), err, want)
		}
	}
	rnd := func(n int) []byte { b := make([]byte, n); fill(r, b); return b }

	var key func(i uint64) []byte
	var val []byte
	if l == slotted {
		big := rnd(btree.MaxKeyBytes + 1)
		refuse(big, nil, btree.ErrEntryTooLarge)
		if _, _, _, err := tr.Get(ctx, big, nil); !errors.Is(err, btree.ErrEntryTooLarge) {
			t.Fatalf("Get of a %d-byte key: %v, want ErrEntryTooLarge", len(big), err)
		}
		for _, kl := range []int{btree.MaxKeyBytes, 1 + r.IntN(200), 1} {
			k := rnd(kl)
			refuse(k, rnd(maxSlottedValue(kl)+1), btree.ErrEntryTooLarge)
			insert(k, rnd(maxSlottedValue(kl)))
			if err := tr.Update(ctx, btree.Entry{Key: k, Value: rnd(maxSlottedValue(kl) + 1)}, lg); !errors.Is(err, btree.ErrEntryTooLarge) {
				t.Fatalf("Update of a %d-byte key to an oversized value: %v, want ErrEntryTooLarge", kl, err)
			}
		}
		w.verify(tr, m, "after the size-limit entries")
		// Full-size entries: 8-byte keys whose entries are exactly MaxEntryBytes.
		key = func(i uint64) []byte { return binary.BigEndian.AppendUint64([]byte{0xFF}, i) }
		val = rnd(maxSlottedValue(9))
	} else {
		kw, vw := int(d.KeyWidth), int(d.EntryWidth-d.KeyWidth)
		refuse(rnd(kw-8), rnd(vw), btree.ErrInvalidKey)
		refuse(rnd(kw+8), rnd(vw), btree.ErrInvalidKey)
		refuse(rnd(kw), rnd(vw+8), btree.ErrInvalidKey)
		refuse(rnd(kw), rnd(vw-8), btree.ErrInvalidKey)
		if _, _, _, err := tr.Get(ctx, rnd(kw-8), nil); !errors.Is(err, btree.ErrInvalidKey) {
			t.Fatalf("Get of a %d-byte key: %v, want ErrInvalidKey", kw-8, err)
		}
		key = func(i uint64) []byte { k := make([]byte, kw); le.PutUint64(k, i); return k }
		val = rnd(vw)
	}
	perLeaf := 4 // SLOTTED full-size entries per page (MaxEntryBytes is a quarter page)
	if l == fixed {
		perLeaf = leafCapacity(d)
	}
	var next uint64
	for _, target := range []int{perLeaf, perLeaf + 1, 2 * perLeaf, 2*perLeaf + 1, 4*perLeaf + 1, 16*perLeaf + 1} {
		for len(m.m) < target+3 { // +3: the size-limit entries of the SLOTTED row
			insert(key(next), val)
			next++
		}
		w.verify(tr, m, fmt.Sprintf("after filling to %d full-size entries", target))
	}
	ks := m.sorted()
	testfw.Shuffle(r, ks)
	for i, e := range ks {
		if found, err := tr.Delete(ctx, e.k, lg); err != nil || !found {
			t.Fatalf("Delete %x: found %v, %v", e.k, found, err)
		}
		m.del(e.k)
		if left := len(ks) - i - 1; left == perLeaf || left == perLeaf/4 || left <= 1 {
			w.verify(tr, m, fmt.Sprintf("after deleting down to %d entries", left))
		}
	}
}

// runEmptyKey: a SLOTTED tree refuses to store the empty key
// (docs/storage-format-v1.md §11.4: a stored BYTES key has at least one byte,
// rmp #3741) through Insert, InsertUnique and BulkLoad with ErrInvalidKey and
// stays unchanged; the shortest legal keys are stored, found and scanned in
// order; the empty key is still a valid lookup key and lower cursor bound;
// the store passes storecheck level 2.
func runEmptyKey(t *testing.T, w *world) {
	ctx := w.ctx()
	tr := w.userTree(0)
	m := newModel(tr.Descriptor())
	lg := w.logger()
	for _, k := range [][]byte{{0}, {0, 0}, {1}} {
		v := bytes.Repeat([]byte{7}, len(k)+1)
		if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
			t.Fatalf("Insert %x: %v", k, err)
		}
		m.put(k, v)
	}
	empty := btree.Entry{Key: []byte{}, Value: []byte{7}}
	if err := tr.Insert(ctx, empty, lg); !errors.Is(err, btree.ErrInvalidKey) {
		t.Fatalf("Insert of the empty key: %v, want btree.ErrInvalidKey", err)
	}
	ok := func(btree.Entry) btree.UniqueVerdict { return btree.UniqueOK }
	if err := tr.InsertUnique(ctx, empty, 0, ok, lg); !errors.Is(err, btree.ErrInvalidKey) {
		t.Fatalf("InsertUnique of the empty key: %v, want btree.ErrInvalidKey", err)
	}
	if _, _, found, err := tr.Get(ctx, []byte{}, nil); err != nil || found {
		t.Fatalf("Get of the empty key: found %v, %v; want absent", found, err)
	}
	w.verify(tr, m, "tree after refused empty-key writes")
	bulk := w.userTree(1)
	src := func(yield func(btree.Entry, error) bool) {
		for _, e := range []btree.Entry{empty, {Key: []byte{1}, Value: []byte{7}}} {
			if !yield(e, nil) {
				return
			}
		}
	}
	if err := bulk.BulkLoad(ctx, src); !errors.Is(err, btree.ErrInvalidKey) {
		t.Fatalf("BulkLoad of the empty key: %v, want btree.ErrInvalidKey", err)
	}
	w.verify(bulk, newModel(bulk.Descriptor()), "tree after a refused empty-key bulk load")
}

// minKey and maxKey return keys below and above every key a tree of shape d
// can hold.
func minKey(d btree.Descriptor) []byte {
	if d.Layout == btree.LayoutFixed {
		return make([]byte, d.KeyWidth)
	}
	return []byte{}
}

func maxKey(d btree.Descriptor) []byte {
	n := int(d.KeyWidth)
	if d.Layout != btree.LayoutFixed {
		n = btree.MaxKeyBytes
	}
	return bytes.Repeat([]byte{0xFF}, n)
}

// runCursor: seeks land on the first key at or above the bound, ranges equal
// the model's, iteration is strictly increasing and ends exactly once.
func runCursor(t *testing.T, w *world, l layout) {
	r := w.env.Rand()
	ctx := w.ctx()
	tr := w.treeFor(l)
	d := tr.Descriptor()
	m := newModel(d)
	g := newKeyGen(r, d, shapeRandom, 200)
	lg := w.logger()
	for range testfw.AtLeast(r, cursorKeys) {
		k, ok := g.absent(m)
		if !ok {
			continue
		}
		v := g.value(k)
		if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
			t.Fatalf("Insert %x: %v", k, err)
		}
		m.put(k, v)
	}
	w.verify(tr, m, "populated tree")
	probe := func() []byte {
		switch r.IntN(5) {
		case 0:
			return m.pick(r)
		case 1:
			k, _ := g.absent(m)
			return k
		case 2:
			return minKey(d)
		case 3:
			return maxKey(d)
		}
		return nil
	}
	check := func(lo, hi []byte) {
		t.Helper()
		got, err := scan(ctx, tr, lo, hi)
		if err != nil {
			t.Fatalf("Seek(%x, %x): %v", lo, hi, err)
		}
		if diff := diffEntries(m.rangeOf(lo, hi), got); diff != "" {
			t.Fatalf("Seek(%x, %x): %s", lo, hi, diff)
		}
	}
	for range cursorProbes {
		check(probe(), nil)
		lo, hi := probe(), probe()
		if lo != nil && hi != nil && cmpKey(d, lo, hi) > 0 && r.IntN(2) == 0 {
			lo, hi = hi, lo
		}
		check(lo, hi)
	}
	k := m.pick(r)
	check(k, k)
}

// uniquePrefix returns the 8-byte unique prefix encoding of p for layout l:
// a big-endian word for BYTES keys, a little-endian word for WORDS keys.
func uniquePrefix(l layout, p uint64) []byte {
	if l == slotted {
		return binary.BigEndian.AppendUint64(nil, p)
	}
	return le.AppendUint64(nil, p)
}

// runUnique: InsertUnique checks exactly the entries of the prefix run and
// honours each verdict.
func runUnique(t *testing.T, w *world, l layout) {
	r := w.env.Rand()
	ctx := w.ctx()
	tr := w.treeFor(l)
	d := tr.Descriptor()
	m := newModel(d)
	lg := w.logger()
	mk := func(p, s uint64) []byte {
		if l == slotted {
			return binary.BigEndian.AppendUint64(uniquePrefix(l, p), s)
		}
		k := make([]byte, d.KeyWidth)
		copy(k, uniquePrefix(l, p))
		le.PutUint64(k[8:], s)
		return k
	}
	val := func() []byte {
		n := int(d.EntryWidth - d.KeyWidth)
		if l == slotted {
			n = 800 + r.IntN(200)
		}
		v := make([]byte, n)
		fill(r, v)
		return v
	}
	p := 1 + r.Uint64N(1<<62)
	for _, np := range []uint64{p - 1, p + 1} {
		for range 20 {
			k, v := mk(np, r.Uint64()), val()
			if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
				t.Fatalf("Insert neighbour %x: %v", k, err)
			}
			m.put(k, v)
		}
	}
	var (
		verdict btree.UniqueVerdict
		seen    map[string]bool
		bad     []byte
	)
	want := uniquePrefix(l, p)
	check := func(e btree.Entry) btree.UniqueVerdict {
		if !bytes.HasPrefix(e.Key, want) && bad == nil {
			bad = bytes.Clone(e.Key)
		}
		seen[string(e.Key)] = true
		return verdict
	}
	ins := func(k []byte, v btree.UniqueVerdict) error {
		verdict, seen = v, map[string]bool{}
		return tr.InsertUnique(ctx, btree.Entry{Key: k, Value: val()}, 8, check, lg)
	}
	present := func(k []byte) bool {
		_, _, ok, err := tr.Get(ctx, k, nil)
		if err != nil {
			t.Fatalf("Get %x: %v", k, err)
		}
		return ok
	}
	first := mk(p, r.Uint64())
	if err := ins(first, btree.UniqueConflict); err != nil || len(seen) != 0 {
		t.Fatalf("first InsertUnique of the prefix: %v, %d entries checked, want nil and none", err, len(seen))
	}
	m.put(first, nil)
	second := mk(p, r.Uint64())
	if err := ins(second, btree.UniqueConflict); !errors.Is(err, btree.ErrUniqueViolation) || present(second) {
		t.Fatalf("InsertUnique over a conflicting entry: %v, inserted %v; want ErrUniqueViolation and no insert", err, present(second))
	}
	if err := ins(second, btree.UniqueWait); !errors.Is(err, btree.ErrUniqueWait) || present(second) {
		t.Fatalf("InsertUnique asked to wait: %v, inserted %v; want ErrUniqueWait and no insert", err, present(second))
	}
	if err := ins(second, btree.UniqueOK); err != nil || !present(second) {
		t.Fatalf("InsertUnique with no conflict: %v, inserted %v", err, present(second))
	}
	m.put(second, nil)
	run := uniqueSlotted
	if l == fixed {
		run = 2 * leafCapacity(d)
	}
	for range testfw.AtLeast(r, run) {
		k := mk(p, r.Uint64())
		if m.has(k) {
			continue
		}
		if err := ins(k, btree.UniqueOK); err != nil {
			t.Fatalf("InsertUnique %x: %v", k, err)
		}
		m.put(k, nil)
	}
	last := mk(p, r.Uint64())
	if err := ins(last, btree.UniqueOK); err != nil {
		t.Fatalf("InsertUnique %x: %v", last, err)
	}
	var runKeys []string
	for k := range m.m {
		if bytes.HasPrefix([]byte(k), want) {
			runKeys = append(runKeys, k)
		}
	}
	m.put(last, nil)
	missed := 0
	for _, k := range runKeys {
		if !seen[k] {
			missed++
		}
	}
	if missed != 0 || len(seen) != len(runKeys) {
		t.Fatalf("InsertUnique checked %d entries, %d of the %d entries of the prefix run missed", len(seen), missed, len(runKeys))
	}
	if bad != nil {
		t.Fatalf("InsertUnique checked %x, outside the prefix %x", bad, want)
	}
	if err := ins(last, btree.UniqueOK); !errors.Is(err, btree.ErrKeyExists) {
		t.Fatalf("InsertUnique of an exact duplicate: %v, want ErrKeyExists", err)
	}
	got, err := scan(ctx, tr, nil, nil)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(got) != len(m.m) {
		t.Fatalf("tree holds %d entries, model %d", len(got), len(m.m))
	}
	for _, e := range got {
		if !m.has(e.k) {
			t.Fatalf("tree holds %x, which no successful insert wrote", e.k)
		}
	}
}

// runReclaim: deletions, a tree release and an emptied dense sub-tree's drop
// hand pages to the Reclaimer, which frees them.
func runReclaim(t *testing.T, w *world) {
	r := w.env.Rand()
	ctx := w.ctx()
	rc := w.comps().Reclaimer
	st0 := rc.Stats()
	lg := w.logger()
	populate := func(tr *btree.Tree, n int, vlen func() int) *tmodel {
		t.Helper()
		m := newModel(tr.Descriptor())
		g := newKeyGen(r, tr.Descriptor(), shapeRandom, 0)
		for range n {
			k, ok := g.absent(m)
			if !ok {
				continue
			}
			v := make([]byte, vlen())
			fill(r, v)
			if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
				t.Fatalf("Insert %x: %v", k, err)
			}
			m.put(k, v)
		}
		return m
	}
	emptyAll := func(tr *btree.Tree, m *tmodel) {
		t.Helper()
		ks := m.sorted()
		testfw.Shuffle(r, ks)
		for _, e := range ks {
			if found, err := tr.Delete(ctx, e.k, lg); err != nil || !found {
				t.Fatalf("Delete %x: found %v, %v", e.k, found, err)
			}
			m.del(e.k)
		}
		w.verify(tr, m, "emptied tree")
	}
	tr := w.userTree(0)
	m := populate(tr, testfw.AtLeast(r, reclaimEntries), func() int { return reclaimValue })
	w.verify(tr, m, "populated tree")
	emptyAll(tr, m)
	st1 := rc.Stats()
	if st1.Retired <= st0.Retired {
		t.Fatalf("deleting %d-page worth of entries retired no page: merges handed nothing to the Reclaimer", reclaimEntries*reclaimValue/btree.PageSize)
	}

	dir, id := w.trees.Directory, w.ids[1]
	populate(w.userTree(1), testfw.AtLeast(r, reclaimEntries/2), func() int { return reclaimValue })
	if err := dir.Drop(ctx, id); err != nil {
		t.Fatalf("Drop tree %d: %v", id, err)
	}
	if _, err := dir.Open(ctx, id); !errors.Is(err, btree.ErrTreeDropped) {
		t.Fatalf("Open of dropped tree %d: %v, want ErrTreeDropped", id, err)
	}
	before := rc.Stats().Retired
	if err := dir.Release(ctx, id); err != nil {
		t.Fatalf("Release tree %d: %v", id, err)
	}
	if _, err := dir.Open(ctx, id); !errors.Is(err, btree.ErrTreeNotFound) {
		t.Fatalf("Open of released tree %d: %v, want ErrTreeNotFound", id, err)
	}
	if rc.Stats().Retired <= before {
		t.Fatalf("Release of populated tree %d retired no page", id)
	}
	if err := dir.Create(ctx, id, btree.Descriptor{Layout: btree.LayoutSlotted, KeyFormat: btree.KeyBytes}); err != nil {
		t.Fatalf("Create of released tree id %d: %v", id, err)
	}
	w.verify(w.userTree(1), newModel(tr.Descriptor()), "re-created tree")

	node := 1 + r.Uint64N(1<<40)
	st := w.subtree(node)
	sm := populate(st, 3*leafCapacity(st.Descriptor()), func() int { return int(st.Descriptor().EntryWidth - st.Descriptor().KeyWidth) })
	emptyAll(st, sm)
	before = rc.Stats().Retired
	dropped, err := w.trees.Forest.DropEmpty(ctx, node)
	if err != nil || !dropped {
		t.Fatalf("DropEmpty of emptied sub-tree %d: dropped %v, %v", node, dropped, err)
	}
	if _, _, _, err := st.Get(ctx, make([]byte, st.Descriptor().KeyWidth), nil); !errors.Is(err, btree.ErrTreeNotFound) {
		t.Fatalf("Get in dropped sub-tree %d: %v, want ErrTreeNotFound", node, err)
	}
	if rc.Stats().Retired <= before {
		t.Fatalf("DropEmpty of sub-tree %d retired no page", node)
	}

	deadline := time.Now().Add(reclaimDeadline)
	for {
		rc.Notify()
		s := rc.Stats()
		if err := rc.Err(); err != nil {
			t.Fatalf("reclaimer: %v", err)
		}
		if s.Queued == 0 && s.Freed-st0.Freed+s.Dropped-st0.Dropped >= s.Retired-st0.Retired {
			if s.Freed == st0.Freed {
				t.Fatalf("reclaimer freed no page of %d retired", s.Retired-st0.Retired)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reclaimer freed %d of %d retired pages within %v (queued %d)", s.Freed-st0.Freed, s.Retired-st0.Retired, reclaimDeadline, s.Queued)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runReopen: every tree, its contents and the dense root layer survive a
// clean close and reopen.
func runReopen(t *testing.T, w *world) {
	r := w.env.Rand()
	ctx := w.ctx()
	lg := w.logger()
	fillTree := func(tr *btree.Tree) *tmodel {
		t.Helper()
		m := newModel(tr.Descriptor())
		g := newKeyGen(r, tr.Descriptor(), testfw.Pick(r, shapes), 400)
		for range testfw.AtLeast(r, reopenEntries) {
			k, ok := g.absent(m)
			if !ok {
				continue
			}
			v := g.value(k)
			if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
				t.Fatalf("Insert %x: %v", k, err)
			}
			m.put(k, v)
		}
		return m
	}
	users := make([]*tmodel, userTrees)
	for i := range users {
		users[i] = fillTree(w.userTree(i))
	}
	subs := map[uint64]*tmodel{}
	for n := testfw.AtLeast(r, reopenSubtrees); len(subs) < n; {
		node := 1 + r.Uint64N(1<<40)
		if subs[node] == nil {
			subs[node] = fillTree(w.subtree(node))
		}
	}
	w.closeStore()
	w.open()
	for i, m := range users {
		w.verify(w.userTree(i), m, fmt.Sprintf("user tree %d after reopen", w.ids[i]))
	}
	nodes := make([]uint64, 0, len(subs))
	for node, m := range subs {
		w.verify(w.existingSubtree(node), m, fmt.Sprintf("dense sub-tree %d after reopen", node))
		nodes = append(nodes, node)
	}
	slices.Sort(nodes)
	layer, err := scan(ctx, w.trees.Forest.RootLayer(), nil, nil)
	if err != nil {
		t.Fatalf("scan root layer: %v", err)
	}
	got := make([]uint64, len(layer))
	for i, e := range layer {
		got[i] = le.Uint64(e.k)
	}
	if !slices.Equal(got, nodes) {
		t.Fatalf("root layer after reopen names nodes %v, want %v", got, nodes)
	}
	if _, err := w.trees.Directory.Open(ctx, btree.MaxTrees-1); !errors.Is(err, btree.ErrTreeNotFound) {
		t.Fatalf("Open of never-created tree %d: %v, want ErrTreeNotFound", btree.MaxTrees-1, err)
	}
	absent := nodes[len(nodes)-1] + 1
	st := w.existingSubtree(absent)
	if _, _, _, err := st.Get(ctx, make([]byte, st.Descriptor().KeyWidth), nil); !errors.Is(err, btree.ErrTreeNotFound) {
		t.Fatalf("Get in absent sub-tree %d: %v, want ErrTreeNotFound", absent, err)
	}
}

// crashKind selects the crash of a crash row.
type crashKind uint8

const (
	crashHost crashKind = iota
	crashHostAfterCheckpoint
	crashProcess
)

// randomOp draws a write against m: an insert of an absent key, or an update
// or delete of a present one. It reports false when no absent key was found
// for an insert.
func randomOp(r *rand.Rand, tree int, g *keyGen, m *tmodel) (op, bool) {
	x := r.IntN(100)
	if x < 55 || len(m.m) == 0 {
		k, ok := g.absent(m)
		if !ok {
			return op{}, false
		}
		return op{tree: tree, kind: opInsert, key: k, val: g.value(k)}, true
	}
	k := m.pick(r)
	if x < 75 {
		return op{tree: tree, kind: opUpdate, key: k, val: g.value(k)}, true
	}
	return op{tree: tree, kind: opDelete, key: k}, true
}

// runCrash: after a crash, the recovered trees equal the models after some
// prefix of the operations that includes every operation the WAL had made
// durable.
func runCrash(t *testing.T, w *world, kind crashKind) {
	r := w.env.Rand()
	ctx := w.ctx()
	lg := w.logger()
	node := 1 + r.Uint64N(1<<40)
	trees := func(create bool) []*btree.Tree {
		if create {
			return []*btree.Tree{w.userTree(0), w.userTree(1), w.subtree(node)}
		}
		return []*btree.Tree{w.userTree(0), w.userTree(1), w.existingSubtree(node)}
	}
	trs := trees(true)
	models := make([]*tmodel, len(trs))
	gens := make([]*keyGen, len(trs))
	for i, tr := range trs {
		models[i] = newModel(tr.Descriptor())
		gens[i] = newKeyGen(r, tr.Descriptor(), shapeRandom, 300)
	}
	var log []op
	phase := func() {
		t.Helper()
		for range testfw.AtLeast(r, crashOps) {
			i := r.IntN(len(trs))
			o, ok := randomOp(r, i, gens[i], models[i])
			if !ok {
				continue
			}
			if err := o.applyTo(ctx, trs[i], lg); err != nil {
				t.Fatalf("op %d on tree %d: %v", len(log), i, err)
			}
			o.applyModel(models[i])
			log = append(log, o)
		}
	}
	phase()
	if err := w.comps().WAL.Sync(); err != nil {
		t.Fatalf("WAL sync: %v", err)
	}
	synced := len(log)
	durable := make([]*tmodel, len(models))
	for i, m := range models {
		durable[i] = m.clone()
	}
	if kind == crashHostAfterCheckpoint {
		if err := w.comps().Checkpoint.RunOnce(ctx); err != nil {
			t.Fatalf("checkpoint: %v", err)
		}
	}
	phase()
	w.crash(kind != crashProcess)
	w.env.AddNote(fmt.Sprintf("btreeconf.crash{ops=%d synced=%d discarded=%d}", len(log), synced, w.disk.LastCrashDiscardedBytes()))
	w.open()
	trs = trees(false)
	got := make([][]kv, len(trs))
	for i, tr := range trs {
		var err error
		if got[i], err = scan(ctx, tr, nil, nil); err != nil {
			t.Fatalf("scan tree %d after recovery: %v", i, err)
		}
	}
	equal := func(ms []*tmodel) string {
		for i, m := range ms {
			if d := diffEntries(m.sorted(), got[i]); d != "" {
				return fmt.Sprintf("tree %d: %s", i, d)
			}
		}
		return ""
	}
	first := equal(durable)
	if first == "" {
		return
	}
	for k := synced; k < len(log); k++ {
		log[k].applyModel(durable[log[k].tree])
		if equal(durable) == "" {
			return
		}
	}
	t.Fatalf("the recovered trees equal no prefix of the %d operations that includes the %d the WAL made durable: against the durable prefix %s; against all operations %s",
		len(log), synced, first, equal(durable))
}

// concValue returns the value of key at version ver with length n (n >= 16):
// the version, a hash of key and version, and filler derived from the hash,
// so a reader can tell a torn or misplaced value from a whole one.
func concValue(key []byte, ver uint64, n int) []byte {
	h := fnv.New64a()
	_, _ = h.Write(key) // hash.Hash.Write never returns an error
	sum := h.Sum64() ^ (ver * 0x9E3779B97F4A7C15)
	v := make([]byte, n)
	le.PutUint64(v, ver)
	le.PutUint64(v[8:], sum)
	for i := 16; i < n; i++ {
		v[i] = v[8+i%8] ^ v[8+(i/8)%8] ^ v[i%8]
	}
	return v
}

// checkValue reports whether v is a whole value of key.
func checkValue(key, v []byte) error {
	if len(v) < 16 {
		return fmt.Errorf("value of key %x has %d bytes, below the 16-byte header", key, len(v))
	}
	if !bytes.Equal(v, concValue(key, le.Uint64(v), len(v))) {
		return fmt.Errorf("torn or misplaced value under key %x (version %d, %d bytes)", key, le.Uint64(v), len(v))
	}
	return nil
}

// runConcurrent: readers never observe out-of-order keys or torn values while
// one writer inserts, updates and deletes; the final tree equals the writer's
// model.
func runConcurrent(t *testing.T, w *world, l layout) {
	r := w.env.Rand()
	ctx := w.ctx()
	tr := w.treeFor(l)
	d := tr.Descriptor()
	m := newModel(d)
	g := newKeyGen(r, d, shapeRandom, 0)
	keys := make([][]byte, 0, concurrentKeys)
	for len(keys) < concurrentKeys {
		k := g.next()
		if !slices.ContainsFunc(keys, func(x []byte) bool { return bytes.Equal(x, k) }) {
			keys = append(keys, k)
		}
	}
	vlen := func(rr *rand.Rand) int {
		if l == fixed {
			return int(d.EntryWidth - d.KeyWidth)
		}
		return 16 + rr.IntN(285)
	}
	lg := w.logger()
	vers := make([]uint64, len(keys))
	for i, k := range keys[:len(keys)/2] {
		vers[i] = 1
		v := concValue(k, 1, vlen(r))
		if err := tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err != nil {
			t.Fatalf("Insert %x: %v", k, err)
		}
		m.put(k, v)
	}
	ops := testfw.AtLeast(r, concurrentOps)
	wr := w.env.Fork()
	rrs := make([]*rand.Rand, readers)
	for i := range rrs {
		rrs[i] = w.env.Fork()
	}
	var (
		done atomic.Bool
		wg   sync.WaitGroup
	)
	errs := make(chan error, readers+1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer done.Store(true)
		for i := range ops {
			j := wr.IntN(len(keys))
			k := keys[j]
			var err error
			switch {
			case !m.has(k):
				vers[j]++
				v := concValue(k, vers[j], vlen(wr))
				if err = tr.Insert(ctx, btree.Entry{Key: k, Value: v}, lg); err == nil {
					m.put(k, v)
				}
			case wr.IntN(3) < 2:
				vers[j]++
				v := concValue(k, vers[j], vlen(wr))
				if err = tr.Update(ctx, btree.Entry{Key: k, Value: v}, lg); err == nil {
					m.put(k, v)
				}
			default:
				var found bool
				if found, err = tr.Delete(ctx, k, lg); err == nil && !found {
					err = errors.New("delete of a present key reported it absent")
				}
				m.del(k)
			}
			if err != nil {
				errs <- fmt.Errorf("writer op %d on key %x: %w", i, k, err)
				return
			}
		}
	}()
	for _, rr := range rrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var dst []byte
			for !done.Load() {
				var err error
				switch rr.IntN(3) {
				case 0, 1:
					var lo, hi []byte
					if rr.IntN(2) == 0 {
						lo, hi = keys[rr.IntN(len(keys))], keys[rr.IntN(len(keys))]
					}
					var es []kv
					if es, err = scan(ctx, tr, lo, hi); err == nil {
						for _, e := range es {
							if err = checkValue(e.k, e.v); err != nil {
								break
							}
						}
					}
				default:
					k := keys[rr.IntN(len(keys))]
					var ok bool
					if dst, _, ok, err = tr.Get(ctx, k, dst[:0]); err == nil && ok {
						err = checkValue(k, dst)
					}
				}
				if err != nil {
					errs <- fmt.Errorf("reader: %w", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	w.verify(tr, m, "after the concurrent run")
}
