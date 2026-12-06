package recovery

// edge_props_frame_test.go — replay of the OpSetEdgePropertiesByHandle record
// (rmp #3154): a WAL whose relationship properties were coalesced replays to the
// state the producer held, node ids included (the commit annex references are
// rebased past the coalesced runs), the apply is idempotent, a log of single
// by-handle frames in WAL frame version 2 still replays as before, and a
// malformed body is refused before anything is applied.
//
// Layer: short.

import (
	"context"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type epRel struct {
	src, dst string
	handle   uint64
	props    map[string]lpg.PropertyValue
}

// epWrite commits, in two transactions, relationships whose properties are set
// consecutively (coalesced) or, when interleave is set, alternating between two
// relationships (one frame each). Each relationship creates new nodes AFTER the
// earlier relationships' property runs, so every annex reference past a run must
// be rebased. It returns the producer graph, the relationships and the WAL path.
func epWrite(t *testing.T, interleave bool) (*lpg.Graph[string, float64], []epRel, string) {
	t.Helper()
	walPath := filepath.Join(t.TempDir(), "wal")
	w, err := wal.Open(walPath)
	if err != nil {
		t.Fatal(err)
	}
	g := lpg.New[string, float64](adjlist.Config{})
	s := txn.NewStoreWithOptions[string, float64](g, w, txn.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	rels := make([]epRel, 0, 8)
	for tx := range 2 {
		x := s.Begin()
		batch := make([]epRel, 4)
		for i := range batch {
			r := epRel{src: fmt.Sprintf("s%d-%d", tx, i), dst: fmt.Sprintf("d%d-%d", tx, i), handle: g.NextEdgeHandle(),
				props: map[string]lpg.PropertyValue{
					"a": lpg.Int64Value(int64(i)), "b": lpg.StringValue(strings.Repeat("p", i+1)),
					"c": lpg.Float64Value(0.5), "d": lpg.BoolValue(i%2 == 0),
				}}
			if err := x.AddEdgeWithHandle(r.src, r.dst, 0, r.handle); err != nil {
				t.Fatal(err)
			}
			if err := x.SetEdgeLabelByHandle(r.src, r.dst, r.handle, "R"); err != nil {
				t.Fatal(err)
			}
			batch[i] = r
			if interleave {
				continue
			}
			for _, k := range []string{"a", "b", "c", "d"} {
				if err := x.SetEdgePropertyByHandle(r.src, r.dst, r.handle, k, r.props[k]); err != nil {
					t.Fatal(err)
				}
			}
		}
		if interleave {
			for _, k := range []string{"a", "b", "c", "d"} {
				for _, r := range batch {
					if err := x.SetEdgePropertyByHandle(r.src, r.dst, r.handle, k, r.props[k]); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		if err := x.Commit(); err != nil {
			t.Fatal(err)
		}
		rels = append(rels, batch...)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return g, rels, walPath
}

// epFrameKinds counts the op frames of each kind in the WAL.
func epFrameKinds(t *testing.T, walPath string) (map[txn.OpKind]int, [][]byte) {
	t.Helper()
	r, err := wal.OpenReader(walPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }() // read-only
	kinds := map[txn.OpKind]int{}
	var coalesced [][]byte
	for f := range r.Frames() {
		if len(f.Payload) >= 10 && f.Payload[0] == txn.OpRecordV3 {
			k := txn.OpKind(f.Payload[1])
			kinds[k]++
			if k == txn.OpSetEdgePropertiesByHandle {
				coalesced = append(coalesced, append([]byte(nil), f.Payload[10:]...))
			}
		}
	}
	return kinds, coalesced
}

// epReplay replays the WAL into a fresh graph and requires a clean replay that
// matches the producer: the same node id for every key and the same properties
// on every relationship.
func epReplay(t *testing.T, walPath string, producer *lpg.Graph[string, float64], rels []epRel) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	r, err := wal.OpenReader(walPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }() // read-only
	res, err := ReplayWAL(context.Background(), r, g, txn.NewStringCodec(), txn.NewFloat64WeightCodec(), 0)
	if err != nil || res.TailErr != nil {
		t.Fatalf("ReplayWAL: %v, tail %v", err, res.TailErr)
	}
	pm, gm := producer.AdjList().Mapper(), g.AdjList().Mapper()
	for _, rel := range rels {
		for _, key := range []string{rel.src, rel.dst} {
			want, _ := pm.Lookup(key)
			if got, ok := gm.Lookup(key); !ok || got != want {
				t.Fatalf("node %q recovered as id %d (%v), producer gave it %d", key, got, ok, want)
			}
		}
		got := g.EdgePropertiesByHandle(rel.src, rel.dst, rel.handle)
		if len(got) != len(rel.props) {
			t.Fatalf("relationship %s->%s#%d recovered %v, want %v", rel.src, rel.dst, rel.handle, got, rel.props)
		}
		for k, v := range rel.props {
			if got[k] != v {
				t.Fatalf("relationship %s->%s#%d property %s = %v, want %v", rel.src, rel.dst, rel.handle, k, got[k], v)
			}
		}
	}
	return g
}

// TestEdgePropertiesFrame_CoalescedReplay pins that a relationship's property
// run is one frame and that the log replays to the producer's state, node ids
// included.
func TestEdgePropertiesFrame_CoalescedReplay(t *testing.T) {
	t.Parallel()
	producer, rels, walPath := epWrite(t, false)
	kinds, coalesced := epFrameKinds(t, walPath)
	if kinds[txn.OpSetEdgePropertiesByHandle] != len(rels) || kinds[txn.OpSetEdgePropertyByHandle] != 0 {
		t.Fatalf("frames %v: want one coalesced frame per relationship (%d) and no single property frame", kinds, len(rels))
	}
	g := epReplay(t, walPath, producer, rels)

	// Idempotent: applying a coalesced frame again changes nothing.
	codec := txn.NewStringCodec()
	for _, body := range coalesced {
		src, rest, err := codec.Decode(body)
		if err != nil {
			t.Fatal(err)
		}
		dst, rest, err := codec.Decode(rest)
		if err != nil {
			t.Fatal(err)
		}
		handle := binary.LittleEndian.Uint64(rest)
		before := g.EdgePropertiesByHandle(src, dst, handle)
		for range 2 {
			if !applySetEdgePropertiesByHandle(g, src, dst, rest, false) {
				t.Fatalf("re-applying the frame of %s->%s#%d failed", src, dst, handle)
			}
		}
		after := g.EdgePropertiesByHandle(src, dst, handle)
		if len(after) != len(before) {
			t.Fatalf("re-applying changed %v to %v", before, after)
		}
		for k, v := range before {
			if after[k] != v {
				t.Fatalf("re-applying changed %s from %v to %v", k, v, after[k])
			}
		}
	}
}

// TestEdgePropertiesFrame_SingleFramesUnchanged pins the other side: properties
// that do not form a run are written one frame each, as before rmp #3154, and
// such a log replays the same, in WAL frame version 3 and rewritten as version 2.
func TestEdgePropertiesFrame_SingleFramesUnchanged(t *testing.T) {
	t.Parallel()
	producer, rels, walPath := epWrite(t, true)
	kinds, _ := epFrameKinds(t, walPath)
	if kinds[txn.OpSetEdgePropertiesByHandle] != 0 || kinds[txn.OpSetEdgePropertyByHandle] != 4*len(rels) {
		t.Fatalf("frames %v: want %d single property frames and no coalesced frame", kinds, 4*len(rels))
	}
	epReplay(t, walPath, producer, rels)
	if err := waltest.RewriteFrames(walPath, func(_ int, f *wal.Frame) bool {
		f.Version = wal.PositionedVersion
		return true
	}); err != nil {
		t.Fatal(err)
	}
	epReplay(t, walPath, producer, rels)
}

// TestEdgePropertiesFrame_MalformedBodies pins the decoder's refusals.
func TestEdgePropertiesFrame_MalformedBodies(t *testing.T) {
	t.Parallel()
	entry := func(key string, v int64) []byte {
		b := binary.LittleEndian.AppendUint16(nil, uint16(len(key)))
		b = append(b, key...)
		b = append(b, byte(lpg.PropInt64))
		return binary.AppendVarint(b, v)
	}
	body := func(count uint16, entries ...[]byte) []byte {
		b := binary.LittleEndian.AppendUint64(nil, 9)
		b = binary.LittleEndian.AppendUint16(b, count)
		for _, e := range entries {
			b = append(b, e...)
		}
		return b
	}
	valid := body(2, entry("a", 1), entry("b", -2))
	h, got, ok := decodeEdgePropertiesByHandle(valid, false, nil)
	if !ok || h != 9 || len(got) != 2 || got[0].key != "a" || got[1].val != lpg.Int64Value(-2) {
		t.Fatalf("valid body decoded as %d %v %v", h, got, ok)
	}
	if h, ok := compatByHandleHandle(txn.OpSetEdgePropertiesByHandle, valid); !ok || h != 9 {
		t.Fatalf("compatByHandleHandle = %d, %v", h, ok)
	}
	for name, b := range map[string][]byte{
		"shorter than handle and count": valid[:9],
		"one entry":                     body(1, entry("a", 1)),
		"count the body cannot hold":    body(500, entry("a", 1), entry("b", 2)),
		"missing entry":                 body(3, entry("a", 1), entry("b", 2)),
		"trailing bytes":                append(append([]byte(nil), valid...), 0),
		"key past the body":             body(2, entry("a", 1), []byte{0xff, 0x00, 'x'}),
		"unknown value kind":            body(2, entry("a", 1), []byte{1, 0, 'b', 0x7e}),
	} {
		if _, _, ok := decodeEdgePropertiesByHandle(b, false, nil); ok {
			t.Errorf("%s: decoded", name)
		}
		g := lpg.New[string, float64](adjlist.Config{})
		if applySetEdgePropertiesByHandle(g, "s", "d", b, false) {
			t.Errorf("%s: applied", name)
		}
	}
}
