package pagerecord_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// u64 draws a uint64 biased to its extremes.
func u64(r *rand.Rand) uint64 { return randgen.Uint64(r, 0, ^uint64(0)) }

// TestPageHeaderRoundTrip round-trips the §4.1 common header through its
// byte and word forms, and checks Validate on headers valid and invalid for
// their position.
func TestPageHeaderRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var b [pagefile.PageHeaderBytes]byte
	for range testfw.AtLeast(r, 500) {
		h := pagefile.PageHeader{
			LSN: u64(r), Owner: u64(r), CRC: r.Uint32(), Flags: uint16(r.Uint32()), Lower: uint16(r.Uint32()), Upper: uint16(r.Uint32()),
			ItemCount: uint16(r.Uint32()), Reserved: uint16(r.Uint32()), Type: pagefile.PageType(r.Uint32()), FormatVersion: uint8(r.Uint32()),
		}
		if err := pagefile.EncodeHeader(h, b[:]); err != nil {
			t.Fatalf("EncodeHeader(%+v): %v", h, err)
		}
		got, err := pagefile.DecodeHeader(b[:])
		if err != nil || got != h {
			t.Fatalf("DecodeHeader: %+v %v, want %+v", got, err, h)
		}
		w := h.Words()
		for i := range w {
			if w[i] != binary.LittleEndian.Uint64(b[8*i:]) {
				t.Fatalf("Words()[%d] = %#x, bytes say %#x", i, w[i], binary.LittleEndian.Uint64(b[8*i:]))
			}
		}
		if pagefile.HeaderFromWords(w) != h {
			t.Fatalf("HeaderFromWords(Words()) != h for %+v", h)
		}
	}
	if _, err := pagefile.DecodeHeader(b[:pagefile.PageHeaderBytes-1]); err == nil {
		t.Fatalf("DecodeHeader of 31 bytes succeeded")
	}
	for range testfw.AtLeast(r, 50) {
		k := testfw.Pick(r, []pagefile.FileKind{pagefile.FileKindNodes, pagefile.FileKindRels})
		typ := pagefile.PageTypeNodeRecords
		if k == pagefile.FileKindRels {
			typ = pagefile.PageTypeRelRecords
		}
		page := randgen.Uint64(r, 2, 1<<48-1)
		ok := pagefile.PageHeader{LSN: u64(r), Type: typ, FormatVersion: pagefile.PageFormatVersion}
		if err := ok.Validate(k, page); err != nil {
			t.Fatalf("Validate of a %s header at page %d of %s: %v", typ, page, k, err)
		}
		bad := []pagefile.PageHeader{ok, ok, ok, ok, ok}
		bad[0].FormatVersion = pagefile.PageFormatVersion + 1
		bad[1].Flags = 1
		bad[2].Reserved = 1
		bad[3].Type = pagefile.PageTypeMeta
		bad[4].Lower, bad[4].Upper = 40, 37
		for i, h := range bad {
			var ce *pagefile.CorruptError
			if err := h.Validate(k, page); !errors.Is(err, pagefile.ErrCorrupt) || !errors.As(err, &ce) {
				t.Fatalf("Validate of invalid header %d (%+v) at page %d of %s: %v, want a *pagefile.CorruptError", i, h, page, k, err)
			}
		}
	}
}

// drawWeight draws a valid §9.2 weight encoding.
func drawWeight(r *rand.Rand) pagefile.WeightEncoding {
	switch r.IntN(3) {
	case 0:
		return pagefile.WeightEncoding{Kind: pagefile.WeightNone}
	case 1:
		w := uint8(1 + r.IntN(16))
		return pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: w, Copy: w <= 8 && r.IntN(2) == 0}
	default:
		return pagefile.WeightEncoding{Kind: pagefile.WeightCodec}
	}
}

// TestFileHeaderAndMeta round-trips the §5.1 file header and the §5.2 meta
// page, and checks their refusals.
func TestFileHeaderAndMeta(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var page [pagefile.PageSize]byte
	for range testfw.AtLeast(r, 100) {
		fks := pagefile.FileKinds()
		k := testfw.Pick(r, fks[:])
		h := pagefile.FileHeader{Kind: k, StoreID: randgen.Uint64(r, 1, ^uint64(0)), CreatedUnixNano: randgen.Int64(r, -1<<63, 1<<63-1),
			Weight: drawWeight(r), Codecs: pagefile.CodecNames{Key: strings.Repeat("k", r.IntN(pagefile.MaxCodecNameBytes+1)), Weight: strings.Repeat("é", r.IntN(pagefile.MaxCodecNameBytes/2+1))}}
		if !h.Weight.Valid() {
			t.Fatalf("drawn weight encoding %+v is not Valid", h.Weight)
		}
		if err := pagefile.EncodeFileHeader(h, &page); err != nil {
			t.Fatalf("EncodeFileHeader(%+v): %v", h, err)
		}
		got, err := pagefile.DecodeFileHeader(&page, k)
		if err != nil || got != h {
			t.Fatalf("DecodeFileHeader: %+v %v, want %+v", got, err, h)
		}
		other := pagefile.FileKinds()[(int(k))%6]
		if _, err := pagefile.DecodeFileHeader(&page, other); err == nil {
			t.Fatalf("page 0 of %s decoded as page 0 of %s", k, other)
		}
		bad := h
		bad.StoreID = 0
		if err := pagefile.EncodeFileHeader(bad, &page); err == nil {
			t.Fatalf("EncodeFileHeader accepted store id 0")
		}
		bad = h
		bad.Weight = pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 17}
		if err := pagefile.EncodeFileHeader(bad, &page); err == nil {
			t.Fatalf("EncodeFileHeader accepted a 17-byte fixed weight")
		}

		if err := pagefile.EncodeEmptyMeta(&page, k, 0); err != nil {
			t.Fatalf("EncodeEmptyMeta(%s): %v", k, err)
		}
		m, err := pagefile.DecodeMeta(&page, k, 0)
		var want pagefile.MetaPage
		if k.HasSpaceMap() {
			want.Slots[pagefile.MetaSlotMapGroups] = 1
		}
		if err != nil || m != want {
			t.Fatalf("DecodeMeta of an empty meta page: %+v %v", m, err)
		}
		for range 1 + r.IntN(8) {
			s := r.IntN(pagefile.MetaSlots)
			w, ok := pagefile.MetaSlotWord(s)
			if !ok {
				t.Fatalf("MetaSlotWord(%d) not ok", s)
			}
			want.Slots[s] = u64(r)
			binary.LittleEndian.PutUint64(page[8*w:], want.Slots[s])
		}
		pagefile.SetCRC(&page, pagefile.MetaPageNo, k, 0)
		if m, err := pagefile.DecodeMeta(&page, k, 0); err != nil || m != want {
			t.Fatalf("DecodeMeta after slot stores: %+v %v, want %+v", m, err, want)
		}
		if _, ok := pagefile.MetaSlotWord(pagefile.MetaSlots); ok {
			t.Fatalf("MetaSlotWord(%d) is ok", pagefile.MetaSlots)
		}
		page[40] = 1 // bytes 32-63 are reserved zero (§5.2)
		pagefile.SetCRC(&page, pagefile.MetaPageNo, k, 0)
		if _, err := pagefile.DecodeMeta(&page, k, 0); !errors.Is(err, pagefile.ErrCorrupt) {
			t.Fatalf("DecodeMeta of a meta page with a reserved byte set: %v, want pagefile.ErrCorrupt", err)
		}
	}
}

// drawHeader draws a valid in-use record header.
func drawHeader(r *rand.Rand) record.Header {
	h := record.Header{Flags: record.FlagInUse, CID: r.Uint32(), Epoch: uint32(randgen.Uint64(r, 0, record.MaxEpoch))}
	for _, f := range []record.Flags{record.FlagDeleted, record.FlagInserted, record.FlagHasDense} {
		if r.IntN(3) == 0 {
			h.Flags |= f
		}
	}
	switch r.IntN(3) {
	case 0:
		h.Stamp = randgen.Uint64(r, 0, mvcc.TxIDBase-1)
	case 1:
		h.Stamp = mvcc.MakeTxID(r.IntN(4096), randgen.Uint64(r, 1, mvcc.MaxTxSeq), 0)
	default:
		h.Stamp = randgen.Uint64(r, 1, mvcc.TxIDBase-1)
	}
	if r.IntN(2) == 0 {
		h.UndoPtr = undo.MakePtr(randgen.Uint64(r, 1, 1<<48-1), uint16(undo.PageHeaderBytes+8*r.IntN((pagefile.PageSize-undo.PageHeaderBytes)/8)))
	}
	return h
}

// TestRecordHeader round-trips the §7.1 record header and requires Validate
// to refuse each invalid field value.
func TestRecordHeader(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 500) {
		h := drawHeader(r)
		if err := h.Validate(); err != nil {
			t.Fatalf("Validate(%+v): %v", h, err)
		}
		w := h.Words()
		if got := record.HeaderFromWords(w); got != h {
			t.Fatalf("HeaderFromWords(Words()) = %+v, want %+v", got, h)
		}
		if w[2] != uint64(h.CID)|uint64(h.Flags)<<32|uint64(h.Epoch)<<40 {
			t.Fatalf("word 2 = %#x does not follow §7.1 (cid, flags, epoch)", w[2])
		}
		free := record.Header{Epoch: h.Epoch}
		if err := free.Validate(); err != nil || free.InUse() {
			t.Fatalf("a free slot with epoch %d: Validate %v, InUse %v", h.Epoch, err, free.InUse())
		}
		bad := map[string]record.Header{}
		x := h
		x.Flags |= 1 << (5 + r.IntN(3))
		bad["reserved flag bit"] = x
		x = h
		x.Epoch = record.MaxEpoch + 1 + uint32(r.IntN(1000))
		bad["epoch above 24 bits"] = x
		x = h
		x.Stamp = mvcc.AbortedTS
		bad["AbortedTS stamp"] = x
		x = h
		x.UndoPtr = undo.MakePtr(5, uint16(undo.PageHeaderBytes+1+r.IntN(7)))
		bad["misaligned undo pointer"] = x
		x = h
		x.UndoPtr = undo.MakePtr(5, uint16(8*r.IntN(undo.PageHeaderBytes/8)))
		bad["undo pointer inside the undo page header"] = x
		x = record.Header{Epoch: h.Epoch, Stamp: randgen.Uint64(r, 1, ^uint64(0))}
		bad["free slot with a stamp"] = x
		x = record.Header{Epoch: h.Epoch, Flags: record.FlagDeleted}
		bad["free slot with flags"] = x
		for what, b := range bad {
			if err := b.Validate(); !errors.Is(err, record.ErrCorrupt) {
				t.Fatalf("Validate of a header with %s (%+v): %v, want record.ErrCorrupt", what, b, err)
			}
		}
	}
}

// TestTxIDAndEpoch checks the §7.3 txid layout and the §7.5 epoch rule.
func TestTxIDAndEpoch(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 500) {
		stream := r.IntN(4096)
		seq := randgen.Uint64(r, 1, mvcc.MaxTxSeq)
		flags := testfw.Pick(r, []uint64{0, mvcc.ImplicitTxBit, mvcc.BoundedTxBit})
		id := mvcc.MakeTxID(stream, seq, flags)
		if id&mvcc.TxIDBase == 0 || id == mvcc.AbortedTS {
			t.Fatalf("MakeTxID(%d, %d, %#x) = %#x lacks bit 63 or is AbortedTS", stream, seq, flags, id)
		}
		if mvcc.TxIDStream(id) != stream || mvcc.TxIDSeq(id) != seq {
			t.Fatalf("txid %#x: stream %d seq %d, want %d %d", id, mvcc.TxIDStream(id), mvcc.TxIDSeq(id), stream, seq)
		}
		if id>>49&0xFFF != uint64(stream) || id&mvcc.MaxTxSeq != seq {
			t.Fatalf("txid %#x does not place stream in bits 60-49 and seq in bits 48-0", id)
		}
		if mvcc.IsImplicitTx(id) != (flags == mvcc.ImplicitTxBit) || mvcc.IsBoundedTx(id) != (flags == mvcc.BoundedTxBit) {
			t.Fatalf("txid %#x flags %#x: implicit %v bounded %v", id, flags, mvcc.IsImplicitTx(id), mvcc.IsBoundedTx(id))
		}
		e := uint32(randgen.Uint64(r, 0, record.MaxEpoch))
		want := e + 1
		if e == record.MaxEpoch {
			want = 0
		}
		if record.NextEpoch(e) != want {
			t.Fatalf("NextEpoch(%d) = %d, want %d", e, record.NextEpoch(e), want)
		}
	}
}

// adjKey names one adjacency entry of the model.
type adjKey struct {
	t        uint32
	d        record.Dir
	nbr, rel uint64
}

// buildAdj inserts random entries into an empty block and returns it with
// its model.
func buildAdj(t *testing.T, r *rand.Rand, owner uint64, entryBytes int, types []uint32) (record.AdjBlock, map[adjKey]uint64) {
	t.Helper()
	m := map[adjKey]uint64{}
	a := record.EmptyAdjBlock(entryBytes)
	bufs := [2][]byte{nil, nil}
	cur := 0 // the buffer a does not alias
	for range 1 + r.IntN(24) {
		d := record.Dir(r.IntN(3))
		e := record.AdjEntry{Nbr: randgen.Uint64(r, 1, record.MaxNodeID), RelID: randgen.Uint64(r, 1, record.MaxRelID)}
		if d == record.DirLoop {
			e.Nbr = owner
		}
		if entryBytes == 24 {
			e.Weight = u64(r)
		}
		ty := testfw.Pick(r, types)
		nb, err := record.InsertAdjEntry(bufs[cur], a, owner, ty, d, e)
		switch {
		case errors.Is(err, record.ErrGroupFull), errors.Is(err, record.ErrDuplicateEntry):
			continue
		case err != nil:
			t.Fatalf("InsertAdjEntry(type %d, dir %d, %+v): %v", ty, d, e, err)
		}
		bufs[cur] = nb.Bytes()
		a, cur = nb, 1-cur
		m[adjKey{ty, d, e.Nbr, e.RelID}] = e.Weight
	}
	return a, m
}

// checkAdj requires a to hold exactly the model, each segment ascending.
func checkAdj(t *testing.T, a record.AdjBlock, m map[adjKey]uint64, owner uint64) {
	t.Helper()
	pa, err := record.ParseAdjBlock(a.Bytes(), a.GroupCount(), a.EntryBytes(), owner)
	if err != nil {
		t.Fatalf("ParseAdjBlock of a built block: %v", err)
	}
	n := 0
	var lastType uint32
	first := true
	for g := range pa.Groups() {
		if !first && g.Type() <= lastType {
			t.Fatalf("group types not strictly ascending: %d after %d", g.Type(), lastType)
		}
		first, lastType = false, g.Type()
		for _, d := range []record.Dir{record.DirOut, record.DirLoop, record.DirIn} {
			for i := range g.Len(d) {
				e := g.Entry(d, i)
				if i > 0 {
					p := g.Entry(d, i-1)
					if p.Nbr > e.Nbr || (p.Nbr == e.Nbr && p.RelID >= e.RelID) {
						t.Fatalf("segment %d of type %d not ascending at %d", d, g.Type(), i)
					}
				}
				w, ok := m[adjKey{g.Type(), d, e.Nbr, e.RelID}]
				if !ok || w != e.Weight {
					t.Fatalf("entry (type %d dir %d nbr %d rel %d weight %d) not in the model (present %v, weight %d)", g.Type(), d, e.Nbr, e.RelID, e.Weight, ok, w)
				}
				n++
			}
		}
	}
	if n != len(m) {
		t.Fatalf("block holds %d entries, model %d", n, len(m))
	}
}

// TestAdjacencyBlock round-trips §8.5 inline adjacency blocks against a model,
// with removals.
func TestAdjacencyBlock(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 100) {
		owner := randgen.Uint64(r, 1, record.MaxNodeID)
		entryBytes := testfw.Pick(r, []int{16, 24})
		a, m := buildAdj(t, r, owner, entryBytes, []uint32{1 + r.Uint32N(5), 7, 1000 + r.Uint32N(10)})
		checkAdj(t, a, m, owner)
		var buf []byte
		for k := range m {
			if r.IntN(2) == 0 {
				continue
			}
			nb, ok, err := record.RemoveAdjEntry(buf, a, k.t, k.d, k.nbr, k.rel)
			if err != nil || !ok {
				t.Fatalf("RemoveAdjEntry(%+v): ok %v err %v", k, ok, err)
			}
			buf = slices.Clone(nb.Bytes())
			a, err = record.ParseAdjBlock(buf, nb.GroupCount(), entryBytes, owner)
			if err != nil {
				t.Fatalf("ParseAdjBlock after a removal: %v", err)
			}
			buf = nil
			delete(m, k)
		}
		checkAdj(t, a, m, owner)
		if len(a.Bytes()) > 0 {
			if _, err := record.ParseAdjBlock(a.Bytes()[:len(a.Bytes())-1], a.GroupCount(), entryBytes, owner); !errors.Is(err, record.ErrCorrupt) {
				t.Fatalf("ParseAdjBlock of a block one byte short: %v, want record.ErrCorrupt", err)
			}
		}
	}
}

// drawProps draws a small, sorted property list that stays inline.
func drawProps(r *rand.Rand) []record.Prop {
	n := r.IntN(5)
	ps := make([]record.Prop, 0, n)
	key := uint32(0)
	for range n {
		key += 1 + r.Uint32N(50)
		ps = append(ps, record.Prop{Key: key, Value: randgen.PropertyValue(r, randgen.Kinds(), 48)})
	}
	return ps
}

// runRef is a well-formed dynamic-run reference (§10.1: 64 + 64·unit) into a page
// that may hold runs, so not a fixed page of the file (§5.3).
func runRef(r *rand.Rand) record.PagePtr {
	page := randgen.Uint64(r, 3, 1<<40)
	for pagefile.IsReservedPage(pagefile.FileKindProps, page) {
		page = randgen.Uint64(r, 3, 1<<40)
	}
	p, ok := record.MakePagePtr(page, uint16(64+64*r.IntN(record.DynUnitsPerPage)))
	if !ok {
		panic("runRef: invalid PagePtr")
	}
	return p
}

// TestNodeSlotAndBody round-trips §8.2 node slots with §8.3 bodies (labels,
// dense types, property block, inline adjacency), inline and in a run.
func TestNodeSlotAndBody(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := context.Background()
	for range testfw.AtLeast(r, 200) {
		owner := randgen.Uint64(r, 1, record.MaxNodeID)
		entryBytes := testfw.Pick(r, []int{16, 24})
		spec := record.NodeBodySpec{}
		l := uint32(0)
		for range r.IntN(min(8, record.MaxInlineLabels) + 1) {
			l += 1 + r.Uint32N(1000)
			spec.Labels = append(spec.Labels, l)
		}
		dt := uint32(100)
		for range r.IntN(3) {
			dt += 1 + r.Uint32N(20)
			spec.DenseTypes = append(spec.DenseTypes, dt)
		}
		props := drawProps(r)
		pb, err := record.EncodeProps(ctx, nil, props, nil)
		if err != nil {
			t.Fatalf("EncodeProps: %v", err)
		}
		spec.Props = pb
		var m map[adjKey]uint64
		spec.Adjacency, m = buildAdj(t, r, owner, entryBytes, []uint32{1, 2 + r.Uint32N(3), 50})
		body, desc, err := record.AppendNodeBody(nil, &spec)
		if err != nil {
			t.Fatalf("AppendNodeBody: %v", err)
		}
		if int(desc.BodyBytes) != len(body) || int(desc.LabelCount) != len(spec.Labels) {
			t.Fatalf("descriptor %+v for a %d-byte body with %d labels", desc, len(body), len(spec.Labels))
		}
		h := drawHeader(r)
		var dyn record.PagePtr
		var w [record.NodeSlotWords]uint64
		if len(body) > record.NodeInlineBodyBytes || r.IntN(4) == 0 {
			h.Flags |= record.FlagHasDyn
			dyn = runRef(r)
			err = record.EncodeNodeSlot(&w, h, desc, nil, dyn)
		} else {
			err = record.EncodeNodeSlot(&w, h, desc, body, 0)
		}
		if err != nil {
			t.Fatalf("EncodeNodeSlot(%+v, %+v, %d bytes): %v", h, desc, len(body), err)
		}
		s, err := record.DecodeNodeSlot(&w)
		if err != nil || s.Header != h || s.Desc != desc || s.DynRef != dyn {
			t.Fatalf("DecodeNodeSlot: %+v %v, want header %+v desc %+v dyn %#x", s, err, h, desc, dyn)
		}
		var slot [record.NodeSlotBytes]byte
		for i, x := range w {
			binary.LittleEndian.PutUint64(slot[8*i:], x)
		}
		if dyn == 0 && !bytes.Equal(slot[32:32+len(body)], body) {
			t.Fatalf("inline body is not at slot bytes [32, 32+%d) (§8.2)", len(body))
		}
		if dyn != 0 && binary.LittleEndian.Uint64(slot[32:40]) != uint64(dyn) {
			t.Fatalf("dynRef is not at slot bytes [32, 40) (§8.2)")
		}
		nb, err := record.ParseNodeBody(desc, body, entryBytes, owner)
		if err != nil {
			t.Fatalf("ParseNodeBody: %v", err)
		}
		if got := nb.AppendLabels(nil); !slices.Equal(got, spec.Labels) && (len(got) != 0 || len(spec.Labels) != 0) {
			t.Fatalf("labels %v, want %v", got, spec.Labels)
		}
		for i, d := range spec.DenseTypes {
			if nb.DenseType(i) != d || !nb.IsDenseType(d) {
				t.Fatalf("dense type %d = %d, want %d", i, nb.DenseType(i), d)
			}
		}
		if nb.DenseTypeCount() != len(spec.DenseTypes) {
			t.Fatalf("dense type count %d, want %d", nb.DenseTypeCount(), len(spec.DenseTypes))
		}
		gotProps, err := record.DecodeProps(ctx, nb.PropBlock(), owner, nil, nil)
		if err != nil {
			t.Fatalf("DecodeProps: %v", err)
		}
		re, err := record.EncodeProps(ctx, nil, gotProps, nil)
		if err != nil || !bytes.Equal(re, pb) {
			t.Fatalf("property block does not round-trip (%d props, err %v)", len(props), err)
		}
		checkAdj(t, nb.Adjacency(), m, owner)
	}
}

// fixedCodec encodes a uint64 weight in exactly w bytes and declares it.
type fixedCodec struct{ w, enc int }

func (c fixedCodec) Encode(buf []byte, v uint64) ([]byte, error) {
	var b [16]byte
	binary.LittleEndian.PutUint64(b[:], v)
	return append(buf, b[:c.enc]...), nil
}

func (c fixedCodec) FixedWidth() int { return c.w }

// varCodec encodes a uint64 weight as a uvarint (a codec encoding).
type varCodec struct{}

func (varCodec) Encode(buf []byte, v uint64) ([]byte, error) {
	return binary.AppendUvarint(buf, v), nil
}

// TestWeightEncodings checks record.DetectWeightEncoding against §9.2 and
// record.EntryBytesFor.
func TestWeightEncodings(t *testing.T) {
	testfw.Begin(t)
	if we, err := record.DetectWeightEncoding[uint64](nil, record.WeightCopyDefault); err != nil || we != (pagefile.WeightEncoding{Kind: pagefile.WeightNone}) {
		t.Fatalf("nil codec: %+v %v, want none", we, err)
	}
	for w := 1; w <= 16; w++ {
		for _, mode := range []record.WeightCopy{record.WeightCopyDefault, record.WeightCopyOn, record.WeightCopyOff} {
			we, err := record.DetectWeightEncoding[uint64](fixedCodec{w, w}, mode)
			if mode == record.WeightCopyOn && w > 8 {
				if !errors.Is(err, record.ErrWeightEncoding) {
					t.Fatalf("width %d, copy on: %v, want record.ErrWeightEncoding", w, err)
				}
				continue
			}
			wantCopy := w <= 8 && mode != record.WeightCopyOff
			if err != nil || we.Kind != pagefile.WeightFixed || int(we.Width) != w || we.Copy != wantCopy || !we.Valid() {
				t.Fatalf("width %d mode %d: %+v %v, want fixed(%d) copy %v", w, mode, we, err, w, wantCopy)
			}
			if want := 16 + 8*btoi(wantCopy); record.EntryBytesFor(we) != want {
				t.Fatalf("EntryBytesFor(%+v) = %d, want %d", we, record.EntryBytesFor(we), want)
			}
		}
		if _, err := record.DetectWeightEncoding[uint64](fixedCodec{w, w%16 + 1}, record.WeightCopyDefault); !errors.Is(err, record.ErrWeightEncoding) {
			t.Fatalf("a codec declaring width %d but encoding %d bytes: %v, want record.ErrWeightEncoding", w, w%16+1, err)
		}
	}
	we, err := record.DetectWeightEncoding[uint64](varCodec{}, record.WeightCopyDefault)
	if err != nil || we.Kind != pagefile.WeightCodec || we.Copy || record.EntryBytesFor(we) != 16 {
		t.Fatalf("varint codec: %+v %v, want codec without copy", we, err)
	}
	if _, err := record.DetectWeightEncoding[uint64](varCodec{}, record.WeightCopyOn); !errors.Is(err, record.ErrWeightEncoding) {
		t.Fatalf("varint codec with copy on: %v, want record.ErrWeightEncoding", err)
	}
	for _, bad := range []pagefile.WeightEncoding{{Kind: pagefile.WeightFixed, Width: 0}, {Kind: pagefile.WeightFixed, Width: 17},
		{Kind: pagefile.WeightFixed, Width: 9, Copy: true}, {Kind: pagefile.WeightCodec, Copy: true}, {Kind: pagefile.WeightNone, Width: 1}, {Kind: 3}} {
		if bad.Valid() {
			t.Fatalf("%+v reported Valid", bad)
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestRelSlot round-trips §9.1 relationship slots for every §9.2 weight
// encoding, inline and in a run, and checks where the weight is stored.
func TestRelSlot(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := context.Background()
	for range testfw.AtLeast(r, 300) {
		we := drawWeight(r)
		spec := record.RelSlotSpec{Header: drawHeader(r), Src: randgen.Uint64(r, 0, record.MaxNodeID), Type: r.Uint32()}
		spec.Header.Flags &^= record.FlagHasDense
		spec.Dst = spec.Src
		if r.IntN(4) != 0 {
			spec.Dst = randgen.Uint64(r, 0, record.MaxNodeID)
		}
		switch we.Kind {
		case pagefile.WeightFixed:
			spec.Weight = randgen.Bytes(r, int(we.Width))
		case pagefile.WeightCodec:
			spec.Weight = randgen.Bytes(r, testfw.Pick(r, []int{0, 1, 5, 40, 300}))
		}
		pb, err := record.EncodeProps(ctx, nil, drawProps(r), nil)
		if err != nil {
			t.Fatalf("EncodeProps: %v", err)
		}
		spec.Props = pb
		var img record.RelSlotImage
		if err := record.EncodeRelSlot(we, &spec, nil, &img); err != nil {
			t.Fatalf("EncodeRelSlot(%+v, weight %d bytes, props %d bytes): %v", we, len(spec.Weight), len(pb), err)
		}
		var run record.PagePtr
		if img.InRun {
			run = runRef(r)
			img.SetRun(run)
		}
		s, err := record.DecodeRelSlot(&img.Words, we)
		if err != nil {
			t.Fatalf("DecodeRelSlot(%+v, inRun %v): %v", we, img.InRun, err)
		}
		wantHdr := spec.Header
		if img.InRun {
			wantHdr.Flags |= record.FlagHasDyn
		}
		if s.Header != wantHdr || s.Src != spec.Src || s.Dst != spec.Dst || s.Type != spec.Type || s.Loop() != (spec.Src == spec.Dst) {
			t.Fatalf("DecodeRelSlot: %+v, want header %+v src %d dst %d type %d", s, wantHdr, spec.Src, spec.Dst, spec.Type)
		}
		if s.DynRef != run {
			t.Fatalf("DecodeRelSlot: run reference %#x, want %#x", s.DynRef, run)
		}
		uv := binary.AppendUvarint(nil, uint64(len(spec.Weight)))
		switch {
		case we.Kind == pagefile.WeightFixed && !img.InRun:
			if int(s.WeightBytes) != int(we.Width) || !bytes.Equal(s.Tail[:we.Width], spec.Weight) {
				t.Fatalf("inline fixed weight not at tail [0, %d) (§9.1)", we.Width)
			}
		case we.Kind == pagefile.WeightFixed && we.Width <= 8:
			if !bytes.Equal(s.Tail[8:8+we.Width], spec.Weight) || s.Flags&record.RelWeightInBody != 0 {
				t.Fatalf("run-body fixed weight <= 8 bytes not at tail [8, 16) (§9.1)")
			}
		case we.Kind == pagefile.WeightFixed, we.Kind == pagefile.WeightCodec && img.InRun:
			if s.Flags&record.RelWeightInBody == 0 || !bytes.HasPrefix(img.Body, append(uv, spec.Weight...)) {
				t.Fatalf("weight (%+v, %d bytes) not at the start of the run body with W_IN_BODY (§9.1)", we, len(spec.Weight))
			}
		case we.Kind == pagefile.WeightCodec:
			if !bytes.HasPrefix(s.Tail[:], append(uv, spec.Weight...)) {
				t.Fatalf("inline codec weight not first in the property area (§9.1)")
			}
		}
		if s.Flags&record.RelWeightInBody != 0 && !img.InRun {
			t.Fatalf("W_IN_BODY set on an inline slot")
		}
	}
}

// TestChainRefsAndValues round-trips §10.3 chain references, §10.4 VE1
// values, page pointers and §12.3 schema definitions.
func TestChainRefsAndValues(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 300) {
		page := randgen.Uint64(r, 3, 1<<48-1)
		if pagefile.IsReservedPage(pagefile.FileKindProps, page) {
			page++
		}
		ptr, ok := record.MakePagePtr(page, 0)
		if !ok || ptr.Page() != page || ptr.Offset() != 0 || ptr.IsNull() {
			t.Fatalf("MakePagePtr(%d, 0) = %#x %v", page, ptr, ok)
		}
		ref := record.ChainRef{Ptr: ptr, Total: randgen.Uint64(r, 1, record.MaxValueBytes)}
		enc := record.AppendChainRef(nil, ref)
		if len(enc) != record.ChainRefBytes {
			t.Fatalf("AppendChainRef wrote %d bytes, want %d", len(enc), record.ChainRefBytes)
		}
		got, err := record.DecodeChainRef(enc)
		if err != nil || got != ref || got.Packed() || got.Page() != page {
			t.Fatalf("chain ref round trip: %+v %v, want %+v", got, err, ref)
		}
		if _, err := record.DecodeChainRef(record.AppendChainRef(nil, record.ChainRef{Ptr: ptr, Total: 0})); !errors.Is(err, record.ErrCorrupt) {
			t.Fatalf("DecodeChainRef of a zero-length chain: %v, want record.ErrCorrupt", err)
		}
		if res, _ := record.MakePagePtr(2, 0); func() bool {
			_, err := record.DecodeChainRef(record.AppendChainRef(nil, record.ChainRef{Ptr: res, Total: 10}))
			return err == nil
		}() {
			t.Fatalf("DecodeChainRef accepted a chain at the reserved props.bin page 2")
		}
		if _, ok := record.MakePagePtr(1<<48, 0); ok {
			t.Fatalf("MakePagePtr accepted a 49-bit page")
		}
		if n := record.ChainPages(ref.Total); n*record.ChainPayloadBytes < ref.Total || (n > 1 && (n-1)*record.ChainPayloadBytes >= ref.Total) {
			t.Fatalf("ChainPages(%d) = %d pages of %d bytes", ref.Total, n, record.ChainPayloadBytes)
		}

		v := randgen.PropertyValue(r, randgen.Kinds(), 256)
		ve, err := record.AppendValue(nil, v)
		if err != nil {
			t.Fatalf("AppendValue(%v): %v", v.Kind(), err)
		}
		dv, n, err := record.DecodeValuePrefix(append(slices.Clone(ve), 0xAB, 0xCD))
		if err != nil || n != len(ve) {
			t.Fatalf("DecodeValuePrefix: n %d of %d, err %v", n, len(ve), err)
		}
		if re, err := record.AppendValue(nil, dv); err != nil || !bytes.Equal(re, ve) {
			t.Fatalf("VE1 value of kind %v does not round-trip (err %v)", v.Kind(), err)
		}

		d := record.SchemaDef{ID: uint32(randgen.Uint64(r, uint64(record.FirstSchemaID), uint64(record.MaxSchemaID))),
			Kind: record.SchemaDefKind(1 + r.IntN(2)), Entity: record.SchemaEntity(1 + r.IntN(2)), State: record.SchemaState(1 + r.IntN(3)),
			Name: randgen.String(r, randgen.StringKind(1+r.IntN(2)), 64), TokenID: r.Uint32N(record.MaxTokenID), PropKeyID: record.NoPropKey}
		d.SubKind = uint8(1 + r.IntN(3))
		if d.Kind == record.SchemaConstraint && d.SubKind == 3 {
			d.TypeText = "INTEGER"
		}
		if r.IntN(2) == 0 {
			d.PropKeyID = record.FirstTokenID + r.Uint32N(1000)
		}
		if r.IntN(2) == 0 {
			d.TreeID = btree.FirstUserTree + r.Uint32N(100)
		}
		if err := d.Validate(); err != nil {
			t.Fatalf("Validate(%+v): %v", d, err)
		}
		if !record.SchemaTextChained(&d) {
			sh := drawHeader(r)
			sh.Epoch = 0 // epoch is 0 for records that are not id-addressed (§7.1)
			val, err := record.AppendSchemaValue(nil, sh, &d, record.ChainRef{})
			if err != nil || len(val) <= record.RecordHeaderBytes {
				t.Fatalf("AppendSchemaValue: %d bytes, %v", len(val), err)
			}
			if !bytes.Contains(val, []byte(d.Name)) {
				t.Fatalf("schema value does not carry its inline name")
			}
		}
		bad := d
		bad.State = 0
		if err := bad.Validate(); !errors.Is(err, record.ErrInvalidSchema) {
			t.Fatalf("Validate of state 0: %v", err)
		}
		bad = d
		bad.TypeText = "x"
		bad.Kind = record.SchemaIndex
		if err := bad.Validate(); !errors.Is(err, record.ErrInvalidSchema) {
			t.Fatalf("Validate of an index with a type text: %v", err)
		}
		bad = d
		bad.Name = strings.Repeat("a", record.MaxSchemaTextBytes+1)
		if err := bad.Validate(); !errors.Is(err, record.ErrInvalidSchema) {
			t.Fatalf("Validate of an over-long name: %v", err)
		}
		bad = d
		bad.Name = "\xff\xfe"
		if err := bad.Validate(); !errors.Is(err, record.ErrInvalidSchema) {
			t.Fatalf("Validate of a non-UTF-8 name: %v", err)
		}
	}
}

// TestSlotGeometry checks that no slot or run crosses a page boundary
// (§1.7) and the id-to-slot mapping of §5.3.
func TestSlotGeometry(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for slot := range record.NodeSlotsPerPage {
		off := record.NodeSlotOffset(slot)
		if off < pagefile.PageHeaderBytes || off+record.NodeSlotBytes > pagefile.PageSize || (slot > 0 && off != record.NodeSlotOffset(slot-1)+record.NodeSlotBytes) {
			t.Fatalf("node slot %d at [%d, %d) crosses the page or overlaps", slot, off, off+record.NodeSlotBytes)
		}
	}
	for slot := range record.RelSlotsPerPage {
		off := record.RelSlotOffset(slot)
		if off < pagefile.PageHeaderBytes || off+record.RelSlotBytes > pagefile.PageSize || (slot > 0 && off != record.RelSlotOffset(slot-1)+record.RelSlotBytes) {
			t.Fatalf("relationship slot %d at [%d, %d) crosses the page or overlaps", slot, off, off+record.RelSlotBytes)
		}
	}
	for range testfw.AtLeast(r, 1000) {
		id := randgen.Uint64(r, 0, record.MaxNodeID)
		p, s, ok := record.NodeLocation(id)
		if !ok || p != 2+id/record.NodeSlotsPerPage || s != int(id%record.NodeSlotsPerPage) {
			t.Fatalf("NodeLocation(%d) = (%d, %d, %v)", id, p, s, ok)
		}
		rid := randgen.Uint64(r, 0, record.MaxRelID)
		p, s, ok = record.RelLocation(rid)
		if !ok || p != 2+rid/record.RelSlotsPerPage || s != int(rid%record.RelSlotsPerPage) {
			t.Fatalf("RelLocation(%d) = (%d, %d, %v)", rid, p, s, ok)
		}
		payload := testfw.IntBetween(r, 1, record.MaxRunPayloadBytes)
		units := record.RunUnits(payload)
		if units*record.DynUnitBytes < record.DynRunHeaderBytes+payload || units > record.DynUnitsPerPage {
			t.Fatalf("RunUnits(%d) = %d units of %d bytes: the run does not hold its payload or exceeds a page", payload, units, record.DynUnitBytes)
		}
		first := r.IntN(record.DynUnitsPerPage - units + 1)
		if end := 64 + 64*(first+units); end > pagefile.PageSize {
			t.Fatalf("a run of %d units at unit %d ends at byte %d, past the page", units, first, end)
		}
	}
	if _, _, ok := record.NodeLocation(record.MaxNodeID + 1); ok {
		t.Fatalf("NodeLocation accepted an id above MaxNodeID")
	}
	if _, _, ok := record.RelLocation(record.MaxRelID + 1); ok {
		t.Fatalf("RelLocation accepted an id above MaxRelID")
	}
	if record.RunUnits(record.MaxRunPayloadBytes) > record.DynUnitsPerPage {
		t.Fatalf("the largest run payload needs %d units, more than a page's %d", record.RunUnits(record.MaxRunPayloadBytes), record.DynUnitsPerPage)
	}
}
