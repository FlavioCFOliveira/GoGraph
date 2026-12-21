package core

import (
	"errors"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/ds"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBatteryDetectors feeds every battery check a deliberately broken input
// or implementation and requires it to report the defect with the expected
// message. The suites of graphconf carry their own detector test, run in
// child processes.
func TestBatteryDetectors(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name   string
		detect func(r *rand.Rand) error
		want   string
	}{
		{"csr-dropped-arc", func(r *rand.Rand) error {
			arcs := randArcs(r, 5, 30, false)
			vs, es, ws, _ := toArrays(arcs[1:], 5, false)
			return checkCSR(csr.FromArrays(vs, es, ws, 5, uint64(len(es))), arcs, false)
		}, "Size = 29, want 30"},
		{"csr-weights-permuted-apart-from-arcs", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 1, 1, 0}, {0, 2, 2, 0}}
			vs, es, ws, _ := toArrays(arcs, 3, false)
			ws[0], ws[1] = ws[1], ws[0]
			return checkCSR(csr.FromArrays(vs, es, ws, 3, 2), arcs, false)
		}, "arcs: arc"},
		{"csr-unordered-runs", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 2, 1, 0}, {0, 1, 2, 0}}
			vs, es, ws, _ := toArrays(arcs, 3, false)
			return checkCSR(csr.FromArrays(vs, es, ws, 3, 2), arcs, true)
		}, "runs are not ordered"},
		{"symmetric-of-a-directed-csr", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 1, 1, 0}}
			vs, es, ws, _ := toArrays(arcs, 2, false)
			return checkSymmetric(csr.FromArrays(vs, es, ws, 2, 1), arcs, 2)
		}, "Size = 1, want 2"},
		{"symmetric-merged-reciprocal-pair", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 1, 1, 0}, {1, 0, 1, 0}}
			vs, es, ws, _ := toArrays(arcs, 2, false)
			return checkSymmetric(csr.FromArrays(vs, es, ws, 2, 2), arcs, 2)
		}, "Size = 2, want 4"},
		{"livemask-bit-flipped", func(r *rand.Rand) error {
			arcs := []arcRec{{0, 2, 1, 0}}
			return checkLiveMask([]bool{true, true, true}, arcs, 3)
		}, "mask[1] = true, want false"},
		{"intersection-extra-element", func(r *rand.Rand) error {
			return checkIntersection([]graph.NodeID{1, 2}, [][]graph.NodeID{{1, 2}, {1, 3}})
		}, "intersection = [1 2], want [1]"},
		{"intersection-duplicate", func(r *rand.Rand) error {
			return checkIntersection([]graph.NodeID{1, 1}, [][]graph.NodeID{{1, 1}, {1}})
		}, "want [1]"},
		{"codec-accepts-truncation", func(r *rand.Rand) error {
			return checkRoundTrip(r, padding{}, 1.5, eqF64)
		}, "want ErrDecode"},
		{"codec-panics", func(r *rand.Rand) error {
			return checkGarbage(panicky{}, nil, eqF64)
		}, "panicked"},
		{"codec-wrong-sentinel", func(r *rand.Rand) error {
			return checkGarbage(wrongSentinel{}, []byte{1}, eqF64)
		}, "does not wrap ErrDecode"},
		{"codec-loses-signed-zero", func(r *rand.Rand) error {
			return checkRoundTrip(r, canonical{}, math.Copysign(0, -1), eqF64)
		}, "Decode(Encode(-0)"},
		{"unionfind-drops-unions", func(r *rand.Rand) error {
			return checkUnionFind(r, &forgetful{u: ds.NewSlice(32)}, 32, 400)
		}, "op "},
		{"mapper-id-handed-out-twice", func(r *rand.Rand) error {
			return checkInterned([][]internRec{{{1, 7, true}}, {{2, 7, true}}}, func(graph.NodeID) (int64, bool) { return 0, false })
		}, "id 7 handed out twice"},
		{"mapper-two-creations", func(r *rand.Rand) error {
			return checkInterned([][]internRec{{{1, 7, true}}, {{1, 7, true}}}, func(graph.NodeID) (int64, bool) { return 1, true })
		}, "2 InternNew calls reported created=true"},
		{"watermark-covers-later-id", func(r *rand.Rand) error {
			return checkWatermark(coversAll{}, &[graph.MapperShards]uint64{}, nil, []graph.NodeID{9})
		}, "interned after the watermark is covered"},
		{"watermark-mark-falls", func(r *rand.Rand) error {
			var prev [graph.MapperShards]uint64
			prev[3] = 1
			return checkWatermark(coversAll{}, &prev, nil, nil)
		}, "shard 3 mark fell"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			err := tc.detect(env.Rand())
			if err == nil {
				t.Fatal("the check accepted the broken input")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("report %q lacks %q", err, tc.want)
			}
		})
	}
}

// padding is a float64 codec that decodes a short buffer as zero-padded.
type padding struct{}

func (padding) Encode(b []byte, w float64) ([]byte, error) {
	return codec.Float64Weight().Encode(b, w)
}

func (padding) Decode(b []byte) (float64, []byte, error) {
	if len(b) < 8 {
		return 0, nil, nil
	}
	return codec.Float64Weight().Decode(b)
}

// panicky decodes without a length check.
type panicky struct{ padding }

func (panicky) Decode(b []byte) (float64, []byte, error) { return float64(b[0]), b[1:], nil }

// wrongSentinel refuses short input with an error that is not ErrDecode.
type wrongSentinel struct{ padding }

func (wrongSentinel) Decode(b []byte) (float64, []byte, error) {
	if len(b) < 8 {
		return 0, b, errors.New("short")
	}
	return codec.Float64Weight().Decode(b)
}

// canonical encodes -0 as +0.
type canonical struct{ padding }

func (canonical) Encode(b []byte, w float64) ([]byte, error) {
	if w == 0 {
		w = 0 // drops the sign of -0
	}
	return codec.Float64Weight().Encode(b, w)
}

// forgetful is a UnionFindSlice that ignores every fourth Union while
// reporting it as a merge.
type forgetful struct {
	u     *ds.UnionFindSlice
	calls int
}

func (f *forgetful) Union(a, b int) bool {
	f.calls++
	if f.calls%4 == 0 && !f.u.Connected(a, b) {
		return true
	}
	return f.u.Union(a, b)
}
func (f *forgetful) Connected(a, b int) bool { return f.u.Connected(a, b) }
func (f *forgetful) Find(x int) int          { return f.u.Find(x) }

// coversAll is a watermark that covers every id and records no mark.
type coversAll struct{}

func (coversAll) Covers(graph.NodeID) bool         { return true }
func (coversAll) Next() [graph.MapperShards]uint64 { return [graph.MapperShards]uint64{} }
