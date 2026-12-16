package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestDenseKeyAndEntryGolden(t *testing.T) {
	k := DenseKey{Type: 0xABCD, Dir: DirIn, Nbr: 77, RelID: 88}
	enc := k.AppendKey(nil)
	// §12.10: w0 = type << 2 | dirCode, w1 = nbr, w2 = relID, LE words.
	want := append(append(le64b(0xABCD<<2|2), le64b(77)...), le64b(88)...)
	if !bytes.Equal(enc, want) {
		t.Fatalf("dense key = %x, want %x", enc, want)
	}
	var arr [DenseKeyBytes]byte
	k.put(&arr)
	if !bytes.Equal(arr[:], want) {
		t.Fatal("put and AppendKey disagree")
	}
	if d, err := DecodeDenseKey(enc); err != nil || d != k {
		t.Fatalf("DecodeDenseKey = %+v, %v", d, err)
	}
	h := Header{Stamp: mvcc.TxIDBase | 9, CID: 3, Flags: FlagInUse | FlagInserted}
	for _, wc := range []bool{false, true} {
		e := DenseEntry{Header: h, Key: k}
		if wc {
			e.Weight = math.Float64bits(2.5)
		}
		v := e.AppendValue(nil, wc)
		if len(v) != denseValueBytes(wc) || len(enc)+len(v) != map[bool]int{false: 48, true: 56}[wc] {
			t.Fatalf("entry width %d, want §2.1 48/56", len(enc)+len(v))
		}
		got, err := DecodeDenseEntry(enc, v, 1, wc)
		if err != nil || got != e {
			t.Fatalf("DecodeDenseEntry = %+v, %v", got, err)
		}
		if _, err := DecodeDenseEntry(enc, v, 1, !wc); !errors.Is(err, ErrCorrupt) {
			t.Fatal("value of the other weight-copy width accepted")
		}
	}
}

func TestDenseRejectionsAndRanges(t *testing.T) {
	h := Header{Stamp: 5, Flags: FlagInUse}
	v := (&DenseEntry{Header: h}).AppendValue(nil, false)
	keys := map[string][]byte{
		"dir 3":         append(append(le64b(5<<2|3), le64b(1)...), le64b(1)...),
		"type 33 bits":  append(append(le64b(1<<34), le64b(1)...), le64b(1)...),
		"short":         make([]byte, 23),
		"long":          make([]byte, 25),
		"loop of other": append(append(le64b(5<<2|1), le64b(2)...), le64b(1)...),
	}
	for name, k := range keys {
		if _, err := DecodeDenseEntry(k, v, 1, false); !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: %v", name, err)
		}
	}
	key := DenseKey{Type: 5, Dir: DirOut, Nbr: 1, RelID: 1}.AppendKey(nil)
	for name, hh := range map[string]Header{
		"free":      {},
		"has dyn":   {Stamp: 1, Flags: FlagInUse | FlagHasDyn},
		"has dense": {Stamp: 1, Flags: FlagInUse | FlagHasDense},
		"epoch":     {Stamp: 1, Flags: FlagInUse, Epoch: 1},
		"aborted":   {Stamp: mvcc.AbortedTS, Flags: FlagInUse},
	} {
		if _, err := DecodeDenseEntry(key, (&DenseEntry{Header: hh}).AppendValue(nil, false), 1, false); !errors.Is(err, ErrCorrupt) {
			t.Errorf("header %s accepted: %v", name, err)
		}
	}
	// Ranges of §12.10: OUT [t<<2|0, t<<2|1], IN [t<<2|1, t<<2|2], BOTH [t<<2|0, t<<2|2], half-open above.
	for _, tc := range []struct {
		dir    Direction
		lo, hi uint64
	}{{Outgoing, 7 << 2, 7<<2 | 2}, {Incoming, 7<<2 | 1, 7<<2 | 3}, {Both, 7 << 2, 7<<2 | 3}} {
		lo, hi, ok := DenseTypeRange(7, tc.dir)
		if !ok || binary.LittleEndian.Uint64(lo[:]) != tc.lo || binary.LittleEndian.Uint64(hi[:]) != tc.hi {
			t.Errorf("DenseTypeRange(7, %d) = %x..%x", tc.dir, lo, hi)
		}
	}
	lo, hi := DenseNbrRange(7, DirOut, math.MaxUint64)
	if binary.LittleEndian.Uint64(lo[8:]) != math.MaxUint64 || binary.LittleEndian.Uint64(hi[:]) != 7<<2|1 {
		t.Errorf("DenseNbrRange at the max neighbour = %x..%x", lo, hi)
	}
}

// specRelSlot lays out a §9.1 slot from its fields.
func specRelSlot(h Header, src, dst uint64, ty uint32, propBytes uint16, relFlags, wBytes uint8, tail [16]byte) [RelSlotWords]uint64 {
	var b [RelSlotBytes]byte
	for i, w := range h.Words() {
		binary.LittleEndian.PutUint64(b[8*i:], w)
	}
	binary.LittleEndian.PutUint64(b[24:], src)
	binary.LittleEndian.PutUint64(b[32:], dst)
	binary.LittleEndian.PutUint32(b[40:], ty)
	binary.LittleEndian.PutUint16(b[44:], propBytes)
	b[46], b[47] = relFlags, wBytes
	copy(b[48:], tail[:])
	var w [RelSlotWords]uint64
	for i := range w {
		w[i] = binary.LittleEndian.Uint64(b[8*i:])
	}
	return w
}

func TestRelSlotGoldenVectors(t *testing.T) {
	h := Header{Stamp: 9, CID: 2, Flags: FlagInUse | FlagInserted, Epoch: 1}
	props := []byte{1, 4, 1}
	tests := []struct {
		name string
		we   pagefile.WeightEncoding
		w    []byte
		tail [16]byte
		pb   uint16
		wb   uint8
	}{
		{"weightless", pagefile.WeightEncoding{}, nil, [16]byte{1, 4, 1}, 3, 0},
		{"fixed 4", pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 4}, []byte{0xA, 0xB, 0xC, 0xD},
			[16]byte{0xA, 0xB, 0xC, 0xD, 0, 0, 0, 0, 1, 4, 1}, 3, 4},
		{"codec 2", pagefile.WeightEncoding{Kind: pagefile.WeightCodec}, []byte{0xEE, 0xFF},
			[16]byte{2, 0xEE, 0xFF, 1, 4, 1}, 3, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var img RelSlotImage
			s := RelSlotSpec{Header: h, Src: 10, Dst: 11, Type: 0x01020304, Weight: tt.w, Props: props}
			if err := EncodeRelSlot(tt.we, &s, nil, &img); err != nil {
				t.Fatal(err)
			}
			want := specRelSlot(h, 10, 11, 0x01020304, tt.pb, 0, tt.wb, tt.tail)
			if img.InRun || img.Words != want {
				t.Fatalf("slot words = %#x\nwant (§9.1)  %#x", img.Words, want)
			}
			rs, err := DecodeRelSlot(&img.Words, tt.we)
			if err != nil {
				t.Fatal(err)
			}
			w, p, ch, err := relSplit(&rs, nil, tt.we)
			if err != nil || !bytes.Equal(w, tt.w) || !bytes.Equal(p, props) || !ch.Ptr.IsNull() {
				t.Fatalf("relSplit = %x, %x, %+v, %v", w, p, ch, err)
			}
		})
	}
}

// TestRelSlotRoundTripEveryWeightEncoding covers none, fixed(1..16) with and
// without copy, and codec, each with an inline, a run and a chained property
// area (§9.1, §9.2).
func TestRelSlotRoundTripEveryWeightEncoding(t *testing.T) {
	encs := []pagefile.WeightEncoding{{Kind: pagefile.WeightNone}, {Kind: pagefile.WeightCodec}}
	for w := uint8(1); w <= 16; w++ {
		encs = append(encs, pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: w})
		if w <= 8 {
			encs = append(encs, pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: w, Copy: true})
		}
	}
	chain := ChainRef{Ptr: PagePtr(77 << 16), Total: PropBlockMaxBytes + 1}
	blocks := map[string][]byte{"empty": nil, "small": {1, 4, 1}, "max": bytes.Repeat([]byte{7}, PropBlockMaxBytes)}
	weights := func(we pagefile.WeightEncoding) [][]byte {
		switch we.Kind {
		case pagefile.WeightFixed:
			return [][]byte{bytes.Repeat([]byte{0x5A}, int(we.Width))}
		case pagefile.WeightCodec:
			return [][]byte{nil, {1}, bytes.Repeat([]byte{3}, 15), bytes.Repeat([]byte{4}, MaxRelWeightBytes)}
		}
		return [][]byte{nil}
	}
	h := Header{Stamp: 3, Flags: FlagInUse}
	for _, we := range encs {
		if !we.Valid() {
			t.Fatalf("test encoding %+v invalid", we)
		}
		for _, wgt := range weights(we) {
			for name, props := range blocks {
				for _, chained := range []bool{false, true} {
					s := RelSlotSpec{Header: h, Src: 1, Dst: 1, Type: 4, Weight: wgt, Props: props}
					if chained {
						if name != "empty" {
							continue
						}
						s.PropsChain = chain
					}
					var img RelSlotImage
					if err := EncodeRelSlot(we, &s, nil, &img); err != nil {
						t.Fatalf("%+v w%d %s chained=%v: %v", we, len(wgt), name, chained, err)
					}
					if img.InRun {
						img.SetRun(makeRunRef(90, 1))
					}
					rs, err := DecodeRelSlot(&img.Words, we)
					if err != nil {
						t.Fatalf("%+v w%d %s chained=%v: DecodeRelSlot: %v", we, len(wgt), name, chained, err)
					}
					if rs.Header.Has(FlagHasDyn) != img.InRun || rs.Src != 1 || rs.Type != 4 || !rs.Loop() {
						t.Fatalf("decoded slot %+v", rs)
					}
					w, p, ch, err := relSplit(&rs, img.Body, we)
					if err != nil || !bytes.Equal(w, wgt) || !bytes.Equal(p, props) || ch != map[bool]ChainRef{true: chain}[chained] {
						t.Fatalf("%+v w%d %s chained=%v: relSplit = w%d p%d %+v, %v", we, len(wgt), name, chained, len(w), len(p), ch, err)
					}
					// The slot-held copy of a fixed weight of at most 8 bytes (§9.1 [56,64)).
					if img.InRun && we.Kind == pagefile.WeightFixed && we.Width <= 8 && img.Words[relTailWord+1] != CopiedWeight(wgt) {
						t.Fatal("run record does not keep the narrow fixed weight in word 7")
					}
					// Before-image round trip (§13.3 bytes 24–63).
					// The image carries bytes 24–63; the header is the record's prevHeader.
					ri, err := DecodeRelImage(rs.Header, AppendRelImage(nil, &img.Words), we)
					if err != nil || ri.Slot != rs {
						t.Fatalf("DecodeRelImage = %+v, %v", ri.Slot, err)
					}
				}
			}
		}
	}
}

func TestRelSlotRefusals(t *testing.T) {
	fixed4 := pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 4}
	h := Header{Stamp: 1, Flags: FlagInUse}
	var img RelSlotImage
	for name, tc := range map[string]struct {
		we   pagefile.WeightEncoding
		s    RelSlotSpec
		want error
	}{
		"free header":         {fixed4, RelSlotSpec{Weight: []byte{1, 2, 3, 4}}, ErrInvalidRel},
		"src above max":       {fixed4, RelSlotSpec{Header: h, Src: MaxNodeID + 1, Weight: []byte{1, 2, 3, 4}}, ErrInvalidRel},
		"fixed width 3":       {fixed4, RelSlotSpec{Header: h, Weight: []byte{1, 2, 3}}, ErrInvalidRel},
		"weight on none":      {pagefile.WeightEncoding{}, RelSlotSpec{Header: h, Weight: []byte{1}}, ErrInvalidRel},
		"codec too long":      {pagefile.WeightEncoding{Kind: pagefile.WeightCodec}, RelSlotSpec{Header: h, Weight: make([]byte, MaxRelWeightBytes+1)}, ErrRelBodyTooLarge},
		"block above max":     {pagefile.WeightEncoding{}, RelSlotSpec{Header: h, Props: make([]byte, PropBlockMaxBytes+1)}, ErrInvalidRel},
		"chain below max":     {pagefile.WeightEncoding{}, RelSlotSpec{Header: h, PropsChain: ChainRef{Ptr: PagePtr(9 << 16), Total: PropBlockMaxBytes}}, ErrInvalidRel},
		"chain and block too": {pagefile.WeightEncoding{}, RelSlotSpec{Header: h, Props: []byte{1}, PropsChain: ChainRef{Ptr: PagePtr(9 << 16), Total: 5000}}, ErrInvalidRel},
	} {
		if err := EncodeRelSlot(tc.we, &tc.s, nil, &img); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if MaxRelWeightBytes != 14078 {
		t.Fatalf("MaxRelWeightBytes = %d, want 14078 (§2.2, D542)", MaxRelWeightBytes)
	}
}

func TestRelSlotDecoderRejections(t *testing.T) {
	fixed4 := pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 4}
	h := Header{Stamp: 1, Flags: FlagInUse}
	var img RelSlotImage
	if err := EncodeRelSlot(fixed4, &RelSlotSpec{Header: h, Src: 2, Dst: 3, Weight: []byte{1, 2, 3, 4}, Props: []byte{1, 4, 1}}, nil, &img); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		we   pagefile.WeightEncoding
		mut  func(w *[RelSlotWords]uint64)
	}{
		{"width differs from store", pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8}, func(*[RelSlotWords]uint64) {}},
		{"store weightless", pagefile.WeightEncoding{}, func(*[RelSlotWords]uint64) {}},
		{"dense flag", fixed4, func(w *[RelSlotWords]uint64) { w[2] |= uint64(FlagHasDense) << 32 }},
		{"src above max", fixed4, func(w *[RelSlotWords]uint64) { w[relSrcWord] = MaxNodeID + 1 }},
		{"reserved rel flag", fixed4, func(w *[RelSlotWords]uint64) { w[relInfoWord] |= 1 << 50 }},
		{"W_IN_BODY inline", fixed4, func(w *[RelSlotWords]uint64) { w[relInfoWord] |= 1 << 48 }},
		{"weight padding", fixed4, func(w *[RelSlotWords]uint64) { w[relTailWord] |= 1 << 40 }},
		{"props beyond tail", fixed4, func(w *[RelSlotWords]uint64) { w[relInfoWord] = w[relInfoWord]&^(0xFFFF<<32) | 9<<32 }},
		{"bytes after props", fixed4, func(w *[RelSlotWords]uint64) { w[relTailWord+1] |= 1 << 56 }},
		{"chain flag with 3-byte area", fixed4, func(w *[RelSlotWords]uint64) { w[relInfoWord] |= 2 << 48 }},
		{"dyn with inline props", fixed4, func(w *[RelSlotWords]uint64) { w[2] |= uint64(FlagHasDyn) << 32 }},
		{"free slot with endpoints", fixed4, func(w *[RelSlotWords]uint64) { w[0], w[1], w[2] = 0, 0, 0 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := img.Words
			tt.mut(&w)
			if _, err := DecodeRelSlot(&w, tt.we); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DecodeRelSlot = %v, want ErrCorrupt", err)
			}
		})
	}
	// Codec weight whose length runs past the 16-byte tail.
	var tail [16]byte
	tail[0] = 16
	w := specRelSlot(h, 1, 1, 1, 0, 0, 0, tail)
	if _, err := DecodeRelSlot(&w, pagefile.WeightEncoding{Kind: pagefile.WeightCodec}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("codec weight beyond the slot: %v", err)
	}
	if _, err := DecodeRelImage(h, make([]byte, 39), fixed4); !errors.Is(err, ErrCorrupt) {
		t.Fatal("39-byte relationship image accepted")
	}
	if _, err := DecodeRelImage(Header{}, make([]byte, 40), fixed4); !errors.Is(err, ErrCorrupt) {
		t.Fatal("image of a free slot accepted")
	}
}

type fixedCodec struct{ w int }

func (c fixedCodec) Encode(buf []byte, _ float64) ([]byte, error) {
	return append(buf, make([]byte, c.w)...), nil
}
func (c fixedCodec) FixedWidth() int { return c.w }

type lyingCodec struct{}

func (lyingCodec) Encode(buf []byte, _ float64) ([]byte, error) { return append(buf, 1, 2), nil }
func (lyingCodec) FixedWidth() int                              { return 3 }

type varCodec struct{}

func (varCodec) Encode(buf []byte, _ float64) ([]byte, error) { return append(buf, 1), nil }

func TestDetectWeightEncoding(t *testing.T) {
	tests := []struct {
		name  string
		codec WeightEncoder[float64]
		mode  WeightCopy
		want  pagefile.WeightEncoding
		err   bool
	}{
		{"nil", nil, WeightCopyDefault, pagefile.WeightEncoding{Kind: pagefile.WeightNone}, false},
		{"nil copy on", nil, WeightCopyOn, pagefile.WeightEncoding{}, true},
		{"fixed 8 default copies", fixedCodec{8}, WeightCopyDefault, pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8, Copy: true}, false},
		{"fixed 8 off", fixedCodec{8}, WeightCopyOff, pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 8}, false},
		{"fixed 16 default", fixedCodec{16}, WeightCopyDefault, pagefile.WeightEncoding{Kind: pagefile.WeightFixed, Width: 16}, false},
		{"fixed 16 copy on", fixedCodec{16}, WeightCopyOn, pagefile.WeightEncoding{}, true},
		{"fixed 0 is codec", fixedCodec{0}, WeightCopyDefault, pagefile.WeightEncoding{Kind: pagefile.WeightCodec}, false},
		{"fixed 17 is codec", fixedCodec{17}, WeightCopyDefault, pagefile.WeightEncoding{Kind: pagefile.WeightCodec}, false},
		{"lying width", lyingCodec{}, WeightCopyDefault, pagefile.WeightEncoding{}, true},
		{"variable", varCodec{}, WeightCopyDefault, pagefile.WeightEncoding{Kind: pagefile.WeightCodec}, false},
		{"bad mode", varCodec{}, WeightCopy(9), pagefile.WeightEncoding{}, true},
	}
	for _, tt := range tests {
		got, err := DetectWeightEncoding(tt.codec, tt.mode)
		if (err != nil) != tt.err || !tt.err && got != tt.want {
			t.Errorf("%s: %+v, %v; want %+v err=%v", tt.name, got, err, tt.want, tt.err)
		}
	}
	if CopiedWeight([]byte{1, 2}) != 0x0201 || CopiedWeight(make([]byte, 9)) != 0 {
		t.Fatal("CopiedWeight zero-padding")
	}
}
