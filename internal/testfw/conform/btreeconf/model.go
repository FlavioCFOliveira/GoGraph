package btreeconf

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// layout selects the tree kind a row exercises.
type layout uint8

const (
	// slotted is a SLOTTED BYTES user tree of index.bin.
	slotted layout = iota
	// fixed is a FIXED WORDS dense sub-tree of dense.bin.
	fixed
)

var layouts = []layout{slotted, fixed}

func (l layout) String() string { return [...]string{"slotted", "fixed"}[l] }

// shape selects the key distribution of a key generator.
type shape uint8

const (
	shapeRandom shape = iota
	shapeAscending
	shapeDescending
	shapePrefix
	shapeMax
)

var shapes = []shape{shapeRandom, shapeAscending, shapeDescending, shapePrefix, shapeMax}

func (s shape) String() string {
	return [...]string{"random", "ascending", "descending", "prefix", "max"}[s]
}

// le is the byte order of WORDS keys and of the values the suite encodes.
var le = binary.LittleEndian

// pad8 rounds n up to a multiple of 8.
func pad8(n int) int { return (n + 7) &^ 7 }

// maxSlottedValue is the largest value a SLOTTED entry with a key of k bytes
// holds: an entry is an 8-byte header, the key and the value, each padded to
// 8 bytes, and at most btree.MaxEntryBytes (storage format §11.3).
func maxSlottedValue(k int) int { return btree.MaxEntryBytes - 8 - pad8(k) }

// cmpKey compares two keys of a tree of shape d: WORDS keys as sequences of
// little-endian unsigned 64-bit words, BYTES keys with memcmp, the shorter key
// first on an equal prefix (§11.4).
func cmpKey(d btree.Descriptor, a, b []byte) int {
	if d.KeyFormat == btree.KeyWords {
		for i := 0; i+8 <= len(a) && i+8 <= len(b); i += 8 {
			if c := cmp.Compare(le.Uint64(a[i:]), le.Uint64(b[i:])); c != 0 {
				return c
			}
		}
		return cmp.Compare(len(a), len(b))
	}
	return bytes.Compare(a, b)
}

// keyGen draws the keys and values of one tree.
type keyGen struct {
	r     *rand.Rand
	d     btree.Descriptor
	shape shape
	ctr   uint64
	pre   []byte
	// maxVal bounds the length of an ordinary SLOTTED value.
	maxVal int
}

// newKeyGen returns a generator of keys of shape sh for trees of shape d.
func newKeyGen(r *rand.Rand, d btree.Descriptor, sh shape, maxVal int) *keyGen {
	g := &keyGen{r: r, d: d, shape: sh, maxVal: maxVal}
	switch sh {
	case shapeAscending:
		g.ctr = r.Uint64N(1 << 32)
	case shapeDescending:
		g.ctr = math.MaxUint64 - r.Uint64N(1<<32)
	case shapePrefix:
		if d.Layout == btree.LayoutFixed {
			g.pre = make([]byte, int(d.KeyWidth)-8)
		} else {
			g.pre = make([]byte, 100+r.IntN(900))
		}
		fill(r, g.pre)
	}
	return g
}

// fill writes random bytes into b, eight at a time.
func fill(r *rand.Rand, b []byte) {
	var w [8]byte
	for i := 0; i < len(b); i += 8 {
		le.PutUint64(w[:], r.Uint64())
		copy(b[i:], w[:])
	}
}

// next draws a key.
func (g *keyGen) next() []byte {
	r := g.r
	if g.d.Layout == btree.LayoutFixed {
		k := make([]byte, g.d.KeyWidth)
		switch g.shape {
		case shapeRandom:
			fill(r, k)
		case shapeAscending:
			g.ctr++
			le.PutUint64(k, g.ctr)
			fill(r, k[8:])
		case shapeDescending:
			g.ctr--
			le.PutUint64(k, g.ctr)
			fill(r, k[8:])
		case shapePrefix:
			copy(k, g.pre)
			le.PutUint64(k[len(g.pre):], r.Uint64())
		case shapeMax:
			for i := 0; i < len(k); i += 8 {
				le.PutUint64(k[i:], math.MaxUint64-r.Uint64N(64))
			}
		}
		return k
	}
	switch g.shape {
	case shapeAscending:
		g.ctr++
		return binary.BigEndian.AppendUint64(nil, g.ctr)
	case shapeDescending:
		g.ctr--
		return binary.BigEndian.AppendUint64(nil, g.ctr)
	case shapePrefix:
		return binary.BigEndian.AppendUint64(bytes.Clone(g.pre), r.Uint64())
	case shapeMax:
		k := make([]byte, btree.MaxKeyBytes)
		fill(r, k)
		return k
	}
	// 1 to 48 bytes: the empty key is exercised by the empty-key row alone
	// (btree accepts it, storecheck refuses it; rmp #3651 FINDING 6899).
	k := make([]byte, 1+r.IntN(48))
	fill(r, k)
	return k
}

// value draws a value for key k: FIXED values have the tree's value width;
// SLOTTED values are empty, of the largest length the entry admits (each with
// probability 1/8), or up to maxVal bytes.
func (g *keyGen) value(k []byte) []byte {
	r := g.r
	n := int(g.d.EntryWidth - g.d.KeyWidth)
	if g.d.Layout != btree.LayoutFixed {
		limit := maxSlottedValue(len(k))
		switch r.IntN(8) {
		case 0:
			n = 0
		case 1:
			n = limit
		default:
			n = r.IntN(min(limit, g.maxVal) + 1)
		}
	}
	v := make([]byte, n)
	fill(r, v)
	return v
}

// absent draws a key the model does not hold.
func (g *keyGen) absent(m *tmodel) ([]byte, bool) {
	for range 64 {
		if k := g.next(); !m.has(k) {
			return k, true
		}
	}
	return nil, false
}

// kv is one entry.
type kv struct{ k, v []byte }

// tmodel is the sorted-map model of one tree.
type tmodel struct {
	d btree.Descriptor
	m map[string][]byte
}

func newModel(d btree.Descriptor) *tmodel { return &tmodel{d: d, m: map[string][]byte{}} }

func (m *tmodel) has(k []byte) bool { _, ok := m.m[string(k)]; return ok }

func (m *tmodel) put(k, v []byte) { m.m[string(k)] = bytes.Clone(v) }

func (m *tmodel) del(k []byte) { delete(m.m, string(k)) }

func (m *tmodel) clone() *tmodel { return &tmodel{d: m.d, m: maps.Clone(m.m)} }

// sorted returns the entries in key order.
func (m *tmodel) sorted() []kv {
	out := make([]kv, 0, len(m.m))
	for k, v := range m.m {
		out = append(out, kv{[]byte(k), v})
	}
	slices.SortFunc(out, func(a, b kv) int { return cmpKey(m.d, a.k, b.k) })
	return out
}

// rangeOf returns the entries with lo <= key < hi in key order; nil bounds
// are open.
func (m *tmodel) rangeOf(lo, hi []byte) []kv {
	var out []kv
	for _, e := range m.sorted() {
		if (lo == nil || cmpKey(m.d, e.k, lo) >= 0) && (hi == nil || cmpKey(m.d, e.k, hi) < 0) {
			out = append(out, e)
		}
	}
	return out
}

// pick returns a random key of the model, which must not be empty, drawn
// over the keys in key order so the pick is reproducible (map order is not).
func (m *tmodel) pick(r *rand.Rand) []byte {
	s := m.sorted()
	return s[r.IntN(len(s))].k
}

// scan returns the entries of tr with lo <= key < hi. It fails when the
// cursor returns a key not strictly above the previous one, an entry outside
// the range, or another entry after reporting the end.
func scan(ctx context.Context, tr *btree.Tree, lo, hi []byte) ([]kv, error) {
	d := tr.Descriptor()
	c := tr.Seek(ctx, lo, hi)
	defer c.Close()
	var out []kv
	for c.Next() {
		e := kv{bytes.Clone(c.Key()), bytes.Clone(c.Value())}
		if n := len(out); n > 0 && cmpKey(d, out[n-1].k, e.k) >= 0 {
			return nil, fmt.Errorf("cursor keys out of order: %x then %x", out[n-1].k, e.k)
		}
		if (lo != nil && cmpKey(d, e.k, lo) < 0) || (hi != nil && cmpKey(d, e.k, hi) >= 0) {
			return nil, fmt.Errorf("cursor returned %x outside [%x, %x)", e.k, lo, hi)
		}
		out = append(out, e)
	}
	if err := c.Err(); err != nil {
		return nil, err
	}
	if c.Next() {
		return nil, fmt.Errorf("cursor returned %x after reporting the end", c.Key())
	}
	if err := c.Err(); err != nil {
		return nil, fmt.Errorf("cursor error after the end: %w", err)
	}
	return out, nil
}

// diffEntries describes the first difference between want and got, "" when
// they are equal.
func diffEntries(want, got []kv) string {
	for i := range min(len(want), len(got)) {
		if !bytes.Equal(want[i].k, got[i].k) {
			return fmt.Sprintf("entry %d: key %x, want %x (tree %d entries, model %d)", i, got[i].k, want[i].k, len(got), len(want))
		}
		if !bytes.Equal(want[i].v, got[i].v) {
			return fmt.Sprintf("entry %d key %x: value of %d bytes differs from the model's %d bytes", i, got[i].k, len(got[i].v), len(want[i].v))
		}
	}
	if len(want) != len(got) {
		return fmt.Sprintf("tree holds %d entries, model %d", len(got), len(want))
	}
	return ""
}

// verify fails the row unless a full scan of tr equals m.
func (w *world) verify(tr *btree.Tree, m *tmodel, what string) {
	w.t.Helper()
	got, err := scan(w.ctx(), tr, nil, nil)
	if err != nil {
		w.t.Fatalf("%s: scan: %v", what, err)
	}
	if d := diffEntries(m.sorted(), got); d != "" {
		w.t.Fatalf("%s: %s", what, d)
	}
}

// opKind is a tree write.
type opKind uint8

const (
	opInsert opKind = iota
	opUpdate
	opDelete
)

// op is one write of a crash row's log.
type op struct {
	tree int
	kind opKind
	key  []byte
	val  []byte
}

// applyTo applies o to the tree and returns its error.
func (o op) applyTo(ctx context.Context, tr *btree.Tree, lg btree.Logger) error {
	switch o.kind {
	case opInsert:
		return tr.Insert(ctx, btree.Entry{Key: o.key, Value: o.val}, lg)
	case opUpdate:
		return tr.Update(ctx, btree.Entry{Key: o.key, Value: o.val}, lg)
	}
	found, err := tr.Delete(ctx, o.key, lg)
	if err == nil && !found {
		return errors.New("delete of a present key reported it absent")
	}
	return err
}

// applyModel applies o to m.
func (o op) applyModel(m *tmodel) {
	if o.kind == opDelete {
		m.del(o.key)
		return
	}
	m.put(o.key, o.val)
}
