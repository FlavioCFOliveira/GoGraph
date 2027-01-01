package record

// packedchain_test.go — the encodings of packed chains (storage format 1.1
// §10.5, task 3524): the head length rule, the packed ChainRef form, the CHAIN
// run owner kind, and the per-version budget of packed chains.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

func TestPackedHeadBytes(t *testing.T) {
	tests := []struct {
		total uint64
		head  int
		ok    bool
	}{
		{1, 1, true},
		{1025, 1025, true},
		{MaxChainHeadBytes, MaxChainHeadBytes, true},
		{MaxChainHeadBytes + 1, MaxChainHeadBytes + 1, false},
		{ChainPayloadBytes - 1, ChainPayloadBytes - 1, false},
		{ChainPayloadBytes, 0, false},
		{ChainPayloadBytes + 1, 1, true},
		{3*ChainPayloadBytes + 777, 777, true},
		{MaxValueBytes, int(MaxValueBytes % ChainPayloadBytes), MaxValueBytes%ChainPayloadBytes != 0 && MaxValueBytes%ChainPayloadBytes <= MaxChainHeadBytes},
	}
	for _, tt := range tests {
		head, ok := PackedHeadBytes(tt.total)
		if head != tt.head || ok != tt.ok {
			t.Errorf("PackedHeadBytes(%d) = %d, %v; want %d, %v", tt.total, head, ok, tt.head, tt.ok)
		}
	}
}

func TestPackedChainRefForm(t *testing.T) {
	run := makeRunRef(40, 3)
	good := []ChainRef{
		{Ptr: run, Total: 1740},
		{Ptr: run, Total: 2*ChainPayloadBytes + 5},
		{Ptr: makeRunRef(41, 0), Total: MaxChainHeadBytes},
	}
	for _, r := range good {
		got, err := DecodeChainRef(AppendChainRef(nil, r))
		if err != nil || got != r || !got.Packed() {
			t.Errorf("DecodeChainRef(%+v) = %+v, %v (packed %v)", r, got, err, got.Packed())
		}
	}
	bad := []ChainRef{
		{Ptr: run, Total: 0},
		{Ptr: run, Total: ChainPayloadBytes},           // no head
		{Ptr: run, Total: MaxChainHeadBytes + 1},       // head too long for a run
		{Ptr: run, Total: MaxValueBytes + 1},           // too long
		{Ptr: PagePtr(40<<16 | 72), Total: 1740},       // not a unit start
		{Ptr: PagePtr(40<<16 | 32), Total: 1740},       // inside the bitmap
		{Ptr: PagePtr(2<<16 | 64), Total: 1740},        // a space-map page
		{Ptr: PagePtr(40<<16 | 64 + 255*64), Total: 9}, // beyond the last unit
	}
	for _, r := range bad {
		if _, err := DecodeChainRef(AppendChainRef(nil, r)); !errors.Is(err, ErrCorrupt) {
			t.Errorf("DecodeChainRef(%+v) = %v, want ErrCorrupt", r, err)
		}
	}
	if (ChainRef{Ptr: PagePtr(20 << 16), Total: 9}).Packed() {
		t.Error("a whole-page chain reports Packed")
	}
}

func TestRunHeaderOwnerKinds(t *testing.T) {
	for _, k := range []OwnerKind{OwnerNode, OwnerRel, OwnerChain} {
		h := runHeader{owner: 9, units: RunUnits(100), payload: 100, kind: k}
		w := h.words()
		got, err := decodeRunHeader(w[0], w[1], 0)
		if err != nil || got != h {
			t.Errorf("kind %d: decodeRunHeader = %+v, %v", k, got, err)
		}
	}
	h := runHeader{owner: 9, units: RunUnits(100), payload: 100, kind: 4}
	w := h.words()
	if _, err := decodeRunHeader(w[0], w[1], 0); !errors.Is(err, ErrCorrupt) {
		t.Errorf("owner kind 4 decoded: %v", err)
	}
	var img DynPageImage
	img.Reset(40)
	if _, ok := img.AddRun(9, OwnerChain, make([]byte, 200)); !ok {
		t.Error("DynPageImage refused a CHAIN run")
	}
	if _, ok := img.AddRun(9, 4, make([]byte, 200)); ok {
		t.Error("DynPageImage took a run of an unknown owner kind")
	}
}

// fakeSpiller spills every value to a reference whose form alternates between
// packed and whole-page.
type fakeSpiller struct{ n int }

func (s *fakeSpiller) SpillValue(_ context.Context, data []byte) (ChainRef, error) {
	s.n++
	if s.n%2 == 1 {
		return ChainRef{Ptr: makeRunRef(50, s.n), Total: uint64(len(data))}, nil
	}
	return ChainRef{Ptr: PagePtr(uint64(60+s.n) << 16), Total: uint64(len(data))}, nil
}

func TestCountPackedChainsAndBudget(t *testing.T) {
	ctx := context.Background()
	big := value.StringValue(string(make([]byte, 2000)))
	props := []Prop{{Key: 1, Value: big}, {Key: 2, Value: value.Int64Value(4)}, {Key: 3, Value: big}, {Key: 4, Value: big}}
	block, err := EncodeProps(ctx, nil, props, &fakeSpiller{})
	if err != nil {
		t.Fatal(err)
	}
	n, err := CountPackedChains(block)
	if err != nil || n != 2 {
		t.Fatalf("CountPackedChains = %d, %v; want 2", n, err)
	}
	if b := PackBudget(block); b != MaxPackedChains-2 {
		t.Fatalf("PackBudget = %d, want %d", b, MaxPackedChains-2)
	}
	if b := PackBudget(nil); b != MaxPackedChains {
		t.Fatalf("PackBudget(nil) = %d, want %d", b, MaxPackedChains)
	}
	if b := PackBudget([]byte{0xFF}); b != 0 {
		t.Fatalf("PackBudget of a malformed block = %d, want 0", b)
	}
	// A budget-limited ChainTx stops asking for packed chains once spent;
	// without a store it fails as before.
	ct := &ChainTx{Keeps: block}
	if _, err := ct.SpillValue(ctx, []byte{1}); !errors.Is(err, ErrNoChainStore) {
		t.Fatalf("SpillValue without a store = %v", err)
	}
}
