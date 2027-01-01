package record_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Tests of the work a read of a node or relationship no longer does (rmp #4172,
// #4175, #4183, #4185). They use what the package offered before the change, so
// that each can be seen to fail on the code before it.

// hub4172 commits a node with property p, whose body is in a run, and n outgoing
// relationships of each of the types A and B to nodes of their own.
func hub4172(ctx context.Context, t *testing.T, g *graph3940, n int) (hub uint64) {
	t.Helper()
	commit3940(ctx, t, g, func(tx *tx3940) (err error) {
		props := []paged.Property{{Key: "p", Value: value.StringValue(committed3940)}}
		if hub, err = tx.CreateNode(ctx, []string{"L"}, props); err != nil {
			return err
		}
		for range n {
			for _, typ := range []string{"A", "B"} {
				spoke, err := tx.CreateNode(ctx, nil, nil)
				if err != nil {
					return err
				}
				if _, err := tx.CreateRel(ctx, hub, spoke, typ, 1, nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	return hub
}

// token4172 returns the token id of a relationship type or property key.
func token4172(ctx context.Context, t *testing.T, g *graph3940, k record.TokenKind, name string) uint32 {
	t.Helper()
	id, ok, err := g.Tokens().Lookup(ctx, k, name)
	if err != nil || !ok {
		t.Fatalf("token %s: %v, %v", name, ok, err)
	}
	return id
}

// group4172 returns the frame of the page that holds the body of node id, and the
// word of that page where the group of relationship type typ begins.
func group4172(ctx context.Context, t *testing.T, g *graph3940, id uint64, typ uint32) (frame uint32, word int) {
	t.Helper()
	c := g.Components()
	rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	body, err := rec.Parse(c.Nodes.EntryBytes())
	must3940(t, err)
	grp, ok := body.Adjacency().Group(typ)
	if rec.Slot.DynRef.IsNull() || !ok {
		t.Fatalf("node %d has no group of type %d in a run", id, typ)
	}
	at := len(rec.Body) - len(body.Adjacency().Bytes())
	for got := range body.Adjacency().Groups() {
		if got.Type() == typ {
			break
		}
		at += record.GroupHeaderBytes + got.Header().Count()*c.Nodes.EntryBytes()
	}
	frame, err = c.Pager.Fault(ctx, pagefile.FileKindProps, rec.Slot.DynRef.Page())
	must3940(t, err)
	word = (int(rec.Slot.DynRef.Offset()) + record.DynRunHeaderBytes + at) / 8
	if got := c.Arena.Words(frame)[word]; got&(1<<32-1) != uint64(grp.Type()) {
		t.Fatalf("word %d of the page is %#x, not the header of type %d", word, got, typ)
	}
	return frame, word
}

// swapFirst4172 exchanges the first two entries of the group whose header is word
// word of frame f: the group is then out of order. latched makes the change as a
// writer does, under the exclusive latch; without it the page keeps its version,
// which no code of the store does.
func swapFirst4172(ctx context.Context, t *testing.T, g *graph3940, f uint32, word int, latched bool) {
	t.Helper()
	c := g.Components()
	if latched {
		must3940(t, c.Frames.ExclusiveAcquire(ctx, f))
		defer c.Frames.ExclusiveRelease(f)
	}
	n := c.Nodes.EntryBytes() / 8
	w := make([]uint64, 2*n)
	c.Arena.CopyWords(f, word+1, w)
	c.Arena.StoreWords(f, word+1, append(slices.Clone(w[n:]), w[:n]...))
}

// expand4172 returns the neighbours of node id over the relationship types.
func expand4172(ctx context.Context, g *graph3940, s mvcc.Snapshot, id uint64, types ...uint32) (nbrs []uint64, err error) {
	tc := g.Kernel().RelTraversalCursor()
	defer tc.Close()
	tc.Init(ctx, s, id, record.Outgoing, types)
	for tc.Next() {
		nbrs = append(nbrs, tc.Other())
	}
	return nbrs, tc.Err()
}

// TestPropertyReadLeavesRelationships: the properties of a node whose
// relationship entries are damaged are read, by the property cursor and by the
// node cursor; every read of the relationships reports the damage.
func TestPropertyReadLeavesRelationships(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	id := hub4172(ctx, t, g, 40)
	typ, key := token4172(ctx, t, g, record.TokenRelType, "A"), token4172(ctx, t, g, record.TokenPropKey, "p")
	f, word := group4172(ctx, t, g, id, typ)
	s := g.BeginRead()
	defer g.EndRead(s)
	snap := g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot()
	swapFirst4172(ctx, t, g, f, word, true)
	defer swapFirst4172(ctx, t, g, f, word, true) // the store must close undamaged

	k := g.Kernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	check := func(what string, ok bool, err error) {
		t.Helper()
		if err != nil || !ok {
			t.Fatalf("%s: %v, %v", what, ok, err)
		}
		ok, err = pc.Find(key)
		if text, isText := pc.Text(); err != nil || !ok || !isText || string(text) != committed3940 {
			t.Fatalf("%s: property p: %v, %v", what, ok, err)
		}
	}
	ok, err := pc.InitNode(ctx, snap, id)
	check("PropertyCursor", ok, err)
	nc := k.NodeCursor()
	defer nc.Close()
	if ok, err = nc.Single(ctx, snap, id); err == nil {
		err = nc.Properties(pc)
	}
	check("NodeCursor", ok, err)

	tc := k.RelTraversalCursor()
	defer tc.Close()
	must3940(t, nc.Relationships(tc, record.Outgoing, nil))
	if tc.Next() || !errors.Is(tc.Err(), record.ErrCorrupt) {
		t.Errorf("NodeCursor.Relationships of damaged entries: %v, want ErrCorrupt", tc.Err())
	}
	for _, types := range [][]uint32{nil, {typ}} {
		if _, err := expand4172(ctx, g, snap, id, types...); !errors.Is(err, record.ErrCorrupt) {
			t.Errorf("expansion of types %v over damaged entries: %v, want ErrCorrupt", types, err)
		}
	}
	rec, err := g.Components().Nodes.Read(ctx, id, new(record.NodeBuffer))
	must3940(t, err)
	if _, err := rec.Parse(g.Components().Nodes.EntryBytes()); !errors.Is(err, record.ErrCorrupt) {
		t.Errorf("Parse of the whole body: %v, want ErrCorrupt", err)
	}
}

// TestOrderCheckedOnceForEachPageVersion: the order of a long group is checked by
// the first read of a page version, not by the thousand after it, and again when
// the page was written. The test exchanges two entries behind the back of the
// page's version: a read that checks them again reports it.
func TestOrderCheckedOnceForEachPageVersion(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	id := hub4172(ctx, t, g, 60)
	typ := token4172(ctx, t, g, record.TokenRelType, "A")
	s := g.BeginRead()
	defer g.EndRead(s)
	snap := g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot()
	f, word := group4172(ctx, t, g, id, typ)
	sorted, err := expand4172(ctx, g, snap, id, typ)
	if err != nil || !slices.IsSorted(sorted) || len(sorted) != 60 {
		t.Fatalf("expansion: %d neighbours, %v", len(sorted), err)
	}

	swapFirst4172(ctx, t, g, f, word, false)
	for i := range 1000 {
		if _, err := expand4172(ctx, g, snap, id, typ); err != nil {
			t.Fatalf("read %d of an unchanged page version checked the entries again: %v", i, err)
		}
	}
	// A write that changes nothing makes a new version of the page.
	fr := g.Components().Frames
	must3940(t, fr.ExclusiveAcquire(ctx, f))
	fr.ExclusiveRelease(f)
	for range 2 { // a check that fails is not remembered
		if _, err := expand4172(ctx, g, snap, id, typ); !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("read after a write: %v, want ErrCorrupt", err)
		}
	}
	swapFirst4172(ctx, t, g, f, word, true)
	if got, err := expand4172(ctx, g, snap, id, typ); err != nil || !slices.Equal(got, sorted) {
		t.Fatalf("read after the repair: %v, %v", got, err)
	}
}

// TestRelationshipReadInTwoSections: a relationship whose body is in a run is
// read with one section of its own page and one of the run's, whatever the length
// of the body.
func TestRelationshipReadInTwoSections(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := open3940(t)
	c := g.Components()
	for _, n := range []int{100, 200, 240, 1000} {
		var id uint64
		want := strings.Repeat("r", n)
		commit3940(ctx, t, g, func(tx *tx3940) error {
			node, err := tx.CreateNode(ctx, nil, nil)
			if err == nil {
				id, err = tx.CreateRel(ctx, node, node, "T", 1, []paged.Property{{Key: "p", Value: value.StringValue(want)}})
			}
			return err
		})
		buf := new(record.RelBuffer)
		least := uint64(0)
		for i := range 8 { // another goroutine of the store may read a page meanwhile
			before := c.Pager.Stats().Hits
			rec, err := c.Rels.Read(ctx, id, buf)
			hits := c.Pager.Stats().Hits - before
			if err != nil || rec.RunUnits == 0 || !strings.Contains(string(rec.Props), want) {
				t.Fatalf("%d bytes: relationship %+v, %v", n, rec, err)
			}
			if i == 0 || hits < least {
				least = hits
			}
		}
		if least != 2 {
			t.Errorf("%d bytes: a read accessed pages %d times, want 2", n, least)
		}
	}
}

// block4185 builds a property block of the raw entries given: a key and the bytes
// of its value.
func block4185(entries ...any) (b []byte) {
	for _, e := range entries {
		switch e := e.(type) {
		case int:
			b = binary.AppendUvarint(b, uint64(e))
		case []byte:
			b = append(b, e...)
		}
	}
	return b
}

// TestFindPropDecodesOnlyItsEntry: a value that is passed over is not decoded.
// Each of them is damaged in a way that only a decoder sees, and has the length
// of a sound one. Damage to what the search reads, keys and lengths, is reported.
func TestFindPropDecodesOnlyItsEntry(t *testing.T) {
	testfw.Begin(t)
	want := []byte{byte(record.KindInt64), 84}
	b := func(k record.Kind, data ...byte) []byte { return append([]byte{byte(k)}, data...) }
	chain := append(b(record.KindString|0x80), make([]byte, record.ChainRefBytes)...) // a null reference
	badBool := b(record.KindBool, 7)
	badList := b(record.KindList, 1, byte(record.KindBool), 1, 7)
	for name, bad := range map[string][]byte{"boolean": badBool, "list element": badList, "chain reference": chain} {
		block := block4185(1, bad, 5, want)
		if it := record.NewPropIter(block); it.Next() || !errors.Is(it.Err(), record.ErrCorrupt) {
			t.Fatalf("%s: the iterator accepts the damage: the case proves nothing", name)
		}
		e, ok, err := record.FindProp(block, 5)
		if i, isInt := e.Int64(); err != nil || !ok || !isInt || i != 42 {
			t.Errorf("%s passed over: %+v, %v, %v", name, e, ok, err)
		}
		if _, _, err := record.FindProp(block, 1); !errors.Is(err, record.ErrCorrupt) {
			t.Errorf("%s asked for: %v, want ErrCorrupt", name, err)
		}
	}
	for name, block := range map[string][]byte{
		"key out of order":      block4185(3, b(record.KindBool, 1), 2, b(record.KindBool, 1), 5, want),
		"key twice":             block4185(3, b(record.KindBool, 1), 3, b(record.KindBool, 1), 5, want),
		"key without value":     block4185(1, b(record.KindBool, 1), 2, []byte{}),
		"key too large":         append([]byte{0xFF, 0xFF, 0xFF, 0xFF, 0x7F}, want...),
		"unknown kind":          block4185(1, []byte{0x7E, 1}, 5, want),
		"length beyond block":   block4185(1, b(record.KindString, 100, 'x'), 5, want),
		"length without end":    block4185(1, b(record.KindString, 0xFF)),
		"integer without end":   block4185(1, b(record.KindInt64, 0xFF)),
		"short float":           block4185(1, b(record.KindFloat64, 1, 2, 3)),
		"short boolean":         block4185(1, b(record.KindBool)),
		"short chain reference": block4185(1, chain[:9]),
		"list count":            block4185(1, b(record.KindList, 200, 1, 1, 1)),
		"list element length":   block4185(1, b(record.KindList, 1, byte(record.KindBool), 9, 1)),
		"list without element":  block4185(1, b(record.KindList, 0xFF)),
	} {
		if _, ok, err := record.FindProp(block, 5); ok || !errors.Is(err, record.ErrCorrupt) {
			t.Errorf("%s before the entry: %v, %v, want ErrCorrupt", name, ok, err)
		}
	}
}

// TestFindPropAgainstIterator: on sound blocks of every kind of value FindProp
// finds what the iterator finds, and nothing for a key that is absent.
func TestFindPropAgainstIterator(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	str := func() value.PropertyValue { return value.StringValue(strings.Repeat("s", r.IntN(300))) }
	gens := []func() value.PropertyValue{
		str,
		func() value.PropertyValue { return value.Int64Value(int64(r.Uint64()) >> r.IntN(64)) },
		func() value.PropertyValue { return value.Float64Value(r.NormFloat64()) },
		func() value.PropertyValue { return value.BoolValue(r.IntN(2) == 0) },
		func() value.PropertyValue { return value.BytesValue(make([]byte, r.IntN(20))) },
		func() value.PropertyValue {
			return value.ListValue([]value.PropertyValue{str(), value.Int64Value(-1), value.BoolValue(true)}[:r.IntN(4)])
		},
	}
	for range 200 {
		var props []record.Prop
		for key := uint32(0); len(props) < r.IntN(12); {
			key += 1 + uint32(r.IntN(200))
			props = append(props, record.Prop{Key: key, Value: gens[r.IntN(len(gens))]()})
		}
		block, err := record.EncodeProps(t.Context(), nil, props, nil)
		must3940(t, err)
		sound := map[uint32]record.PropEntry{}
		it := record.NewPropIter(block)
		for it.Next() {
			sound[it.Entry().Key] = it.Entry()
		}
		if it.Err() != nil || len(sound) != len(props) {
			t.Fatalf("iterator: %d entries of %d, %v", len(sound), len(props), it.Err())
		}
		for key := range uint32(2500) {
			got, ok, err := record.FindProp(block, key)
			want, has := sound[key]
			if err != nil || ok != has || got.Kind != want.Kind || !bytes.Equal(got.Data, want.Data) {
				t.Fatalf("FindProp(%d) = %+v, %v, %v; want %+v, %v", key, got, ok, err, want, has)
			}
		}
	}
}
