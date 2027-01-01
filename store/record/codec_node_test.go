package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// specGoldenNodeBody is the §8.3 body of: labels [3 7], dense types [9],
// property block {1: true}, one inline group of type 5 holding OUT (10, 20)
// and LOOP (42, 21) — 16-byte entries, owner 42.
func specGoldenNodeBody() []byte {
	var b []byte
	b = binary.LittleEndian.AppendUint32(b, 3) // propBytes
	b = binary.LittleEndian.AppendUint16(b, 1) // groupCount
	b = binary.LittleEndian.AppendUint16(b, 1) // denseTypeCount
	b = binary.LittleEndian.AppendUint32(b, 3)
	b = binary.LittleEndian.AppendUint32(b, 7)
	b = binary.LittleEndian.AppendUint32(b, 9)
	b = append(b, 0, 0, 0, 0, // pad8 of the dense types
		1, 4, 1, 0, 0, 0, 0, 0) // props + pad8
	b = binary.LittleEndian.AppendUint64(b, 5|1<<32|1<<42)
	for _, v := range []uint64{10, 20, 42, 21} {
		b = binary.LittleEndian.AppendUint64(b, v)
	}
	return b
}

func goldenSpec(t *testing.T) NodeBodySpec {
	t.Helper()
	adj := EmptyAdjBlock(InlineEntryBytes)
	var err error
	adj, err = InsertAdjEntry(nil, adj, 42, 5, DirLoop, AdjEntry{Nbr: 42, RelID: 21})
	if err != nil {
		t.Fatal(err)
	}
	adj, err = InsertAdjEntry(nil, adj, 42, 5, DirOut, AdjEntry{Nbr: 10, RelID: 20})
	if err != nil {
		t.Fatal(err)
	}
	return NodeBodySpec{Labels: []uint32{3, 7}, DenseTypes: []uint32{9}, Props: []byte{1, 4, 1}, Adjacency: adj}
}

func TestNodeBodyAndSlotGoldenVector(t *testing.T) {
	spec := goldenSpec(t)
	body, d, err := AppendNodeBody(nil, &spec)
	if err != nil {
		t.Fatal(err)
	}
	want := specGoldenNodeBody()
	if !bytes.Equal(body, want) {
		t.Fatalf("body = %x\nwant  %x", body, want)
	}
	if d != (NodeDescriptor{LabelCount: 2, BodyBytes: uint16(len(want))}) {
		t.Fatalf("descriptor = %+v", d)
	}
	h := Header{Stamp: 7, CID: 1, Flags: FlagInUse | FlagInserted, Epoch: 3}
	var w [NodeSlotWords]uint64
	if err := EncodeNodeSlot(&w, h, d, body, 0); err != nil {
		t.Fatal(err)
	}
	// §8.2: header 0–23, labelCount 24, bodyBytes 26, bodyFlags 28, body 32.
	var slot [NodeSlotBytes]byte
	hw := h.Words()
	for i, v := range hw {
		binary.LittleEndian.PutUint64(slot[8*i:], v)
	}
	binary.LittleEndian.PutUint16(slot[24:], 2)
	binary.LittleEndian.PutUint16(slot[26:], uint16(len(want)))
	copy(slot[32:], want)
	for i := range w {
		if w[i] != binary.LittleEndian.Uint64(slot[8*i:]) {
			t.Fatalf("slot word %d = %#x, §8.2 gives %#x", i, w[i], binary.LittleEndian.Uint64(slot[8*i:]))
		}
	}
	s, err := DecodeNodeSlot(&w)
	if err != nil || s.Header != h || s.Desc != d {
		t.Fatalf("DecodeNodeSlot = %+v, %v", s, err)
	}
	nb, err := ParseNodeBody(d, wordsToBytes(nil, w[nodeBodyWord:], int(d.BodyBytes)), InlineEntryBytes, 42)
	if err != nil {
		t.Fatal(err)
	}
	if nb.LabelCount() != 2 || nb.Label(1) != 7 || !nb.IsDenseType(9) || nb.IsDenseType(5) || !bytes.Equal(nb.PropBlock(), []byte{1, 4, 1}) {
		t.Fatal("parsed view does not match the spec")
	}
	g, ok := nb.Adjacency().Group(5)
	if !ok || g.Len(DirOut) != 1 || g.Len(DirLoop) != 1 || g.Entry(DirLoop, 0).RelID != 21 {
		t.Fatalf("group = %+v, %v", g.Header(), ok)
	}
}

func TestNodeBodyRoundTripForms(t *testing.T) {
	chain := func(page, total uint64) ChainRef { return ChainRef{Ptr: PagePtr(page << 16), Total: total} }
	manyLabels := make([]uint32, MaxInlineLabels)
	for i := range manyLabels {
		manyLabels[i] = uint32(i*2 + 1)
	}
	bigProps := bytes.Repeat([]byte{1, 4, 1}, 1) // placeholder content: valid entries are not required here
	tests := []struct {
		name string
		spec NodeBodySpec
	}{
		{"empty", NodeBodySpec{Adjacency: EmptyAdjBlock(InlineEntryBytes)}},
		{"256 inline labels", NodeBodySpec{Labels: manyLabels, Adjacency: EmptyAdjBlock(InlineEntryBytes)}},
		{"chained labels", NodeBodySpec{LabelChain: chain(30, 257*4), LabelCount: 257, Adjacency: EmptyAdjBlock(InlineEntryBytes)}},
		{"dense all", NodeBodySpec{DenseAll: true, Labels: []uint32{1}, Adjacency: EmptyAdjBlock(InlineEntryBytes)}},
		{"chained props", NodeBodySpec{PropsChain: chain(31, PropBlockMaxBytes+1), Adjacency: EmptyAdjBlock(InlineEntryBytes)}},
		{"props", NodeBodySpec{Props: bigProps, Adjacency: EmptyAdjBlock(InlineEntryBytes)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, d, err := AppendNodeBody(nil, &tt.spec)
			if err != nil {
				t.Fatal(err)
			}
			if len(body)%8 != 0 {
				t.Fatalf("body of %d bytes is not whole words", len(body))
			}
			nb, err := ParseNodeBody(d, body, InlineEntryBytes, 1)
			if err != nil {
				t.Fatal(err)
			}
			re, d2, err := AppendNodeBody(nil, ptrSpec(new(nb.Spec(nil, nil))))
			if err != nil || !bytes.Equal(re, body) || d2 != d {
				t.Fatalf("re-encode from the parsed view differs: %v", err)
			}
			// Both slot forms decode to the same descriptor and header.
			h := Header{Stamp: 4, Flags: FlagInUse}
			var w [NodeSlotWords]uint64
			if len(body) <= NodeInlineBodyBytes {
				if err := EncodeNodeSlot(&w, h, d, body, 0); err != nil {
					t.Fatal(err)
				}
			} else {
				h.Flags |= FlagHasDyn
				if err := EncodeNodeSlot(&w, h, d, nil, makeRunRef(40, 3)); err != nil {
					t.Fatal(err)
				}
			}
			s, err := DecodeNodeSlot(&w)
			if err != nil || s.Desc != d || s.Header != h {
				t.Fatalf("DecodeNodeSlot = %+v, %v", s, err)
			}
			if h.Flags&FlagHasDyn != 0 && s.DynRef != makeRunRef(40, 3) {
				t.Fatalf("dynRef = %#x", uint64(s.DynRef))
			}
		})
	}
}

func ptrSpec(s *NodeBodySpec) *NodeBodySpec { return s }

func TestNodeBodyEncoderRefusals(t *testing.T) {
	adj := EmptyAdjBlock(InlineEntryBytes)
	g, err := InsertAdjEntry(nil, adj, 1, 9, DirOut, AdjEntry{Nbr: 2, RelID: 3})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		spec NodeBodySpec
		want error
	}{
		{"labels unsorted", NodeBodySpec{Labels: []uint32{2, 1}, Adjacency: adj}, ErrInvalidNode},
		{"labels duplicate", NodeBodySpec{Labels: []uint32{2, 2}, Adjacency: adj}, ErrInvalidNode},
		{"257 inline labels", NodeBodySpec{Labels: make([]uint32, MaxInlineLabels+1), Adjacency: adj}, ErrInvalidNode},
		{"chain for 256 labels", NodeBodySpec{LabelChain: ChainRef{Ptr: PagePtr(30 << 16), Total: 1024}, LabelCount: 256, Adjacency: adj}, ErrInvalidNode},
		{"chain total mismatch", NodeBodySpec{LabelChain: ChainRef{Ptr: PagePtr(30 << 16), Total: 1}, LabelCount: 300, Adjacency: adj}, ErrInvalidNode},
		{"props chain below threshold", NodeBodySpec{PropsChain: ChainRef{Ptr: PagePtr(30 << 16), Total: PropBlockMaxBytes}, Adjacency: adj}, ErrInvalidNode},
		{"props too long inline", NodeBodySpec{Props: make([]byte, PropBlockMaxBytes+1), Adjacency: adj}, ErrInvalidNode},
		{"type dense and inline", NodeBodySpec{DenseTypes: []uint32{9}, Adjacency: g}, ErrInvalidNode},
		{"label chain on reserved page", NodeBodySpec{LabelChain: ChainRef{Ptr: PagePtr(2 << 16), Total: 300 * 4}, LabelCount: 300, Adjacency: adj}, ErrInvalidNode},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := AppendNodeBody([]byte{7}, &tt.spec)
			if !errors.Is(err, tt.want) || len(out) != 1 {
				t.Fatalf("AppendNodeBody = len %d, %v; want %v and dst unchanged", len(out), err, tt.want)
			}
		})
	}
}

// TestNodeBodyTooLarge drives the page-fit guard of §8.6: inline labels,
// dense types and properties at their caps plus groups until the body passes
// MaxRecordImageBytes.
func TestNodeBodyTooLarge(t *testing.T) {
	adj := EmptyAdjBlock(InlineEntryBytes)
	var err error
	buf := []byte(nil)
	for ty := uint32(1); ty <= 4; ty++ {
		for i := range uint64(Threshold(InlineEntryBytes)) {
			if adj, err = InsertAdjEntry(buf, adj, 1, ty, DirOut, AdjEntry{Nbr: i + 2, RelID: uint64(ty)<<20 | i}); err != nil {
				t.Fatal(err)
			}
			buf = nil
		}
	}
	spec := NodeBodySpec{Adjacency: adj}
	if _, _, err := AppendNodeBody(nil, &spec); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("AppendNodeBody of %d adjacency bytes = %v, want ErrBodyTooLarge", len(adj.Bytes()), err)
	}
	if ty, n, ok := adj.LargestGroup(); !ok || n != 255 || ty != 1 {
		t.Fatalf("LargestGroup = %d, %d, %v; want lowest type on a tie", ty, n, ok)
	}
}

func TestNodeSlotRejections(t *testing.T) {
	spec := goldenSpec(t)
	body, d, _ := AppendNodeBody(nil, &spec)
	h := Header{Stamp: 7, Flags: FlagInUse}
	var base [NodeSlotWords]uint64
	if err := EncodeNodeSlot(&base, h, d, body, 0); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(w *[NodeSlotWords]uint64)
	}{
		{"descriptor reserved bits", func(w *[NodeSlotWords]uint64) { w[nodeDescWord] |= 1 << 50 }},
		{"unknown body flag", func(w *[NodeSlotWords]uint64) { w[nodeDescWord] |= 1 << 35 }},
		{"body below header", func(w *[NodeSlotWords]uint64) { w[nodeDescWord] = 4 << 16 }},
		{"inline body above 96", func(w *[NodeSlotWords]uint64) { w[nodeDescWord] = 104 << 16 }},
		{"padding after body", func(w *[NodeSlotWords]uint64) { w[NodeSlotWords-1] = 1 }},
		{"partial word padding", func(w *[NodeSlotWords]uint64) {
			w[nodeDescWord] = w[nodeDescWord]&^(0xFFFF<<16) | 69<<16 // body 69 bytes: bytes 69–71 of word must be 0
			w[nodeBodyWord+8] |= 0xFF << 56
		}},
		{"free slot with content", func(w *[NodeSlotWords]uint64) { *w = [NodeSlotWords]uint64{2: 5 << 40, 6: 1} }},
		{"free slot with stamp", func(w *[NodeSlotWords]uint64) { *w = [NodeSlotWords]uint64{0: 1} }},
		{"dyn without run ref", func(w *[NodeSlotWords]uint64) { w[2] |= uint64(FlagHasDyn) << 32; w[nodeBodyWord] = 40 << 16 }},
		{"dyn ref then garbage", func(w *[NodeSlotWords]uint64) {
			w[2] |= uint64(FlagHasDyn) << 32
			*w = [NodeSlotWords]uint64{w[0], w[1], w[2], w[3], uint64(makeRunRef(40, 0)), 1}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := base
			tt.mutate(&w)
			if _, err := DecodeNodeSlot(&w); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DecodeNodeSlot = %v, want ErrCorrupt", err)
			}
		})
	}
	// A free slot that keeps only its epoch is valid (§8.1, §7.5).
	free := [NodeSlotWords]uint64{2: 77 << 40}
	if s, err := DecodeNodeSlot(&free); err != nil || s.Header.Epoch != 77 {
		t.Fatalf("free slot with epoch: %+v, %v", s, err)
	}
	if err := EncodeNodeSlot(&base, Header{}, d, body, 0); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("EncodeNodeSlot of a free header = %v", err)
	}
	if err := EncodeNodeSlot(&base, h, NodeDescriptor{BodyBytes: 200}, make([]byte, 200), 0); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("EncodeNodeSlot of a 200-byte inline body = %v", err)
	}
}

func TestNodeLocation(t *testing.T) {
	for _, tc := range []struct {
		id   uint64
		page uint64
		slot int
	}{{0, 2, 0}, {1, 2, 1}, {126, 2, 126}, {127, 3, 0}, {MaxNodeID, 1<<48 - 1, 126}} {
		p, s, ok := NodeLocation(tc.id)
		if !ok || p != tc.page || s != tc.slot {
			t.Errorf("NodeLocation(%d) = %d, %d, %v", tc.id, p, s, ok)
		}
	}
	if _, _, ok := NodeLocation(MaxNodeID + 1); ok {
		t.Error("NodeLocation above MaxNodeID ok")
	}
	if NodeSlotOffset(126) != 32+126*128 {
		t.Error("NodeSlotOffset")
	}
}

func TestNodeImageForms(t *testing.T) {
	spec := goldenSpec(t)
	body, d, _ := AppendNodeBody(nil, &spec)
	prevInline := Header{Stamp: 3, Flags: FlagInUse, UndoPtr: undo.MakePtr(14, 64)}
	prevDyn := Header{Stamp: 3, Flags: FlagInUse | FlagHasDyn}
	ref := makeRunRef(44, 2)
	tests := []struct {
		name    string
		prev    Header
		slot    NodeSlot
		withRun bool
		hasBody bool
		size    int
	}{
		{"inline", prevInline, NodeSlot{Header: prevInline, Desc: d}, false, true, 8 + len(body)},
		{"run kept", prevDyn, NodeSlot{Header: prevDyn, Desc: d, DynRef: ref}, false, false, 16},
		{"run reused", prevDyn, NodeSlot{Header: prevDyn, Desc: d, DynRef: ref}, true, true, 16 + len(body)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			img := AppendNodeImage(nil, tt.slot, body, tt.withRun)
			if len(img) != tt.size || NodeImageBytes(d, tt.prev.Flags, tt.withRun) != tt.size {
				t.Fatalf("image %d B (NodeImageBytes %d), want %d", len(img), NodeImageBytes(d, tt.prev.Flags, tt.withRun), tt.size)
			}
			if binary.LittleEndian.Uint64(img) != d.word() {
				t.Fatal("image does not start with the descriptor")
			}
			ni, err := DecodeNodeImage(tt.prev, img)
			if err != nil {
				t.Fatal(err)
			}
			if ni.HasBody != tt.hasBody || tt.hasBody && !bytes.Equal(ni.Body, body) || ni.Slot.Desc != d || ni.Slot.Header != tt.prev || ni.Slot.DynRef != tt.slot.DynRef {
				t.Fatalf("DecodeNodeImage = %+v", ni)
			}
			// Every truncation and every one-byte extension is refused.
			for n := range len(img) {
				if _, err := DecodeNodeImage(tt.prev, img[:n]); err == nil && (tt.name != "run reused" || n != 16) {
					t.Fatalf("truncated image of %d bytes accepted", n)
				}
			}
			if _, err := DecodeNodeImage(tt.prev, append(img, 0)); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("extended image accepted: %v", err)
			}
		})
	}
	if ni, err := DecodeNodeImage(Header{Epoch: 4}, nil); err != nil || ni.Slot.Header.Epoch != 4 || ni.HasBody {
		t.Fatalf("image of a free slot = %+v, %v", ni, err)
	}
	if _, err := DecodeNodeImage(Header{}, []byte{1}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("non-empty image of a free slot: %v", err)
	}
}

// TestNodeSlotDynPaddingEveryWord checks that a dynamic-run slot with any one
// nonzero word after its dynRef is corrupt: decodeNodeSlotTo checks those
// words as one OR (task 3610), which must miss none of them.
func TestNodeSlotDynPaddingEveryWord(t *testing.T) {
	var base [NodeSlotWords]uint64
	if err := EncodeNodeSlot(&base, Header{Stamp: 5, Flags: FlagInUse | FlagHasDyn}, NodeDescriptor{BodyBytes: 500}, nil, makeRunRef(40, 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeNodeSlot(&base); err != nil {
		t.Fatalf("valid dynamic-run slot: %v", err)
	}
	for i := nodeBodyWord + 1; i < NodeSlotWords; i++ {
		for _, bit := range []uint{0, 63} {
			w := base
			w[i] = 1 << bit
			if _, err := DecodeNodeSlot(&w); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("word %d bit %d set: DecodeNodeSlot = %v, want ErrCorrupt", i, bit, err)
			}
		}
	}
}
