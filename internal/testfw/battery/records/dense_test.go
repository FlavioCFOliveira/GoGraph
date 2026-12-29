package records_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// denseTypes are the relationship types of the dense workload.
var denseTypes = []string{"A", "B", "C"}

// relModel is one live relationship of the dense model, by user keys.
type relModel struct {
	src, dst, typ string
	w             float64
}

// denseModel is the committed state of the dense workload: node ids by user
// key and the live relationships by id.
type denseModel struct {
	ids  map[string]uint64
	rels map[uint64]relModel
	keys []string
	live []uint64
}

// clone returns a copy of m, the pending state of a transaction that may roll
// back.
func (m *denseModel) clone() *denseModel {
	return &denseModel{ids: maps.Clone(m.ids), rels: maps.Clone(m.rels), keys: slices.Clone(m.keys), live: slices.Clone(m.live)}
}

// denseRun is one run of the dense workload.
type denseRun struct {
	g    *graphT
	r    *rand.Rand
	toks map[string]uint32
	seq  int
}

// weight draws a relationship weight (exact in float64, never NaN).
func (s *denseRun) weight() float64 { return float64(s.r.IntN(1<<20)) / 8 }

// node returns the id of key in m, merging the node in tx when m does not
// hold it yet.
func (s *denseRun) node(ctx context.Context, t *testing.T, tx *txT, m *denseModel, key string) uint64 {
	t.Helper()
	if id, ok := m.ids[key]; ok {
		return id
	}
	id, _, err := tx.MergeNode(ctx, key)
	if err != nil {
		t.Fatalf("merge node %s: %v", key, err)
	}
	m.ids[key] = id
	m.keys = append(m.keys, key)
	return id
}

// create adds one relationship of type typ at hub in tx and m: to or from a
// new leaf, an existing node (a parallel relationship when it already has
// one), or a self-loop.
func (s *denseRun) create(ctx context.Context, t *testing.T, tx *txT, m *denseModel, hub, typ string) {
	t.Helper()
	var other string
	switch k := s.r.IntN(10); {
	case k < 7:
		other = fmt.Sprintf("l%d", s.seq)
		s.seq++
	case k < 9:
		other = testfw.Pick(s.r, m.keys)
	default:
		other = hub
	}
	src, dst := hub, other
	if s.r.IntN(2) == 0 {
		src, dst = dst, src
	}
	w := s.weight()
	id, err := tx.CreateRel(ctx, s.node(ctx, t, tx, m, src), s.node(ctx, t, tx, m, dst), typ, w, nil)
	if err != nil {
		t.Fatalf("create %s-[%s]->%s: %v", src, typ, dst, err)
	}
	m.rels[id] = relModel{src: src, dst: dst, typ: typ, w: w}
	m.live = append(m.live, id)
}

// token returns the record token of relationship type name, or 0 when the
// type was never created.
func (s *denseRun) token(ctx context.Context, t *testing.T, name string) uint32 {
	t.Helper()
	if tok, ok := s.toks[name]; ok {
		return tok
	}
	id, ok, err := s.g.TokenIDs().RelType(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return 0
	}
	s.toks[name] = uint32(id) + 1
	return s.toks[name]
}

// TestDenseCursorModel pushes two hubs past the dense threshold T(t) for one
// or two relationship types each — relationships out, in, to existing nodes
// (parallel ones included) and self-loops — then runs random transactions of
// creates, deletes and reweights that commit or roll back. After every
// transaction the dense entries of the hubs, and at the end of every node,
// are compared with the model's live relationships of the node's dense types
// (record.NodeBody.IsDenseType) through every DenseCursor form: SeekAll,
// Seek and SeekNbr in each traversal direction, DenseStore.Get, canonical
// key order, delete stamps only for relationships the model no longer holds,
// and the D18 weight copy when the store keeps one.
func TestDenseCursorModel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openMem(t, env)
	x := newTxs(t)
	s := &denseRun{g: g, r: r, toks: map[string]uint32{}}
	T := threshold(g)
	env.AddNote(fmt.Sprintf("T(t)=%d weightCopy=%v", T, g.Components().Dense.WeightCopy()))

	m := &denseModel{ids: map[string]uint64{}, rels: map[uint64]relModel{}}
	hubs := []string{"h0", "h1"}
	tx := x.begin(ctx, t, g)
	for _, h := range hubs {
		s.node(ctx, t, tx, m, h)
	}
	x.commit(ctx, t, tx)

	type op struct{ hub, typ string }
	var ops []op
	for _, h := range hubs {
		types := slices.Clone(denseTypes)
		testfw.Shuffle(r, types)
		for _, typ := range types[:testfw.IntBetween(r, 1, 2)] {
			for range T + 1 + r.IntN(T/2+1) {
				ops = append(ops, op{h, typ})
			}
		}
	}
	testfw.Shuffle(r, ops)
	for len(ops) > 0 {
		n := min(len(ops), testfw.IntBetween(r, 16, 64))
		tx := x.begin(ctx, t, g)
		for _, o := range ops[:n] {
			s.create(ctx, t, tx, m, o.hub, o.typ)
		}
		x.commit(ctx, t, tx)
		ops = ops[n:]
		s.verify(ctx, t, m, hubs)
	}

	for round := range testfw.AtLeast(r, 10) {
		pending := m.clone()
		tx := x.begin(ctx, t, g)
		for range testfw.IntBetween(r, 1, 24) {
			switch k := r.IntN(10); {
			case k < 5 || len(pending.live) == 0:
				s.create(ctx, t, tx, pending, testfw.Pick(r, hubs), testfw.Pick(r, denseTypes))
			case k < 8:
				i := r.IntN(len(pending.live))
				id := pending.live[i]
				if err := tx.DeleteRel(ctx, id); err != nil {
					t.Fatalf("round %d: delete rel %d: %v", round, id, err)
				}
				delete(pending.rels, id)
				pending.live[i] = pending.live[len(pending.live)-1]
				pending.live = pending.live[:len(pending.live)-1]
			default:
				id := testfw.Pick(r, pending.live)
				w := s.weight()
				if err := tx.SetRelWeight(ctx, id, w); err != nil {
					t.Fatalf("round %d: reweight rel %d: %v", round, id, err)
				}
				rm := pending.rels[id]
				rm.w = w
				pending.rels[id] = rm
			}
		}
		if r.IntN(5) == 0 {
			x.rollback(ctx, t, tx)
		} else {
			x.commit(ctx, t, tx)
			m = pending
		}
		s.verify(ctx, t, m, hubs)
	}
	s.verify(ctx, t, m, m.keys)
}

// verify compares the dense entries of the nodes keys with m.
func (s *denseRun) verify(ctx context.Context, t *testing.T, m *denseModel, keys []string) {
	t.Helper()
	exp := map[string][]record.DenseEntry{}
	add := func(owner string, k record.DenseKey, w float64) {
		exp[owner] = append(exp[owner], record.DenseEntry{Key: k, Weight: weightWord(t, w)})
	}
	for id, rm := range m.rels {
		tok := s.token(ctx, t, rm.typ)
		if rm.src == rm.dst {
			add(rm.src, record.DenseKey{Type: tok, Dir: record.DirLoop, Nbr: m.ids[rm.src], RelID: id}, rm.w)
			continue
		}
		add(rm.src, record.DenseKey{Type: tok, Dir: record.DirOut, Nbr: m.ids[rm.dst], RelID: id}, rm.w)
		add(rm.dst, record.DenseKey{Type: tok, Dir: record.DirIn, Nbr: m.ids[rm.src], RelID: id}, rm.w)
	}
	var allToks []uint32
	for _, name := range denseTypes {
		if tok := s.token(ctx, t, name); tok != 0 {
			allToks = append(allToks, tok)
		}
	}
	buf := new(record.NodeBuffer)
	for _, k := range keys {
		id := m.ids[k]
		body := readBody(ctx, t, s.g, id, buf)
		var want []record.DenseEntry
		for _, e := range exp[k] {
			if body.IsDenseType(e.Key.Type) {
				want = append(want, e)
			}
		}
		slices.SortFunc(want, cmpEntry)
		dense := body.DenseAll() || body.DenseTypeCount() > 0
		s.checkNode(ctx, t, id, want, dense, allToks)
	}
}

// checkNode compares the dense entries of node id with want, its live
// entries in canonical order.
func (s *denseRun) checkNode(ctx context.Context, t *testing.T, id uint64, want []record.DenseEntry, dense bool, toks []uint32) {
	t.Helper()
	ds := s.g.Components().Dense
	copyOn := ds.WeightCopy()
	c := ds.SeekAll(ctx, id, record.Both)
	all := drain(t, &c, fmt.Sprintf("SeekAll(%d, Both)", id))
	for i := 1; i < len(all); i++ {
		if cmpEntry(all[i-1], all[i]) >= 0 {
			t.Fatalf("node %d: entry %+v not after %+v", id, all[i].Key, all[i-1].Key)
		}
	}
	live := liveOnly(t, id, all, want)
	sameEntries(t, fmt.Sprintf("node %d SeekAll(Both)", id), live, want, copyOn)
	if !dense {
		if len(all) != 0 {
			t.Fatalf("node %d: not dense, but its sub-tree holds %d entries", id, len(all))
		}
		return
	}
	for _, dir := range []record.Direction{record.Outgoing, record.Incoming} {
		c := ds.SeekAll(ctx, id, dir)
		got := liveOnly(t, id, drain(t, &c, fmt.Sprintf("SeekAll(%d, %d)", id, dir)), want)
		sameEntries(t, fmt.Sprintf("node %d SeekAll(%d)", id, dir), got, filterEntries(want, func(e record.DenseEntry) bool { return reads(dir, e.Key.Dir) }), copyOn)
	}
	for _, tok := range toks {
		for _, dir := range []record.Direction{record.Outgoing, record.Incoming, record.Both} {
			c := ds.Seek(ctx, id, tok, dir)
			got := liveOnly(t, id, drain(t, &c, fmt.Sprintf("Seek(%d, %d, %d)", id, tok, dir)), want)
			sameEntries(t, fmt.Sprintf("node %d Seek(type %d, %d)", id, tok, dir), got, filterEntries(want, func(e record.DenseEntry) bool {
				return e.Key.Type == tok && reads(dir, e.Key.Dir)
			}), copyOn)
		}
	}
	for range min(len(want), 3) {
		k := testfw.Pick(s.r, want).Key
		c := ds.SeekNbr(ctx, id, k.Type, k.Dir, k.Nbr)
		got := liveOnly(t, id, drain(t, &c, fmt.Sprintf("SeekNbr(%d, %+v)", id, k)), want)
		sameEntries(t, fmt.Sprintf("node %d SeekNbr(%+v)", id, k), got, filterEntries(want, func(e record.DenseEntry) bool {
			return e.Key.Type == k.Type && e.Key.Dir == k.Dir && e.Key.Nbr == k.Nbr
		}), copyOn)
		e, found, err := ds.Get(ctx, id, k)
		if err != nil || !found || e.Deleted() || e.Key != k {
			t.Fatalf("node %d: Get(%+v) = %+v found %v, %v", id, k, e, found, err)
		}
	}
	absent := record.DenseKey{Type: toks[0], Dir: record.DirOut, Nbr: id, RelID: 1 << 47}
	if _, found, err := ds.Get(ctx, id, absent); err != nil || found {
		t.Fatalf("node %d: Get(absent %+v) found %v, %v", id, absent, found, err)
	}
}

// reads reports whether traversal direction dir reads entries of direction
// code d (§8.5: directed cursors return LOOP entries for both OUT and IN).
func reads(dir record.Direction, d record.Dir) bool {
	switch dir {
	case record.Outgoing:
		return d != record.DirIn
	case record.Incoming:
		return d != record.DirOut
	default:
		return true
	}
}

// drain reads c to its end, closes it and fails the test on its error.
func drain(t *testing.T, c *record.DenseCursor, what string) []record.DenseEntry {
	t.Helper()
	defer c.Close()
	var out []record.DenseEntry
	for c.Next() {
		out = append(out, c.Entry())
	}
	if err := c.Err(); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return out
}

// liveOnly returns the entries of got that are not delete stamps. A delete
// stamp is left by a committed delete until purge removes it; it must never
// shadow a live relationship of want.
func liveOnly(t *testing.T, id uint64, got, want []record.DenseEntry) []record.DenseEntry {
	t.Helper()
	out := got[:0:0]
	for _, e := range got {
		if !e.Deleted() {
			out = append(out, e)
			continue
		}
		if _, found := slices.BinarySearchFunc(want, e, cmpEntry); found {
			t.Fatalf("node %d: live relationship %+v read as a delete stamp", id, e.Key)
		}
	}
	return out
}

// sameEntries fails the test when got and want differ in keys or, with the
// weight copy, in weights.
func sameEntries(t *testing.T, what string, got, want []record.DenseEntry, copyOn bool) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d live entries, want %d", what, len(got), len(want))
	}
	for i := range got {
		if got[i].Key != want[i].Key {
			t.Fatalf("%s: entry %d is %+v, want %+v", what, i, got[i].Key, want[i].Key)
		}
		if copyOn && got[i].Weight != want[i].Weight {
			t.Fatalf("%s: entry %+v weight copy %#x, want %#x", what, got[i].Key, got[i].Weight, want[i].Weight)
		}
	}
}

// filterEntries returns the entries of es that keep accepts.
func filterEntries(es []record.DenseEntry, keep func(record.DenseEntry) bool) []record.DenseEntry {
	var out []record.DenseEntry
	for _, e := range es {
		if keep(e) {
			out = append(out, e)
		}
	}
	return out
}

// cmpEntry orders entries by key in canonical order (type, dir, nbr, relID).
func cmpEntry(a, b record.DenseEntry) int {
	wa, wb := a.Key.Words(), b.Key.Words()
	return slices.Compare(wa[:], wb[:])
}

// weightWord returns the D18 weight copy word of w: the fixed-width
// encoding zero-padded to 8 bytes, in page (little-endian) byte order.
func weightWord(t *testing.T, w float64) uint64 {
	t.Helper()
	b, err := codec.Float64Weight().Encode(make([]byte, 0, 8), w)
	if err != nil || len(b) != 8 {
		t.Fatalf("encode weight %v: %d bytes, %v", w, len(b), err)
	}
	return binary.LittleEndian.Uint64(b)
}

// buildHub merges node hub and gives it n relationships of type typ to new
// leaves — out, in, or self-loops — in transactions of up to 64. It returns
// the hub's id and the relationship ids.
func buildHub(ctx context.Context, t *testing.T, g *graphT, x *txs, r *rand.Rand, hub, typ string, n int) (uint64, []uint64) {
	t.Helper()
	var hubID uint64
	rels := make([]uint64, 0, n)
	for len(rels) < n {
		tx := x.begin(ctx, t, g)
		var err error
		if hubID, _, err = tx.MergeNode(ctx, hub); err != nil {
			t.Fatal(err)
		}
		for k := 0; k < 64 && len(rels) < n; k++ {
			leaf, _, err := tx.MergeNode(ctx, fmt.Sprintf("%s-l%d", hub, len(rels)))
			if err != nil {
				t.Fatal(err)
			}
			src, dst := hubID, leaf
			switch r.IntN(8) {
			case 0, 1, 2, 3:
			case 7:
				dst = hubID
			default:
				src, dst = leaf, hubID
			}
			id, err := tx.CreateRel(ctx, src, dst, typ, float64(r.IntN(1000)), nil)
			if err != nil {
				t.Fatal(err)
			}
			rels = append(rels, id)
		}
		x.commit(ctx, t, tx)
	}
	return hubID, rels
}

// TestDenseCorruptionDetected gives a hub of a durable store between T(t)+1
// and 2·T(t) dense entries, closes the store, and damages on disk every
// dense.bin leaf that holds the hub's greatest entry key: a raw bit flip
// (caught by the page CRC), or the key's direction code set to the invalid
// code 3 with the CRC recomputed (caught by record.DecodeDenseKey; the key
// stays the greatest, so the tree order holds). After a reopen the hub's
// DenseCursor and Claims.CheckDenseDelete must fail with pagefile.ErrCorrupt,
// the claimant not doomed.
func TestDenseCorruptionDetected(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	d := newDurable(t, env)

	o := d.open(t, false)
	g := o.Paged()
	T := threshold(g)
	n := T + 1 + r.IntN(T)
	hubID, _ := buildHub(ctx, t, g, newTxs(t), r, "h", "A", n)
	c := g.Components().Dense.SeekAll(ctx, hubID, record.Both)
	ents := drain(t, &c, "SeekAll")
	if len(ents) != n {
		t.Fatalf("hub: %d dense entries, want %d (T(t)=%d)", len(ents), n, T)
	}
	key := ents[len(ents)-1].Key.AppendKey(nil)
	closeDurable(t, o, false)

	path := pagePath(d.dir, pagefile.FileKindDense)
	for _, dmg := range []string{"bitflip", "keydir"} {
		t.Run(dmg, func(t *testing.T) {
			orig, err := os.ReadFile(path) //nolint:gosec // G304: a data file of the test's store under env.TempDir
			if err != nil {
				t.Fatal(err)
			}
			bad := slices.Clone(orig)
			pages := 0
			for off := 0; ; {
				i := bytes.Index(orig[off:], key)
				if i < 0 {
					break
				}
				at := off + i
				off = at + 1
				pg := at / pagefile.PageSize
				p := (*[pagefile.PageSize]byte)(bad[pg*pagefile.PageSize:])
				if headerOf(p).Type != pagefile.PageTypeBTreeLeaf {
					continue
				}
				pages++
				what := "key direction code 3"
				if dmg == "bitflip" {
					what = flipBit(r, p)
				} else {
					p[at%pagefile.PageSize] |= 3 // the low two bits of word 0 are the direction code
					pagefile.SetCRC(p, uint64(pg), pagefile.FileKindDense, pagefile.SeedOf(binary.LittleEndian.Uint64(orig[48:])))
				}
				env.AddNote(fmt.Sprintf("dense.bin page %d: %s", pg, what))
			}
			if pages == 0 {
				t.Fatal("the hub's greatest key is in no dense.bin leaf")
			}
			if err := os.WriteFile(path, bad, 0o600); err != nil { //nolint:gosec // G703: a data file of the test's store under env.TempDir
				t.Fatal(err)
			}
			defer func() {
				if err := os.WriteFile(path, orig, 0o600); err != nil { //nolint:gosec // G703: a data file of the test's store under env.TempDir
					t.Error(err)
				}
			}()

			o := d.open(t, true)
			defer closeDurable(t, o, true)
			g := o.Paged()
			comps := g.Components()
			// Begun before the damaged page is read: a checksum mismatch
			// fail-stops the page cache, and Begin is refused from then on
			// (rmp #3742).
			rd, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer rollback(ctx, t, rd)
			c := comps.Dense.SeekAll(ctx, hubID, record.Both)
			read := 0
			for c.Next() {
				read++
			}
			err = c.Err()
			c.Close()
			if !errors.Is(err, pagefile.ErrCorrupt) {
				t.Errorf("DenseCursor over the damaged hub: %v after %d of %d entries, want pagefile.ErrCorrupt", err, read, n)
			}
			cl := new(mvcc.Claimant)
			cl.Reset(comps.Status, rd.StartTS())
			err = record.NewClaims(cl, comps.Dense).CheckDenseDelete(ctx, hubID)
			if !errors.Is(err, pagefile.ErrCorrupt) || errors.Is(err, mvcc.ErrSerializationConflict) || cl.Doomed() != nil {
				t.Errorf("CheckDenseDelete over the damaged hub: %v (doomed %v), want pagefile.ErrCorrupt", err, cl.Doomed())
			}
		})
	}
}
