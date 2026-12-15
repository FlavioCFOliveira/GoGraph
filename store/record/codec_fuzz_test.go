package record

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Fuzz targets for every decoder of on-disk record bytes (§1.4, gap analysis
// §5.8 poisoned-store threat model). Each asserts: no panic, a failure is a
// typed corruption error (pagefile.ErrCorrupt), and — where the codec is
// canonical — an accepted input re-encodes to exactly the same bytes.

func mustCorrupt(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil && !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("%s: error %v is not a typed corruption error", what, err)
	}
}

func wordsOf(data []byte, n int) []uint64 {
	w := make([]uint64, n)
	var b [8]byte
	for i := range n {
		clear(b[:])
		if 8*i < len(data) {
			copy(b[:], data[8*i:])
		}
		w[i] = binary.LittleEndian.Uint64(b[:])
	}
	return w
}

func FuzzDecodeValue(f *testing.F) {
	for _, v := range sampleValues(f) {
		if enc, err := AppendValue(nil, v); err == nil && len(enc) < 4096 {
			f.Add(enc)
		}
	}
	f.Add([]byte{byte(KindList), 0xFF, 0xFF, 0xFF, 0xFF, 0x0F, 1, 1, 1})
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			_, _, err := DecodeValuePrefix(data)
			mustCorrupt(t, "DecodeValuePrefix", err)
			return
		}
		v, err := DecodeValue(Kind(data[0]), data[1:])
		mustCorrupt(t, "DecodeValue", err)
		if err == nil {
			enc, err := AppendValue(nil, v)
			if err != nil {
				t.Fatalf("decoded value does not re-encode: %v", err)
			}
			v2, err := DecodeValue(Kind(enc[0]), enc[1:])
			if err != nil || !valEq(v, v2) {
				t.Fatalf("re-encoded value decodes differently: %v", err)
			}
		}
		pv, n, err := DecodeValuePrefix(data)
		mustCorrupt(t, "DecodeValuePrefix", err)
		if err == nil {
			if n < 1 || n > len(data) {
				t.Fatalf("DecodeValuePrefix consumed %d of %d", n, len(data))
			}
			if v2, err := DecodeValue(Kind(data[0]), data[1:n]); err != nil || !valEq(pv, v2) {
				t.Fatalf("prefix decode disagrees with exact decode: %v", err)
			}
		}
	})
}

func FuzzPropBlock(f *testing.F) {
	ctx := context.Background()
	mc := newMemChains()
	block, err := EncodeProps(ctx, nil, []Prop{
		{Key: 1, Value: value.Int64Value(7)}, {Key: 3, Value: value.StringValue("x")},
		{Key: 9, Value: value.ListValue([]value.PropertyValue{value.BoolValue(true)})},
		{Key: 12, Value: value.StringValue(string(bytes.Repeat([]byte{'y'}, 1500)))},
	}, mc)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(block)
	f.Add([]byte{1, 0x81, 0, 0, 0x14, 0, 0, 0, 0, 0, 0, 4, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, block []byte) {
		it := NewPropIter(block)
		var prev uint32
		n := 0
		for it.Next() {
			e := it.Entry()
			if n > 0 && e.Key <= prev {
				t.Fatal("PropIter yielded keys out of order")
			}
			prev = e.Key
			n++
			if !e.OutOfLine {
				// PropIter checks structure only (lengths); a temporal or
				// point body is validated when the value is built, and
				// must then fail typed.
				_, err := DecodeValue(e.Kind, e.Data)
				mustCorrupt(t, "DecodeValue of an iterated entry", err)
				if err != nil && e.Kind != KindTemporal && e.Kind != KindPoint && e.Kind != KindList {
					t.Fatalf("%v entry accepted by PropIter does not decode: %v", e.Kind, err)
				}
			}
		}
		mustCorrupt(t, "PropIter", it.Err())
		props, err := DecodeProps(ctx, block, 1, mc, nil)
		mustCorrupt(t, "DecodeProps", err)
		if err == nil && len(props) != n {
			t.Fatalf("DecodeProps returned %d props, iterator %d", len(props), n)
		}
		_, _, err = FindProp(block, 3)
		mustCorrupt(t, "FindProp", err)
	})
}

func FuzzDecodeChainRef(f *testing.F) {
	f.Add(AppendChainRef(nil, ChainRef{Ptr: PagePtr(20 << 16), Total: 3000}))
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := DecodeChainRef(b)
		mustCorrupt(t, "DecodeChainRef", err)
		if err == nil && !bytes.Equal(AppendChainRef(nil, r), b[:ChainRefBytes]) {
			t.Fatal("chain reference does not re-encode identically")
		}
	})
}

func FuzzDecodeNodeSlot(f *testing.F) {
	spec := NodeBodySpec{Labels: []uint32{3, 7}, Props: []byte{1, 4, 1}, Adjacency: EmptyAdjBlock(InlineEntryBytes)}
	body, d, _ := AppendNodeBody(nil, &spec)
	var w [NodeSlotWords]uint64
	_ = EncodeNodeSlot(&w, Header{Stamp: 5, Flags: FlagInUse}, d, body, 0)
	var seed []byte
	for _, v := range w {
		seed = binary.LittleEndian.AppendUint64(seed, v)
	}
	f.Add(seed)
	_ = EncodeNodeSlot(&w, Header{Stamp: 5, Flags: FlagInUse | FlagHasDyn}, NodeDescriptor{BodyBytes: 500}, nil, makeRunRef(40, 2))
	seed = nil
	for _, v := range w {
		seed = binary.LittleEndian.AppendUint64(seed, v)
	}
	f.Add(seed)
	f.Fuzz(func(t *testing.T, data []byte) {
		var w [NodeSlotWords]uint64
		copy(w[:], wordsOf(data, NodeSlotWords))
		s, err := DecodeNodeSlot(&w)
		mustCorrupt(t, "DecodeNodeSlot", err)
		if err != nil {
			return
		}
		if !s.Header.InUse() {
			want := [NodeSlotWords]uint64{2: uint64(s.Header.Epoch) << 40}
			if w != want {
				t.Fatal("accepted free slot is not zero except its epoch")
			}
			return
		}
		var body []byte
		if !s.Header.Has(FlagHasDyn) {
			body = wordsToBytes(nil, w[nodeBodyWord:], int(s.Desc.BodyBytes))
		}
		var again [NodeSlotWords]uint64
		if err := EncodeNodeSlot(&again, s.Header, s.Desc, body, s.DynRef); err != nil || again != w {
			t.Fatalf("accepted slot does not re-encode identically: %v", err)
		}
		if !s.Header.Has(FlagHasDyn) {
			nb, err := ParseNodeBody(s.Desc, body, InlineEntryBytes, 1)
			mustCorrupt(t, "ParseNodeBody", err)
			if err == nil {
				checkNodeBodyCanonical(t, &nb, body, s.Desc)
			}
		}
	})
}

func checkNodeBodyCanonical(t *testing.T, nb *NodeBody, body []byte, d NodeDescriptor) {
	t.Helper()
	if len(body) > MaxNodeBodyBytes {
		return
	}
	spec := nb.Spec(nil, nil)
	re, d2, err := AppendNodeBody(nil, &spec)
	if err != nil || !bytes.Equal(re, body) || d2 != d {
		t.Fatalf("accepted node body does not re-encode identically: %v (desc %+v vs %+v)", err, d2, d)
	}
}

func FuzzParseNodeBody(f *testing.F) {
	spec := NodeBodySpec{Labels: []uint32{3, 7}, DenseTypes: []uint32{9}, Props: []byte{1, 4, 1}}
	adj, _ := InsertAdjEntry(nil, EmptyAdjBlock(InlineEntryBytes), 42, 5, DirLoop, AdjEntry{Nbr: 42, RelID: 21})
	spec.Adjacency = adj
	body, d, _ := AppendNodeBody(nil, &spec)
	f.Add(d.word(), body, false, uint64(42))
	chained := NodeBodySpec{LabelChain: ChainRef{Ptr: PagePtr(30 << 16), Total: 300 * 4}, LabelCount: 300,
		PropsChain: ChainRef{Ptr: PagePtr(31 << 16), Total: 5000}, DenseAll: true, Adjacency: EmptyAdjBlock(InlineEntryBytesWeighted)}
	body, d, _ = AppendNodeBody(nil, &chained)
	f.Add(d.word(), body, true, uint64(1))
	f.Fuzz(func(t *testing.T, desc uint64, body []byte, weighted bool, owner uint64) {
		d, err := descriptorFromWord(desc)
		mustCorrupt(t, "descriptorFromWord", err)
		if err != nil {
			return
		}
		eb := InlineEntryBytes
		if weighted {
			eb = InlineEntryBytesWeighted
		}
		nb, err := ParseNodeBody(d, body, eb, owner)
		mustCorrupt(t, "ParseNodeBody", err)
		if err == nil {
			checkNodeBodyCanonical(t, &nb, body, d)
		}
	})
}

func FuzzDecodeNodeImage(f *testing.F) {
	spec := NodeBodySpec{Labels: []uint32{1}, Adjacency: EmptyAdjBlock(InlineEntryBytes)}
	body, d, _ := AppendNodeBody(nil, &spec)
	h := Header{Stamp: 3, Flags: FlagInUse}
	f.Add(h.Words()[0], h.Words()[1], h.Words()[2], AppendNodeImage(nil, NodeSlot{Header: h, Desc: d}, body, false))
	hd := Header{Stamp: 3, Flags: FlagInUse | FlagHasDyn}
	f.Add(hd.Words()[0], hd.Words()[1], hd.Words()[2], AppendNodeImage(nil, NodeSlot{Header: hd, Desc: d, DynRef: makeRunRef(9, 0)}, body, true))
	f.Fuzz(func(t *testing.T, w0, w1, w2 uint64, img []byte) {
		prev := HeaderFromWords([RecordHeaderWords]uint64{w0, w1, w2})
		ni, err := DecodeNodeImage(prev, img)
		mustCorrupt(t, "DecodeNodeImage", err)
		if err != nil || !prev.InUse() {
			return
		}
		if again := AppendNodeImage(nil, ni.Slot, ni.Body, ni.HasBody); !bytes.Equal(again, img) {
			t.Fatal("accepted node image does not re-encode identically")
		}
	})
}

func FuzzParseAdjBlock(f *testing.F) {
	blk, _ := InsertAdjEntry(nil, EmptyAdjBlock(InlineEntryBytesWeighted), 7, 3, DirIn, AdjEntry{Nbr: 1, RelID: 2, Weight: 9})
	blk, _ = InsertAdjEntry(nil, blk, 7, 3, DirLoop, AdjEntry{Nbr: 7, RelID: 4})
	f.Add(blk.Bytes(), uint16(1), true, uint64(7))
	f.Fuzz(func(t *testing.T, b []byte, groups uint16, weighted bool, owner uint64) {
		eb := InlineEntryBytes
		if weighted {
			eb = InlineEntryBytesWeighted
		}
		a, err := ParseAdjBlock(b, int(groups), eb, owner)
		mustCorrupt(t, "ParseAdjBlock", err)
		if err != nil {
			return
		}
		// Every accessor stays in bounds on an accepted block.
		for g := range a.Groups() {
			for d := DirOut; d <= DirIn; d++ {
				for i := range g.Len(d) {
					e := g.Entry(d, i)
					if _, ok := g.Lookup(d, e.Nbr, e.RelID); !ok {
						t.Fatal("Lookup misses an entry of an accepted block")
					}
				}
			}
			if _, ok := a.Group(g.Type()); !ok {
				t.Fatal("Group misses a type of an accepted block")
			}
		}
		a.LargestGroup()
	})
}

func FuzzDecodeDenseEntry(f *testing.F) {
	k := DenseKey{Type: 5, Dir: DirLoop, Nbr: 9, RelID: 4}
	e := DenseEntry{Header: Header{Stamp: 2, Flags: FlagInUse | FlagInserted}, Key: k, Weight: 77}
	f.Add(k.AppendKey(nil), e.AppendValue(nil, true), uint64(9), true)
	f.Fuzz(func(t *testing.T, key, value []byte, owner uint64, wc bool) {
		got, err := DecodeDenseEntry(key, value, owner, wc)
		mustCorrupt(t, "DecodeDenseEntry", err)
		if err != nil {
			return
		}
		if !bytes.Equal(got.Key.AppendKey(nil), key) || !bytes.Equal(got.AppendValue(nil, wc), value) {
			t.Fatal("accepted dense entry does not re-encode identically")
		}
	})
}

// fuzzWeightEncodings are the store encodings a relationship fuzz input picks
// from.
var fuzzWeightEncodings = []pagefile.WeightEncoding{
	{Kind: pagefile.WeightNone},
	{Kind: pagefile.WeightCodec},
	{Kind: pagefile.WeightFixed, Width: 1},
	{Kind: pagefile.WeightFixed, Width: 8, Copy: true},
	{Kind: pagefile.WeightFixed, Width: 12},
	{Kind: pagefile.WeightFixed, Width: 16},
}

func FuzzDecodeRelSlot(f *testing.F) {
	for i, we := range fuzzWeightEncodings {
		var img RelSlotImage
		w := bytes.Repeat([]byte{1}, int(we.Width))
		if we.Kind == pagefile.WeightCodec {
			w = []byte{1, 2, 3}
		}
		_ = EncodeRelSlot(we, &RelSlotSpec{Header: Header{Stamp: 1, Flags: FlagInUse}, Src: 1, Dst: 2, Type: 3, Weight: w, Props: []byte{1, 4, 1}}, nil, &img)
		if img.InRun {
			img.SetRun(makeRunRef(50, 0))
		}
		var seed []byte
		for _, v := range img.Words {
			seed = binary.LittleEndian.AppendUint64(seed, v)
		}
		f.Add(seed, uint8(i), img.Body)
	}
	f.Fuzz(func(t *testing.T, data []byte, enc uint8, body []byte) {
		we := fuzzWeightEncodings[int(enc)%len(fuzzWeightEncodings)]
		var w [RelSlotWords]uint64
		copy(w[:], wordsOf(data, RelSlotWords))
		s, err := DecodeRelSlot(&w, we)
		mustCorrupt(t, "DecodeRelSlot", err)
		if err != nil || !s.Header.InUse() {
			return
		}
		weight, props, chain, err := relSplit(&s, body, we)
		mustCorrupt(t, "relSplit", err)
		if err == nil {
			if chain.Ptr.IsNull() == (s.Flags&RelPropsChain != 0) {
				t.Fatal("relSplit chain presence contradicts PROPS_CHAIN")
			}
			if we.Kind == pagefile.WeightFixed && len(weight) != int(we.Width) || we.Kind == pagefile.WeightNone && len(weight) != 0 {
				t.Fatalf("weight of %d bytes for encoding %+v", len(weight), we)
			}
			if len(props) > PropBlockMaxBytes {
				t.Fatalf("unchained property block of %d bytes", len(props))
			}
		}
		img := AppendRelImage(nil, &w)
		ri, err := DecodeRelImage(s.Header, img, we)
		if err != nil || ri.Slot != s {
			t.Fatalf("image of an accepted slot does not decode to it: %v", err)
		}
	})
}

func FuzzDynPage(f *testing.F) {
	var p DynPageImage
	p.Reset(40)
	_, _ = p.AddRun(7, OwnerRel, []byte("payload"))
	var seed []byte
	for _, v := range p.Words()[:dynHeadWords+2] {
		seed = binary.LittleEndian.AppendUint64(seed, v)
	}
	f.Add(seed, uint8(0), true)
	f.Fuzz(func(t *testing.T, data []byte, unit uint8, zeroOK bool) {
		var head [dynHeadWords]uint64
		ws := wordsOf(data, dynHeadWords+2)
		copy(head[:], ws)
		dh, err := decodeDynHead(&head, 40, zeroOK)
		mustCorrupt(t, "decodeDynHead", err)
		u := int(unit) % DynUnitsPerPage
		h, rerr := decodeRunHeader(ws[dynHeadWords], ws[dynHeadWords+1], u)
		mustCorrupt(t, "decodeRunHeader", rerr)
		if rerr == nil {
			if u+h.units > DynUnitsPerPage || h.units < RunUnits(h.payload) || h.payload > MaxRunPayloadBytes {
				t.Fatalf("accepted run header %+v at unit %d leaves the page", h, u)
			}
			if w := h.words(); w[0] != ws[dynHeadWords] || w[1] != ws[dynHeadWords+1] {
				t.Fatal("accepted run header does not re-encode identically")
			}
			if err == nil {
				dh.bm.spanIs(u, h.units, true)
			}
		}
		if err == nil {
			if dh.bm.freeUnits() < 0 || dh.bm.freeUnits() > DynUnitsPerPage {
				t.Fatalf("free units %d", dh.bm.freeUnits())
			}
			if n, ok := dh.bm.findSpan(1 + u%DynUnitsPerPage); ok && !dh.bm.spanIs(n, 1+u%DynUnitsPerPage, false) {
				t.Fatal("findSpan returned a span that is not free")
			}
		}
	})
}

func FuzzCheckChainPage(f *testing.F) {
	var enc ChainPageEncoder
	w, _ := enc.Encode(5, 0, 11, []byte("hello chain"))
	var seed []byte
	for _, v := range w[:8] {
		seed = binary.LittleEndian.AppendUint64(seed, v)
	}
	f.Add(seed, uint64(5), true, true, uint64(11), uint16(11))
	f.Fuzz(func(t *testing.T, data []byte, owner uint64, first, last bool, total uint64, used uint16) {
		var words [pageWords]uint64
		copy(words[:], wordsOf(data, min(pageWords, (len(data)+7)/8+1)))
		u := 1 + int(used)%ChainPayloadBytes
		next, err := checkChainPage(&words, 9, owner, first, last, total, u)
		mustCorrupt(t, "checkChainPage", err)
		if err == nil && last != (next == 0) {
			t.Fatal("accepted chain page link contradicts its position")
		}
	})
}

func FuzzDecodeTokenValue(f *testing.F) {
	f.Add(uint8(TokenRelType), AppendTokenValue(nil, Token{Name: "KNOWS", Kind: TokenRelType, DenseThreshold: 255, EntryBytes: 16}, ChainRef{}), []byte{3, 0, 0, 0, 0, 0, 0, 0}, uint8(0))
	f.Fuzz(func(t *testing.T, kind uint8, v, nv []byte, flags uint8) {
		k := TokenKind(kind%3 + 1)
		tv, err := decodeTokenValue(k, v)
		mustCorrupt(t, "decodeTokenValue", err)
		if err == nil {
			tok := Token{Name: string(tv.inline), Kind: k, DenseThreshold: tv.threshold, EntryBytes: tv.entryBytes}
			if tv.chained {
				tok.Name = string(make([]byte, tv.chain.Total))
			}
			if again := appendTokenValue(nil, tok, tv.chain, tv.chained); !bytes.Equal(again, v) {
				t.Fatal("accepted TOKENS value does not re-encode identically")
			}
		}
		id, err := decodeTokenNamesValue(nv, btree.EntryFlags(flags))
		mustCorrupt(t, "decodeTokenNamesValue", err)
		if err == nil && !bytes.Equal(AppendTokenNamesValue(nil, id), nv) {
			t.Fatal("accepted TOKEN_NAMES value does not re-encode identically")
		}
	})
}

func FuzzDecodeSchemaValue(f *testing.F) {
	d := SchemaDef{ID: 4, Name: "idx", TypeText: "", Kind: SchemaIndex, Entity: SchemaNodes, SubKind: 2, State: SchemaOnline, TokenID: 1, PropKeyID: 2, TreeID: 16}
	v, _ := AppendSchemaValue(nil, Header{Stamp: 3, Flags: FlagInUse}, &d, ChainRef{})
	f.Add(v, uint32(4))
	bad := append([]byte(nil), v...)
	bad[48] = 0xFF // first name byte: invalid UTF-8
	f.Add(bad, uint32(4))
	f.Fuzz(func(t *testing.T, v []byte, id uint32) {
		h, body, err := splitSchemaValue(v)
		mustCorrupt(t, "splitSchemaValue", err)
		if err != nil {
			return
		}
		def, ref, err := decodeSchemaBody(id, body)
		mustCorrupt(t, "decodeSchemaBody", err)
		if err != nil {
			return
		}
		if ref == nil {
			if err := def.Validate(); err != nil {
				t.Fatalf("accepted inline definition fails its own Validate: %v", err)
			}
		}
		var again []byte
		if ref != nil {
			def.Name = string(make([]byte, binary.LittleEndian.Uint16(body[16:])))
			def.TypeText = string(make([]byte, binary.LittleEndian.Uint16(body[18:])))
			again = appendSchemaBody(schemaAppendHeader(nil, h), &def, *ref, true)
		} else {
			again = appendSchemaBody(schemaAppendHeader(nil, h), &def, ChainRef{}, false)
		}
		if !bytes.Equal(again, v) {
			t.Fatal("accepted SCHEMA value does not re-encode identically")
		}
	})
}

func FuzzUserKeyValues(f *testing.F) {
	f.Add(AppendUserKeyValue(nil, Header{Stamp: 4, Flags: FlagInUse}, 9), le64b(9), []byte{0, 'k'})
	f.Fuzz(func(t *testing.T, v, img, treeKey []byte) {
		h, id, err := decodeUserKeyValue(v)
		mustCorrupt(t, "decodeUserKeyValue", err)
		if err == nil && !bytes.Equal(AppendUserKeyValue(nil, h, id), v) {
			t.Fatal("accepted ID_BY_KEY value does not re-encode identically")
		}
		_, err = decodeUserKeyImage(img)
		mustCorrupt(t, "decodeUserKeyImage", err)
		if long, err := checkUserTreeKey(treeKey); err == nil {
			if long != (treeKey[0] == userKeyLong) || long && len(treeKey) != userKeyLongBytes || !long && treeKey[0] != userKeyShort {
				t.Fatal("checkUserTreeKey form contradicts the key's first byte or length")
			}
		} else if !errors.Is(err, ErrInvalidUserKey) {
			t.Fatalf("checkUserTreeKey error %v", err)
		}
	})
}

func FuzzDecodeKeyByIDValue(f *testing.F) {
	chain := AppendChainRef(nil, ChainRef{Ptr: PagePtr(30 << 16), Total: KeyByIDInlineMaxBytes + 1})
	f.Add([]byte("key"), uint8(0))
	f.Add(chain, uint8(btree.FlagValueChain))
	f.Add(binary.LittleEndian.AppendUint64(append([]byte(nil), chain...), 1<<63|5), uint8(btree.FlagValueChain))
	f.Add(binary.LittleEndian.AppendUint64(append([]byte(nil), chain...), 5), uint8(btree.FlagValueChain))
	f.Fuzz(func(t *testing.T, v []byte, flags uint8) {
		e, err := decodeKeyByIDValue(v, btree.EntryFlags(flags))
		mustCorrupt(t, "decodeKeyByIDValue", err)
		if err != nil {
			return
		}
		switch e.form {
		case keyByIDInline:
			if len(e.inline) == 0 || len(e.inline) > KeyByIDInlineMaxBytes {
				t.Fatalf("inline key of %d bytes", len(e.inline))
			}
		case keyByIDChain:
			if e.ref.Total <= KeyByIDInlineMaxBytes || !bytes.Equal(AppendChainRef(nil, e.ref), v) {
				t.Fatal("accepted chain reference is not canonical")
			}
		case keyByIDCursor:
			if e.txid < 1<<63 || e.txid == ^uint64(0) {
				t.Fatalf("accepted cursor txid %#x", e.txid)
			}
		default:
			t.Fatalf("form %d", e.form)
		}
	})
}
