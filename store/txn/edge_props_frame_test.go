package txn

// edge_props_frame_test.go — the OpSetEdgePropertiesByHandle record (rmp
// #3154): which runs of by-handle property sets the commit encoder coalesces,
// where it splits them, and how an op index maps to its frame.
//
// Layer: short.

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

type propOp = Op[string, float64]

func setProp(src, dst string, handle uint64, key string, v lpg.PropertyValue) propOp {
	return propOp{Kind: OpSetEdgePropertyByHandle, Src: src, Dst: dst, Handle: handle, Key: key, Value: v}
}

// TestEdgePropertiesRun_Boundaries pins when a run is coalesced and how many
// ops one frame carries.
func TestEdgePropertiesRun_Boundaries(t *testing.T) {
	t.Parallel()
	small := lpg.Int64Value(1)
	big := func(n int) lpg.PropertyValue { return lpg.StringValue(strings.Repeat("v", n)) }
	label := propOp{Kind: OpSetEdgeLabelByHandle, Src: "a", Dst: "b", Handle: 1, Label: "R"}
	cases := []struct {
		name string
		ops  []propOp
		want int // ops carried by the first frame; 0 = written as a single op
	}{
		{"single property", []propOp{setProp("a", "b", 1, "k", small)}, 0},
		{"two properties of one relationship", []propOp{setProp("a", "b", 1, "k", small), setProp("a", "b", 1, "l", small)}, 2},
		{"run ends at another kind", []propOp{setProp("a", "b", 1, "k", small), setProp("a", "b", 1, "l", small), setProp("a", "b", 1, "m", small), label}, 3},
		{"different handle", []propOp{setProp("a", "b", 1, "k", small), setProp("a", "b", 2, "k", small)}, 0},
		{"different source", []propOp{setProp("a", "b", 1, "k", small), setProp("x", "b", 1, "k", small)}, 0},
		{"different destination", []propOp{setProp("a", "b", 1, "k", small), setProp("a", "x", 1, "k", small)}, 0},
		{"interleaved relationships", []propOp{setProp("a", "b", 1, "k", small), setProp("a", "b", 2, "k", small), setProp("a", "b", 1, "l", small)}, 0},
		{"not a property op", []propOp{label, setProp("a", "b", 1, "k", small)}, 0},
		{"split at 64 KiB", []propOp{setProp("a", "b", 1, "k", big(30<<10)), setProp("a", "b", 1, "l", big(30<<10)), setProp("a", "b", 1, "m", big(30<<10))}, 2},
		{"first entry over 64 KiB", []propOp{setProp("a", "b", 1, "k", big(70<<10)), setProp("a", "b", 1, "l", small)}, 0},
		{"second entry over 64 KiB", []propOp{setProp("a", "b", 1, "k", small), setProp("a", "b", 1, "l", big(70<<10))}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, n, err := encodeEdgePropertiesRunV3Into(nil, tc.ops, 7, NewStringCodec(), maxSnapshotValueLen)
			if err != nil {
				t.Fatal(err)
			}
			if n != tc.want {
				t.Fatalf("frame carries %d ops, want %d", n, tc.want)
			}
			if n == 0 {
				return
			}
			if payload[0] != OpRecordV3 || OpKind(payload[1]) != OpSetEdgePropertiesByHandle || binary.LittleEndian.Uint64(payload[2:10]) != 7 {
				t.Fatalf("header % x", payload[:10])
			}
			if len(payload) > 10+maxEdgePropertiesFramePayload {
				t.Fatalf("payload %d bytes exceeds the %d-byte bound", len(payload), maxEdgePropertiesFramePayload)
			}
		})
	}
}

// TestEdgePropertiesRun_RefusesWhatASingleFrameRefuses pins that a coalesced
// frame applies the single frame's key bound.
func TestEdgePropertiesRun_RefusesWhatASingleFrameRefuses(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("k", maxWALSchemaStringLen+1)
	ops := []propOp{setProp("a", "b", 1, "k", lpg.Int64Value(1)), setProp("a", "b", 1, long, lpg.Int64Value(1))}
	_, _, err := encodeEdgePropertiesRunV3Into(nil, ops, 1, NewStringCodec(), maxSnapshotValueLen)
	_, single := encodeOpTypedV3(ops[1], 1, NewStringCodec(), nil)
	if err == nil || single == nil || !errors.Is(err, ErrTokenTooLong) || !errors.Is(single, ErrTokenTooLong) {
		t.Fatalf("coalesced error %v, single error %v: want both ErrTokenTooLong", err, single)
	}
}

// TestOpFrames_FrameOf pins the op-to-frame mapping the annex references are
// rebased with.
func TestOpFrames_FrameOf(t *testing.T) {
	t.Parallel()
	var none opFrames
	if got := none.frameOf(5); got != 5 {
		t.Fatalf("no runs: frameOf(5) = %d", got)
	}
	f := getOpFrames()
	defer putOpFrames(f)
	// ops: 0 1 [2 3 4] 5 [6 7] 8  ->  frames: 0 1 2 3 4 5
	f.add(2, 3)
	f.add(6, 2)
	for op, want := range map[uint64]uint64{0: 0, 1: 1, 2: 2, 5: 3, 6: 4, 8: 5} {
		if got := f.frameOf(op); got != want {
			t.Errorf("frameOf(%d) = %d, want %d", op, got, want)
		}
	}
}
