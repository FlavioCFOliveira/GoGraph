package randgen

import (
	"math"
	"math/rand/v2"
	"testing"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// FuzzGenerators drives every generator from a fuzzed seed and checks its
// invariants: values within their ranges, string kinds honoured (tokens pass
// value.CheckToken), property values that survive the store's VE1 codec,
// valid temporals and points, well-formed graphs, and workloads the dry-run
// reference accepts.
func FuzzGenerators(f *testing.F) {
	env := testfw.Begin(f)
	f.Add(uint64(0))
	f.Add(uint64(math.MaxUint64))
	for range 8 {
		f.Add(env.Rand().Uint64())
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		r := rand.New(rand.NewPCG(seed, seed^pcgMix)) //nolint:gosec // G404: a seeded, reproducible generator is the point; nothing here is a secret
		a, b := int64(r.Uint64()), int64(r.Uint64())
		lo, hi := min(a, b), max(a, b)
		if v := Int64(r, lo, hi); v < lo || v > hi {
			t.Fatalf("Int64(%d, %d) = %d", lo, hi, v)
		}
		ua, ub := r.Uint64(), r.Uint64()
		if v := Uint64(r, min(ua, ub), max(ua, ub)); v < min(ua, ub) || v > max(ua, ub) {
			t.Fatalf("Uint64 out of range: %d", v)
		}
		fa, fb := math.Float64frombits(r.Uint64()), math.Float64frombits(r.Uint64())
		if !math.IsNaN(fa) && !math.IsNaN(fb) {
			flo, fhi := min(fa, fb), max(fa, fb)
			if v := Float64(r, flo, fhi); math.IsNaN(v) && !(math.IsInf(flo, -1) && math.IsInf(fhi, 1)) || v < flo || v > fhi {
				t.Fatalf("Float64(%g, %g) = %g", flo, fhi, v)
			}
		}
		for _, k := range stringKinds {
			maxBytes := r.IntN(300)
			s := String(r, k, maxBytes)
			switch {
			case len(s) > maxBytes:
				t.Fatalf("kind %d: %d bytes > %d", k, len(s), maxBytes)
			case k == Token && (value.CheckToken("label", s) != nil || !utf8.ValidString(s)):
				t.Fatalf("token %q refused", s)
			case k == InvalidUTF8 && s != "" && utf8.ValidString(s):
				t.Fatalf("InvalidUTF8 produced valid %q", s)
			case (k == UTF8 || k == RealisticBlock) && !utf8.ValidString(s):
				t.Fatalf("kind %d produced invalid %q", k, s)
			}
		}
		if b := Bytes(r, r.IntN(64)); cap(b)-len(b) < 1 || cap(b)-len(b) > maxPad {
			t.Fatalf("Bytes spare capacity %d", cap(b)-len(b))
		}
		for range 8 {
			checkRoundTrip(t, PropertyValue(r, nil, 128))
		}
		if tm := Temporal(r); !tm.Valid() {
			t.Fatalf("invalid temporal %+v", tm)
		}
		if _, err := Point(r).AppendBinary(nil); err != nil {
			t.Fatalf("invalid point: %v", err)
		}
		spec := GraphSpec{Nodes: r.IntN(20), AvgDegree: r.Float64() * 3, SelfLoopProb: r.Float64(), ParallelProb: r.Float64(), HubSkew: r.Float64(), MaxValueBytes: 32}
		checkGraph(t, &spec, Graph(r, spec))
		ws := WorkloadSpec{Txs: r.IntN(30), MaxOps: r.IntN(10), RollbackProb: r.Float64(), DDLProb: r.Float64() / 2, Labels: r.IntN(3), Keys: r.IntN(5), MaxValueBytes: 32}
		replayReference(t, Workload(r, ws), newRefStats())
	})
}

// pcgMix decorrelates the two PCG words derived from one fuzzed seed.
const pcgMix = 0x9E3779B97F4A7C15
