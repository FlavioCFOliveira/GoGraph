package stats_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Statistics bundle v1 (task 3502, proving task 3443; docs/storage-format-v1.md
// §12.8): the codec round-trips every estimator byte for byte, and the decoder
// of on-disk bytes rejects every malformed bundle as corruption without
// panicking (fuzzed).

// pvConv is the identity converter of tests: the statistic values are
// property values.
type pvConv struct{}

func (pvConv) ToProperty(v lpg.PropertyValue) (lpg.PropertyValue, bool) { return v, v.Kind() != 0 }
func (pvConv) FromProperty(pv lpg.PropertyValue) lpg.PropertyValue      { return pv }

// mix is a 64-bit finaliser (SplitMix64) for synthetic value hashes.
func mix(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	return x ^ (x >> 31)
}

// makeStats builds a Stats of ndv distinct integer values 0..ndv-1 (each with
// frequency 1 + v%3), stamped with labelCount: ndv large makes the HLL dense
// and the bundle chained (above the 4 048-byte inline bound).
func makeStats(ndv int, labelCount int64, sampled bool) *stats.Stats[lpg.PropertyValue] {
	h := stats.NewHLL()
	values := make([]lpg.PropertyValue, 0, ndv)
	freqs := make([]int64, 0, ndv)
	entries := make([]stats.MCVEntry[lpg.PropertyValue], 0, ndv)
	for v := range ndv {
		h.Insert(mix(uint64(v)))
		values = append(values, lpg.Int64Value(int64(v)))
		freqs = append(freqs, 1+int64(v%3))
		entries = append(entries, stats.MCVEntry[lpg.PropertyValue]{Value: lpg.Int64Value(int64(v)), Hash: mix(uint64(v)), Count: 1 + int64(v%3)})
	}
	strs := []lpg.PropertyValue{lpg.StringValue("a"), lpg.StringValue("b\x00"), lpg.StringValue("zz")}
	hist := map[stats.Domain]*stats.Histogram[lpg.PropertyValue]{
		1: stats.BuildEquiDepth(values, freqs, 256, func(lpg.PropertyValue) bool { return false }),
		2: stats.BuildEquiDepth(strs, []int64{4, 1, 2}, 2, func(lpg.PropertyValue) bool { return false }),
	}
	return stats.NewStats(stats.Input[lpg.PropertyValue]{
		NDV: h, MCV: stats.BuildTopK(entries, 32), Histograms: hist,
		Generation: 7, LabelCount: labelCount, Buckets: 256, Sampled: sampled,
	})
}

// encode is AppendBundle failing t on error.
func encode(t testing.TB, s *stats.Stats[lpg.PropertyValue]) []byte {
	t.Helper()
	b, err := stats.AppendBundle(nil, s, pvConv{})
	if err != nil {
		t.Fatalf("AppendBundle: %v", err)
	}
	return b
}

// TestBundleRoundTrip proves that decode(encode(s)) re-encodes to the same
// bytes and keeps the fields the planner reads, for an empty, a sparse and a
// dense (chained) bundle, sampled or not.
func TestBundleRoundTrip(t *testing.T) {
	tests := []struct {
		name    string
		s       *stats.Stats[lpg.PropertyValue]
		sampled bool
	}{
		{"no estimators", stats.NewStats(stats.Input[lpg.PropertyValue]{LabelCount: 3}), false},
		{"sparse HLL", makeStats(20, 40, false), false},
		{"dense HLL, sampled", makeStats(3000, 6000, true), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := encode(t, tc.s)
			d, err := stats.DecodeBundle(b, pvConv{})
			if err != nil {
				t.Fatalf("DecodeBundle: %v", err)
			}
			if again := encode(t, d); !bytes.Equal(again, b) {
				t.Fatal("re-encoding the decoded bundle changed its bytes")
			}
			if d.LabelCount() != tc.s.LabelCount() || d.Sampled() != tc.sampled || d.Buckets() != tc.s.Buckets() {
				t.Fatalf("decoded fields: labelCount %d sampled %v buckets %d", d.LabelCount(), d.Sampled(), d.Buckets())
			}
		})
	}
	if len(encode(t, makeStats(3000, 1, false))) <= 4048 {
		t.Fatal("the dense bundle does not exercise the chained form")
	}
}

// TestBundleRejectsCorruption truncates and alters a valid bundle: every
// result is either decoded or an ErrBundleCorrupt (a pagefile.ErrCorrupt).
func TestBundleRejectsCorruption(t *testing.T) {
	valid := encode(t, makeStats(40, 80, false))
	tests := []struct {
		name string
		b    []byte
	}{
		{"empty", nil},
		{"header only", valid[:47]},
		{"truncated", valid[:len(valid)-1]},
		{"trailing byte", append(append([]byte(nil), valid...), 0)},
		{"wrong version", append([]byte{2}, valid[1:]...)},
		{"unknown HLL mode", append([]byte{1, 9}, valid[2:]...)},
		{"reserved flag bit", append([]byte{valid[0], valid[1], valid[2], 0x80}, valid[4:]...)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := stats.DecodeBundle(tc.b, pvConv{})
			if !errors.Is(err, stats.ErrBundleCorrupt) || !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("err = %v, want ErrBundleCorrupt", err)
			}
		})
	}
}

// FuzzDecodeBundle feeds arbitrary bytes to the decoder of persisted bundles:
// it never panics, every failure is ErrBundleCorrupt, and every accepted
// bundle re-encodes to exactly the bytes it was decoded from.
func FuzzDecodeBundle(f *testing.F) {
	for _, s := range []*stats.Stats[lpg.PropertyValue]{
		stats.NewStats(stats.Input[lpg.PropertyValue]{LabelCount: 1}), makeStats(5, 9, false), makeStats(40, 80, true),
	} {
		b, err := stats.AppendBundle(nil, s, pvConv{})
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		d, err := stats.DecodeBundle(b, pvConv{})
		if err != nil {
			if !errors.Is(err, stats.ErrBundleCorrupt) {
				t.Fatalf("error %v is not ErrBundleCorrupt", err)
			}
			return
		}
		again, err := stats.AppendBundle(nil, d, pvConv{})
		if err != nil {
			t.Fatalf("decoded bundle does not re-encode: %v", err)
		}
		if !bytes.Equal(again, b) {
			t.Fatalf("accepted bundle is not canonical:\n in  %x\n out %x", b, again)
		}
	})
}

// TestBundleRejectsOtherEncodings: a varint or a value in a longer form than
// AppendBundle writes is corruption, so a bundle has one encoding (rmp #4132).
func TestBundleRejectsOtherEncodings(t *testing.T) {
	// One domain of one bucket, of one row with the integer 1.
	fields := [][]byte{{2}, {1}, {1}, {2}, {2}, {0}, {byte(record.KindInt64), 2}}
	bundle := func(i int, field []byte) []byte {
		b := make([]byte, 48, 64)
		b[0], b[2] = stats.BundleVersion, 1 // version; one domain
		b = append(b, 0)                    // domain 0
		for j, f := range fields {
			if j == i {
				f = field
			}
			b = append(b, f...)
		}
		return b
	}
	if _, err := stats.DecodeBundle(bundle(-1, nil), pvConv{}); err != nil {
		t.Fatalf("the bundle in the writer's form: %v", err)
	}
	tests := []struct {
		name  string
		field int
		long  []byte
	}{
		{"histogram total", 0, []byte{0x82, 0}},
		{"bucket target", 1, []byte{0x81, 0}},
		{"bucket number", 2, []byte{0x81, 0}},
		{"bucket count", 3, []byte{0x82, 0}},
		{"cumulative count", 4, []byte{0x82, 0}},
		{"integer value", 6, []byte{byte(record.KindInt64), 0x82, 0}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := stats.DecodeBundle(bundle(tc.field, tc.long), pvConv{}); !errors.Is(err, stats.ErrBundleCorrupt) {
				t.Fatalf("err = %v, want ErrBundleCorrupt", err)
			}
		})
	}
}
