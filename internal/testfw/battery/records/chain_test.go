package records_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// chainNode is the model of one node of the chain workload: its user key,
// its labels and its properties at the latest committed state.
type chainNode struct {
	props  map[string]value.PropertyValue
	labels map[string]struct{}
	key    string
	id     uint64
}

// clone returns a deep copy of n's mutable state, the pending state of a
// transaction that may roll back.
func (n *chainNode) clone() *chainNode {
	return &chainNode{props: maps.Clone(n.props), labels: maps.Clone(n.labels), key: n.key, id: n.id}
}

// chainTotal draws the length of an overflow chain — the VE1 value encoding
// without its kind byte — biased to the boundaries of §8.4 (BigValueBytes:
// the longest inline encoding, kind byte included), §10.3 (whole chain pages)
// and §10.5 (the longest packed head).
func chainTotal(r *rand.Rand) int {
	cpb, head := record.ChainPayloadBytes, record.MaxChainHeadBytes
	if r.IntN(3) == 0 {
		return testfw.IntBetween(r, record.BigValueBytes, 3*cpb+head)
	}
	return testfw.Pick(r, []int{
		record.BigValueBytes, record.BigValueBytes + 1,
		head - 1, head, head + 1,
		cpb - 1, cpb, cpb + 1,
		cpb + head, cpb + head + 1,
		2 * cpb, 2*cpb + 1, 3*cpb - 1,
	})
}

// bigValue returns a string or byte array whose chain holds total bytes.
func bigValue(r *rand.Rand, total int) value.PropertyValue {
	b := letters(r, payloadFor(total))
	if r.IntN(2) == 0 {
		return value.BytesValue(b)
	}
	return value.StringValue(string(b))
}

// smallValue returns a value that stays inline in a property block.
func smallValue(r *rand.Rand) value.PropertyValue {
	if r.IntN(2) == 0 {
		return value.Int64Value(r.Int64())
	}
	return value.StringValue(string(letters(r, r.IntN(64))))
}

// newChainNode draws node i: a short or chain-long user key, an inline or
// chained label list, and properties that are inline, out of line, or so many
// that the whole block is chained (PROPS_CHAIN). Node 0 has every chained
// form, so every seed exercises each of them.
func newChainNode(r *rand.Rand, i int) *chainNode {
	n := &chainNode{props: map[string]value.PropertyValue{}, labels: map[string]struct{}{}, key: fmt.Sprintf("n%d", i)}
	all := i == 0
	if all || r.IntN(3) == 0 {
		n.key += "-" + string(letters(r, chainTotal(r)))
	}
	nl := testfw.IntBetween(r, 0, 2)
	if all || r.IntN(4) == 0 {
		nl = record.MaxInlineLabels + testfw.IntBetween(r, 1, 8)
	}
	for j := range nl {
		n.labels[fmt.Sprintf("L%03d", j)] = struct{}{}
	}
	for j := range testfw.IntBetween(r, b2i(all), 3) {
		n.props[fmt.Sprintf("p%d", j)] = bigValue(r, chainTotal(r))
	}
	if all || r.IntN(3) == 0 {
		for j := range testfw.IntBetween(r, 6, 12) { // 6 × ≥ 400 bytes > PropBlockMaxBytes
			n.props[fmt.Sprintf("s%02d", j)] = value.StringValue(string(letters(r, testfw.IntBetween(r, 400, 1000))))
		}
	}
	for j := range testfw.IntBetween(r, 0, 2) {
		n.props[fmt.Sprintf("q%d", j)] = smallValue(r)
	}
	return n
}

// b2i returns 1 for true and 0 for false.
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestChainStoreModel writes a random workload of chain-sized values,
// chained property blocks, chained label lists and long user keys, then runs
// random update transactions — set a value of any size, remove a property,
// add a label — that commit or roll back. After every transaction each
// node's record is read back through record.ChainStore and compared with the
// model: every chain's bytes (ReadChain), its pages (WalkChain: count, first
// page, distinct pages, early stop), the packed-chain bookkeeping
// (AppendChainedBlockChains against AppendBlockChains), the refusal of a read
// under another owner, and the user key through the user-key store, whose
// long keys live in chains too.
func TestChainStoreModel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openMem(t, env)
	x := newTxs(t)

	nodes := make([]*chainNode, testfw.AtLeast(r, 5))
	for i := range nodes {
		n := newChainNode(r, i)
		labels := slices.Sorted(maps.Keys(n.labels))
		props := make([]paged.Property, 0, len(n.props))
		for _, k := range slices.Sorted(maps.Keys(n.props)) {
			props = append(props, paged.Property{Key: k, Value: n.props[k]})
		}
		tx := x.begin(ctx, t, g)
		id, created, err := tx.CreateKeyedNode(ctx, n.key, labels, props)
		if err != nil || !created {
			t.Fatalf("create node %d: created %v, %v", i, created, err)
		}
		x.commit(ctx, t, tx)
		n.id = id
		nodes[i] = n
	}
	v := newChainVerifier(g)
	v.verify(ctx, t, nodes)

	extra := 0
	for round := range testfw.AtLeast(r, 12) {
		i := r.IntN(len(nodes))
		pending := nodes[i].clone()
		tx := x.begin(ctx, t, g)
		for range testfw.IntBetween(r, 1, 3) {
			switch r.IntN(5) {
			case 0, 1:
				k, val := fmt.Sprintf("p%d", r.IntN(5)), bigValue(r, chainTotal(r))
				if err := tx.SetNodeProperty(ctx, pending.id, k, val); err != nil {
					t.Fatalf("round %d: set %s: %v", round, k, err)
				}
				pending.props[k] = val
			case 2:
				k, val := fmt.Sprintf("q%d", r.IntN(3)), smallValue(r)
				if err := tx.SetNodeProperty(ctx, pending.id, k, val); err != nil {
					t.Fatalf("round %d: set %s: %v", round, k, err)
				}
				pending.props[k] = val
			case 3:
				if len(pending.props) == 0 {
					continue
				}
				k := testfw.Pick(r, slices.Sorted(maps.Keys(pending.props)))
				removed, err := tx.RemoveNodeProperty(ctx, pending.id, k)
				if err != nil || !removed {
					t.Fatalf("round %d: remove %s: removed %v, %v", round, k, removed, err)
				}
				delete(pending.props, k)
			default:
				l := fmt.Sprintf("X%03d", extra)
				extra++
				added, err := tx.AddLabel(ctx, pending.id, l)
				if err != nil || !added {
					t.Fatalf("round %d: add label %s: added %v, %v", round, l, added, err)
				}
				pending.labels[l] = struct{}{}
			}
		}
		if r.IntN(5) == 0 {
			x.rollback(ctx, t, tx)
		} else {
			x.commit(ctx, t, tx)
			nodes[i] = pending
		}
		v.verify(ctx, t, nodes)
	}
}

// chainVerifier compares node records with the chain model.
type chainVerifier struct {
	g     *graphT
	buf   *record.NodeBuffer
	names map[uint32]string
}

func newChainVerifier(g *graphT) *chainVerifier {
	return &chainVerifier{g: g, buf: new(record.NodeBuffer), names: map[uint32]string{}}
}

// propName returns the name of property-key token tok.
func (v *chainVerifier) propName(ctx context.Context, t *testing.T, tok uint32) string {
	t.Helper()
	if n, ok := v.names[tok]; ok {
		return n
	}
	n, ok, err := v.g.TokenIDs().PropertyKeyName(ctx, value.PropertyKeyID(tok-1))
	if err != nil || !ok {
		t.Fatalf("property key token %d: found %v, %v", tok, ok, err)
	}
	v.names[tok] = n
	return n
}

// verify checks every node of nodes against its model.
func (v *chainVerifier) verify(ctx context.Context, t *testing.T, nodes []*chainNode) {
	t.Helper()
	tx, err := v.g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(ctx, t, tx)
	for _, n := range nodes {
		key, ok, err := tx.NodeKey(ctx, n.id)
		if err != nil || !ok || key != n.key {
			t.Fatalf("node %d: key of %d bytes (found %v, %v), want %d bytes", n.id, len(key), ok, err, len(n.key))
		}
		id, ok, err := tx.NodeID(ctx, n.key)
		if err != nil || !ok || id != n.id {
			t.Fatalf("key of node %d: id %d (found %v, %v)", n.id, id, ok, err)
		}
		v.verifyNode(ctx, t, n)
	}
}

// verifyNode checks the labels and properties of n's record.
func (v *chainVerifier) verifyNode(ctx context.Context, t *testing.T, n *chainNode) {
	t.Helper()
	body := readBody(ctx, t, v.g, n.id, v.buf)
	if got := body.LabelCount(); got != len(n.labels) {
		t.Fatalf("node %d: %d labels, want %d", n.id, got, len(n.labels))
	}
	lref, lchained := body.LabelChain()
	if lchained != record.NeedsLabelChain(len(n.labels)) {
		t.Fatalf("node %d: label list chained %v with %d labels", n.id, lchained, len(n.labels))
	}
	if lchained {
		b := v.readChain(ctx, t, lref, n.id)
		if len(b) != 4*len(n.labels) {
			t.Fatalf("node %d: label chain of %d bytes, want %d", n.id, len(b), 4*len(n.labels))
		}
		for i := 4; i < len(b); i += 4 {
			if binary.LittleEndian.Uint32(b[i:]) <= binary.LittleEndian.Uint32(b[i-4:]) {
				t.Fatalf("node %d: label chain not strictly ascending at entry %d", n.id, i/4)
			}
		}
	}

	block := body.PropBlock()
	pref, pchained := body.PropsChain()
	if pchained {
		block = v.readChain(ctx, t, pref, n.id)
		want, err := record.AppendBlockChains(block, nil)
		if err != nil {
			t.Fatalf("node %d: chained block: %v", n.id, err)
		}
		got, err := v.g.Components().Chains.AppendChainedBlockChains(ctx, pref, n.id, nil)
		if err != nil {
			t.Fatalf("node %d: AppendChainedBlockChains: %v", n.id, err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("node %d: AppendChainedBlockChains %v, AppendBlockChains of the read block %v", n.id, got, want)
		}
	}
	if record.NeedsBlockChain(len(block)) != pchained {
		t.Fatalf("node %d: property block of %d bytes chained %v", n.id, len(block), pchained)
	}
	seen := 0
	it := record.NewPropIter(block)
	for it.Next() {
		e := it.Entry()
		name := v.propName(ctx, t, e.Key)
		want, ok := n.props[name]
		if !ok {
			t.Fatalf("node %d: property %q not in the model", n.id, name)
		}
		seen++
		wantEnc, err := record.AppendValue(nil, want)
		if err != nil {
			t.Fatal(err)
		}
		if e.OutOfLine != (len(wantEnc) > record.BigValueBytes) {
			t.Fatalf("node %d: property %q of %d encoded bytes out of line %v", n.id, name, len(wantEnc), e.OutOfLine)
		}
		if e.OutOfLine {
			if e.Chain.Total != uint64(len(wantEnc)-1) {
				t.Fatalf("node %d: property %q chain of %d bytes, want %d", n.id, name, e.Chain.Total, len(wantEnc)-1)
			}
			if raw := v.readChain(ctx, t, e.Chain, n.id); !bytes.Equal(raw, wantEnc[1:]) {
				t.Fatalf("node %d: property %q chain bytes differ from the value encoding", n.id, name)
			}
		}
		got, err := e.Value(ctx, n.id, v.g.Components().Chains)
		if err != nil {
			t.Fatalf("node %d: property %q value: %v", n.id, name, err)
		}
		gotEnc, err := record.AppendValue(nil, got)
		if err != nil || !bytes.Equal(gotEnc, wantEnc) {
			t.Fatalf("node %d: property %q value differs from the model (%v)", n.id, name, err)
		}
	}
	if err := it.Err(); err != nil {
		t.Fatalf("node %d: property block: %v", n.id, err)
	}
	if seen != len(n.props) {
		t.Fatalf("node %d: %d properties, want %d", n.id, seen, len(n.props))
	}
}

// readChain reads chain ref of owner, checks its length and its pages
// (checkWalk), and checks that a read under another owner is refused.
func (v *chainVerifier) readChain(ctx context.Context, t *testing.T, ref record.ChainRef, owner uint64) []byte {
	t.Helper()
	cs := v.g.Components().Chains
	b, err := cs.ReadChain(ctx, ref, owner, nil)
	if err != nil {
		t.Fatalf("ReadChain %+v of owner %d: %v", ref, owner, err)
	}
	if uint64(len(b)) != ref.Total {
		t.Fatalf("ReadChain %+v: %d bytes", ref, len(b))
	}
	if _, err := cs.ReadChain(ctx, ref, owner^1, nil); !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("ReadChain %+v under owner %d instead of %d: %v, want pagefile.ErrCorrupt", ref, owner^1, owner, err)
	}
	checkWalk(ctx, t, cs, ref, owner)
	return b
}

// checkWalk walks chain ref and checks its pages: as many as the chain's
// whole pages (a packed chain's head run is not yielded), the first one named
// by an unpacked reference, every page distinct and not page 0, and an early
// stop after the first page.
func checkWalk(ctx context.Context, t *testing.T, cs *record.ChainStore, ref record.ChainRef, owner uint64) {
	t.Helper()
	var pages []uint64
	if err := cs.WalkChain(ctx, ref, owner, func(p uint64) bool {
		pages = append(pages, p)
		return true
	}); err != nil {
		t.Fatalf("WalkChain %+v: %v", ref, err)
	}
	want := record.ChainPages(ref.Total)
	if ref.Packed() {
		head, ok := record.PackedHeadBytes(ref.Total)
		if !ok {
			t.Fatalf("packed chain %+v: total cannot be packed", ref)
		}
		want = (ref.Total - uint64(head)) / record.ChainPayloadBytes
	}
	if uint64(len(pages)) != want {
		t.Fatalf("WalkChain %+v (packed %v): %d pages, want %d", ref, ref.Packed(), len(pages), want)
	}
	if !ref.Packed() && pages[0] != ref.Page() {
		t.Fatalf("WalkChain %+v: first page %d, reference names %d", ref, pages[0], ref.Page())
	}
	sorted := slices.Sorted(slices.Values(pages))
	if len(sorted) > 0 && sorted[0] == 0 {
		t.Fatalf("WalkChain %+v: page 0 yielded", ref)
	}
	if len(slices.Compact(sorted)) != len(pages) {
		t.Fatalf("WalkChain %+v: a page yielded twice: %v", ref, pages)
	}
	if want == 0 {
		return
	}
	calls := 0
	if err := cs.WalkChain(ctx, ref, owner, func(uint64) bool {
		calls++
		return false
	}); err != nil || calls != 1 {
		t.Fatalf("WalkChain %+v stopped after the first page: %d calls, %v", ref, calls, err)
	}
}

// chainDamage is one way to damage a chain page of a stopped store. first
// reports whether it applies to the first page only; it returns a
// description.
type chainDamage struct {
	name  string
	first bool
	apply func(r *rand.Rand, p *[pagefile.PageSize]byte, pageNo uint64, last bool, seed pagefile.Seed) string
}

// chainDamages are the damages TestChainCorruptionDetected applies. Every one
// but bitflip recomputes the page CRC, so only record.ChainStore's own page
// checks (§10.3: type, owner, hole, totalBytes, links) can detect it.
var chainDamages = []chainDamage{
	{name: "bitflip", apply: func(r *rand.Rand, p *[pagefile.PageSize]byte, _ uint64, _ bool, _ pagefile.Seed) string {
		return flipBit(r, p)
	}},
	{name: "owner", apply: func(r *rand.Rand, p *[pagefile.PageSize]byte, pageNo uint64, _ bool, seed pagefile.Seed) string {
		bit := r.IntN(40)
		editHeader(p, func(h *pagefile.PageHeader) { h.Owner ^= 1 << bit })
		pagefile.SetCRC(p, pageNo, pagefile.FileKindProps, seed)
		return fmt.Sprintf("owner bit %d flipped", bit)
	}},
	{name: "type", apply: func(r *rand.Rand, p *[pagefile.PageSize]byte, pageNo uint64, _ bool, seed pagefile.Seed) string {
		typ := testfw.Pick(r, []pagefile.PageType{pagefile.PageTypeDynamic, pagefile.PageTypeBTreeLeaf, pagefile.PageTypeUndo})
		editHeader(p, func(h *pagefile.PageHeader) { h.Type = typ })
		pagefile.SetCRC(p, pageNo, pagefile.FileKindProps, seed)
		return fmt.Sprintf("page type %d", typ)
	}},
	{name: "hole", apply: func(r *rand.Rand, p *[pagefile.PageSize]byte, pageNo uint64, _ bool, seed pagefile.Seed) string {
		d := uint16(8 * testfw.IntBetween(r, 1, 4))
		editHeader(p, func(h *pagefile.PageHeader) {
			if h.Lower > record.ChainHeaderBytes+d {
				h.Lower -= d
			} else {
				h.Lower += d
			}
		})
		pagefile.SetCRC(p, pageNo, pagefile.FileKindProps, seed)
		return fmt.Sprintf("lower moved by %d", d)
	}},
	{name: "total", first: true, apply: func(r *rand.Rand, p *[pagefile.PageSize]byte, pageNo uint64, _ bool, seed pagefile.Seed) string {
		const totalOff = 40 // §10.3: totalBytes, first page only
		d := uint64(testfw.IntBetween(r, 1, 1<<20))
		binary.LittleEndian.PutUint64(p[totalOff:], binary.LittleEndian.Uint64(p[totalOff:])+d)
		pagefile.SetCRC(p, pageNo, pagefile.FileKindProps, seed)
		return fmt.Sprintf("totalBytes + %d", d)
	}},
	{name: "link", apply: func(r *rand.Rand, p *[pagefile.PageSize]byte, pageNo uint64, last bool, seed pagefile.Seed) string {
		const nextOff = 32 // §10.3: nextPage, 0 on the last page
		var next uint64
		switch {
		case last:
			next = pageNo // a cycle back onto itself
		case r.IntN(2) == 0:
			next = 0
		default:
			next = 1 << 40 // beyond the file
		}
		binary.LittleEndian.PutUint64(p[nextOff:], next)
		pagefile.SetCRC(p, pageNo, pagefile.FileKindProps, seed)
		return fmt.Sprintf("nextPage = %d", next)
	}},
}

// TestChainCorruptionDetected writes a whole-page chain of 2 to 4 pages in a
// durable store, closes it, and for every damage of chainDamages corrupts one
// chain page on disk, reopens the store and requires ReadChain and WalkChain
// to fail with pagefile.ErrCorrupt. The intact file is restored between damages.
func TestChainCorruptionDetected(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	d := newDurable(t, env)

	npages := testfw.IntBetween(r, 2, 4)
	total := npages * record.ChainPayloadBytes // a multiple of the payload: never packed
	blob := value.BytesValue(letters(r, payloadFor(total)))
	o := d.open(t, false)
	g := o.Paged()
	x := newTxs(t)
	tx := x.begin(ctx, t, g)
	id, _, err := tx.CreateKeyedNode(ctx, "c", nil, []paged.Property{{Key: "blob", Value: blob}})
	if err != nil {
		t.Fatal(err)
	}
	x.commit(ctx, t, tx)
	ref := blobChain(ctx, t, g, id)
	if ref.Packed() || ref.Total != uint64(total) || record.ChainPages(ref.Total) != uint64(npages) {
		t.Fatalf("chain %+v: want an unpacked chain of %d bytes on %d pages", ref, total, npages)
	}
	var pages []uint64
	if err := g.Components().Chains.WalkChain(ctx, ref, id, func(p uint64) bool {
		pages = append(pages, p)
		return true
	}); err != nil || len(pages) != npages {
		t.Fatalf("WalkChain: %d pages, %v", len(pages), err)
	}
	closeDurable(t, o, false)

	path := pagePath(d.dir, pagefile.FileKindProps)
	seed := pagefile.SeedOf(binary.LittleEndian.Uint64(readPage(t, path, 0)[48:])) // the store id of page 0
	for _, dmg := range chainDamages {
		t.Run(dmg.name, func(t *testing.T) {
			i := r.IntN(npages)
			if dmg.first {
				i = 0
			}
			pageNo := pages[i]
			orig := readPage(t, path, pageNo)
			bad := *orig
			what := dmg.apply(r, &bad, pageNo, i == npages-1, seed)
			env.AddNote(fmt.Sprintf("damage %s on chain page %d of %d (page %d): %s", dmg.name, i, npages, pageNo, what))
			writePage(t, path, pageNo, &bad)
			defer writePage(t, path, pageNo, orig)

			o := d.open(t, true)
			defer closeDurable(t, o, true)
			g := o.Paged()
			cs := g.Components().Chains
			if _, err := cs.ReadChain(ctx, ref, id, nil); !errors.Is(err, pagefile.ErrCorrupt) {
				t.Errorf("ReadChain after %s: %v, want pagefile.ErrCorrupt", what, err)
			}
			if err := cs.WalkChain(ctx, ref, id, func(uint64) bool { return true }); !errors.Is(err, pagefile.ErrCorrupt) {
				t.Errorf("WalkChain after %s: %v, want pagefile.ErrCorrupt", what, err)
			}
		})
	}

	o = d.open(t, false)
	if got := blobChain(ctx, t, o.Paged(), id); got != ref {
		t.Fatalf("restored store: chain %+v, want %+v", got, ref)
	}
	b, err := o.Paged().Components().Chains.ReadChain(ctx, ref, id, nil)
	want, _ := record.AppendValue(nil, blob)
	if err != nil || !bytes.Equal(b, want[1:]) {
		t.Fatalf("restored store: chain read %d bytes, %v", len(b), err)
	}
}

// blobChain returns the chain reference of node id's out-of-line property
// "blob".
func blobChain(ctx context.Context, t *testing.T, g *graphT, id uint64) record.ChainRef {
	t.Helper()
	tok, ok, err := g.TokenIDs().PropertyKey(ctx, "blob")
	if err != nil || !ok {
		t.Fatalf("property key blob: %v, %v", ok, err)
	}
	body := readBody(ctx, t, g, id, new(record.NodeBuffer))
	if _, chained := body.PropsChain(); chained {
		t.Fatal("node c: property block chained")
	}
	e, found, err := record.FindProp(body.PropBlock(), uint32(tok)+1)
	if err != nil || !found || !e.OutOfLine {
		t.Fatalf("node c: blob entry found %v out of line %v, %v", found, e.OutOfLine, err)
	}
	return e.Chain
}
