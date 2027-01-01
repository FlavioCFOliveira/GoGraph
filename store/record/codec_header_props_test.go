package record

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"testing/quick"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestRecordHeaderGoldenVector pins §7.1: word 2 = cid | flags<<32 | epoch<<40.
func TestRecordHeaderGoldenVector(t *testing.T) {
	h := Header{Stamp: 0x8000_0000_0000_0042, UndoPtr: undo.MakePtr(5, 64), CID: 0x01020304, Flags: FlagInUse | FlagHasDyn, Epoch: 0xABCDEF}
	w := h.Words()
	want := [3]uint64{0x8000_0000_0000_0042, 5<<16 | 64, 0xABCDEF_09_01020304}
	if w != want {
		t.Fatalf("Words = %#x, want %#x", w, want)
	}
	var b [24]byte
	for i, v := range w {
		binary.LittleEndian.PutUint64(b[8*i:], v)
	}
	if b[16] != 0x04 || b[19] != 0x01 || b[20] != 0x09 || b[21] != 0xEF || b[23] != 0xAB {
		t.Fatalf("byte layout %x does not match §7.1 offsets 16 cid, 20 flags, 21 epoch", b)
	}
	if HeaderFromWords(w) != h {
		t.Fatalf("HeaderFromWords = %+v", HeaderFromWords(w))
	}
}

func TestRecordHeaderRoundTripProperty(t *testing.T) {
	f := func(stamp, ptr uint64, cid uint32, flags uint8, epoch uint32) bool {
		h := Header{Stamp: stamp, UndoPtr: undo.Ptr(ptr), CID: cid, Flags: Flags(flags), Epoch: epoch & MaxEpoch}
		return HeaderFromWords(h.Words()) == h
	}
	if err := quick.Check(f, &quick.Config{MaxCount: 2000}); err != nil {
		t.Fatal(err)
	}
	if got := (Header{Epoch: MaxEpoch + 5}).Words()[2] >> 40; got != 4 {
		t.Fatalf("epoch is not truncated to 24 bits: %#x", got)
	}
	if NextEpoch(MaxEpoch) != 0 || NextEpoch(7) != 8 {
		t.Fatal("NextEpoch wrap")
	}
}

func TestRecordHeaderValidate(t *testing.T) {
	tests := []struct {
		name string
		h    Header
		ok   bool
	}{
		{"free zero", Header{}, true},
		{"free keeps epoch", Header{Epoch: 9}, true},
		{"free with stamp", Header{Stamp: 1}, false},
		{"free with cid", Header{CID: 1}, false},
		{"free with deleted flag", Header{Flags: FlagDeleted}, false},
		{"in use", Header{Stamp: 5, Flags: FlagInUse, CID: 1}, true},
		{"in use txid", Header{Stamp: mvcc.TxIDBase | 3, Flags: FlagInUse}, true},
		{"aborted marker", Header{Stamp: mvcc.AbortedTS, Flags: FlagInUse}, false},
		{"reserved flag", Header{Flags: FlagInUse | 1<<5}, false},
		{"undo ptr ok", Header{Flags: FlagInUse, UndoPtr: undo.MakePtr(12, 64)}, true},
		{"undo ptr in page header", Header{Flags: FlagInUse, UndoPtr: undo.MakePtr(12, 56)}, false},
		{"undo ptr unaligned", Header{Flags: FlagInUse, UndoPtr: undo.MakePtr(12, 68)}, false},
		{"undo ptr page 0", Header{Flags: FlagInUse, UndoPtr: undo.MakePtr(0, 64)}, false},
	}
	for _, tt := range tests {
		err := tt.h.Validate()
		if (err == nil) != tt.ok || err != nil && !errors.Is(err, ErrCorrupt) {
			t.Errorf("%s: Validate = %v, want ok=%v", tt.name, err, tt.ok)
		}
	}
	// An epoch above 24 bits can only come from a caller; Validate refuses it.
	if (Header{Flags: FlagInUse, Epoch: MaxEpoch + 1}).Validate() == nil {
		t.Error("epoch above 24 bits accepted")
	}
}

func TestPagePtrAndChainRef(t *testing.T) {
	p, ok := MakePagePtr(1<<48-1, 16383)
	if !ok || p.Page() != 1<<48-1 || p.Offset() != 16383 || uint64(p) != (1<<48-1)<<16|16383 {
		t.Fatalf("MakePagePtr max = %#x, %v", uint64(p), ok)
	}
	if _, ok := MakePagePtr(1<<48, 0); ok {
		t.Fatal("49-bit page accepted")
	}
	if _, ok := MakePagePtr(5, 16384); ok {
		t.Fatal("offset PageSize accepted")
	}
	ref := ChainRef{Ptr: PagePtr(20 << 16), Total: 5000}
	enc := AppendChainRef([]byte{9}, ref)
	want := append([]byte{9}, append(le64b(20<<16), le64b(5000)...)...)
	if !bytes.Equal(enc, want) {
		t.Fatalf("AppendChainRef = %x, want %x", enc, want)
	}
	got, err := DecodeChainRef(enc[1:])
	if err != nil || got != ref {
		t.Fatalf("DecodeChainRef = %+v, %v", got, err)
	}
	bad := []ChainRef{
		{Ptr: 0, Total: 1},
		{Ptr: PagePtr(20<<16 | 8), Total: 1}, // offset not 0
		{Ptr: PagePtr(2 << 16), Total: 1},    // props.bin space-map page
		{Ptr: PagePtr(1 << 16), Total: 1},    // meta page
		{Ptr: PagePtr(20 << 16), Total: 0},
		{Ptr: PagePtr(20 << 16), Total: MaxValueBytes + 1},
	}
	for _, r := range bad {
		if _, err := DecodeChainRef(AppendChainRef(nil, r)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("DecodeChainRef(%+v) = %v, want ErrCorrupt", r, err)
		}
	}
	if _, err := DecodeChainRef(make([]byte, 15)); !errors.Is(err, ErrCorrupt) {
		t.Fatal("short chain reference accepted")
	}
}

func TestPropBlockRoundTripAndSpill(t *testing.T) {
	ctx := context.Background()
	vals := sampleValues(t)
	props := make([]Prop, len(vals))
	for i, v := range vals {
		props[i] = Prop{Key: uint32(i*3 + 1), Value: v}
	}
	props[len(props)-1].Key = 1 << 31 // a key needing a 5-byte uvarint
	mc := newMemChains()
	block, err := EncodeProps(ctx, []byte{0xAA}, props, mc)
	if err != nil {
		t.Fatal(err)
	}
	if block[0] != 0xAA {
		t.Fatal("EncodeProps overwrote dst")
	}
	block = block[1:]
	got, err := DecodeProps(ctx, block, 77, mc, nil)
	if err != nil || len(got) != len(props) {
		t.Fatalf("DecodeProps = %d props, %v", len(got), err)
	}
	spilled := 0
	it := NewPropIter(block)
	for i := 0; it.Next(); i++ {
		e := it.Entry()
		if e.Key != props[i].Key || !valEq(got[i].Value, props[i].Value) {
			t.Fatalf("prop %d: key %d value mismatch", i, e.Key)
		}
		enc, _ := AppendValue(nil, props[i].Value)
		if big := len(enc) > BigValueBytes; big != e.OutOfLine {
			t.Fatalf("prop %d (%d B VE1): OutOfLine = %v (§8.4 threshold %d)", i, len(enc), e.OutOfLine, BigValueBytes)
		}
		if e.OutOfLine {
			spilled++
			if e.Chain.Total != uint64(len(enc)-1) {
				t.Fatalf("spilled chain holds %d B, want the value bytes without kind (%d)", e.Chain.Total, len(enc)-1)
			}
		}
	}
	if it.Err() != nil || spilled < 3 {
		t.Fatalf("iteration err %v, %d spilled values (want the 3 large ones)", it.Err(), spilled)
	}
	// Without a loader, out-of-line values fail typed; without a spiller,
	// encoding them does too.
	if _, err := DecodeProps(ctx, block, 77, nil, nil); !errors.Is(err, ErrNoChainStore) {
		t.Fatalf("DecodeProps without loader = %v", err)
	}
	if out, err := EncodeProps(ctx, []byte{1}, props, nil); !errors.Is(err, ErrNoChainStore) || len(out) != 1 {
		t.Fatalf("EncodeProps without spiller = %v", err)
	}
	if _, err := EncodeProps(ctx, nil, []Prop{{Key: 2, Value: value.BoolValue(true)}, {Key: 2, Value: value.BoolValue(true)}}, nil); !errors.Is(err, ErrInvalidProps) {
		t.Fatalf("duplicate keys = %v", err)
	}
	e, found, err := FindProp(block, props[3].Key)
	if err != nil || !found || e.Key != props[3].Key {
		t.Fatalf("FindProp = %+v, %v, %v", e, found, err)
	}
	if _, found, err := FindProp(block, 2); found || err != nil {
		t.Fatalf("FindProp(absent) = %v, %v", found, err)
	}
}

func TestPropBlockGoldenAndAccessors(t *testing.T) {
	ctx := context.Background()
	block, err := EncodeProps(ctx, nil, []Prop{
		{Key: 1, Value: value.Int64Value(-2)},
		{Key: 200, Value: value.StringValue("ab")},
		{Key: 201, Value: value.Float64Value(1.5)},
		{Key: 202, Value: value.BoolValue(true)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// §8.4: keyID uvarint + VE1.
	want := []byte{1, 2, 0x03, 0xC8, 0x01, 1, 2, 'a', 'b', 0xC9, 0x01, 3, 0, 0, 0, 0, 0, 0, 0xF8, 0x3F, 0xCA, 0x01, 4, 1}
	if !bytes.Equal(block, want) {
		t.Fatalf("block = %x, want %x", block, want)
	}
	it := NewPropIter(block)
	var n int
	for it.Next() {
		e := it.Entry()
		switch e.Key {
		case 1:
			if v, ok := e.Int64(); !ok || v != -2 {
				t.Fatal("Int64 accessor")
			}
		case 200:
			if v, ok := e.Text(); !ok || string(v) != "ab" {
				t.Fatal("Text accessor")
			}
		case 201:
			if v, ok := e.Float64(); !ok || v != 1.5 {
				t.Fatal("Float64 accessor")
			}
		case 202:
			if v, ok := e.Bool(); !ok || !v {
				t.Fatal("Bool accessor")
			}
		}
		n++
	}
	if n != 4 || it.Err() != nil {
		t.Fatalf("%d entries, %v", n, it.Err())
	}
	if per := allocBytesPer(50, func() {
		it := NewPropIter(block)
		for it.Next() {
		}
	}); per != 0 {
		t.Fatalf("PropIter allocates %d B per walk", per)
	}
}

func TestPropBlockRejections(t *testing.T) {
	ref := AppendChainRef(nil, ChainRef{Ptr: PagePtr(30 << 16), Total: BigValueBytes})
	small := AppendChainRef(nil, ChainRef{Ptr: PagePtr(30 << 16), Total: BigValueBytes - 1})
	tests := []struct {
		name  string
		block []byte
	}{
		{"keys out of order", []byte{2, 4, 1, 1, 4, 1}},
		{"duplicate key", []byte{1, 4, 1, 1, 4, 1}},
		{"key above u32", append(binary.AppendUvarint(nil, 1<<32), 4, 1)},
		{"missing value", []byte{1}},
		{"unknown kind", []byte{1, 0x0A, 0}},
		{"truncated value", []byte{1, 1, 5, 'a'}},
		{"out-of-line short reference", []byte{1, 0x81, 0, 0}},
		{"out-of-line below threshold", append([]byte{1, 0x81}, small...)},
		{"zero padding as an entry", []byte{1, 4, 1, 0, 0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			it := NewPropIter(tt.block)
			for it.Next() {
			}
			if !errors.Is(it.Err(), ErrCorrupt) {
				t.Fatalf("PropIter err = %v, want ErrCorrupt", it.Err())
			}
			if _, err := DecodeProps(context.Background(), tt.block, 1, newMemChains(), nil); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DecodeProps = %v, want ErrCorrupt", err)
			}
		})
	}
	// The smallest out-of-line value (Total = BigValueBytes) is accepted.
	it := NewPropIter(append([]byte{1, 0x81}, ref...))
	if !it.Next() || !it.Entry().OutOfLine || it.Err() != nil {
		t.Fatalf("out-of-line at the threshold refused: %v", it.Err())
	}
	if !NeedsBlockChain(PropBlockMaxBytes+1) || NeedsBlockChain(PropBlockMaxBytes) {
		t.Fatal("NeedsBlockChain threshold")
	}
}
