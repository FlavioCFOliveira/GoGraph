package stats

import (
	"errors"
	"math"
	"math/rand/v2"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"unsafe"

	"go.uber.org/goleak"
	"pgregory.net/rapid"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// nearestRank is the reference quantile the histogram approximates.
func nearestRank(sorted []int64, q float64) int64 {
	if q <= 0 {
		return sorted[0]
	}
	if q >= 1 {
		return sorted[len(sorted)-1]
	}
	r := int(math.Ceil(q * float64(len(sorted))))
	return sorted[max(r, 1)-1]
}

// genValues draws n values from one of several shapes with a seeded PCG, so a
// rapid case is reproducible from its seed and shape alone.
func genValues(seed uint64, shape, n int) []int64 {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // G404: seeded test data, reproducible by design
	out := make([]int64, n)
	for i := range out {
		switch shape {
		case 0: // uniform over the whole tracked range
			out[i] = r.Int64N(MaxTrackable + 1)
		case 1: // log-uniform: every octave equally likely
			out[i] = int64(math.Exp2(r.Float64() * 41))
		case 2: // small exact values
			out[i] = r.Int64N(200)
		default: // narrow cluster around a microsecond
			out[i] = 1000 + r.Int64N(50)
		}
	}
	return out
}

var probeQuantiles = []float64{0, 0.001, 0.01, 0.1, 0.25, 0.5, 0.75, 0.9, 0.99, 0.999, 1}

func TestHistogramQuantileWithinOnePercent(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		seed := rapid.Uint64().Draw(rt, "seed")
		shape := rapid.IntRange(0, 3).Draw(rt, "shape")
		n := rapid.IntRange(1, 100_000).Draw(rt, "n")
		extra := rapid.Float64Range(0, 1).Draw(rt, "q")

		vals := genValues(seed, shape, n)
		var h Histogram
		for _, v := range vals {
			h.Record(v)
		}
		slices.Sort(vals)

		if h.Count() != uint64(n) || h.Min() != vals[0] || h.Max() != vals[n-1] {
			rt.Fatalf("count/min/max = %d/%d/%d, want %d/%d/%d",
				h.Count(), h.Min(), h.Max(), n, vals[0], vals[n-1])
		}
		for _, q := range append(probeQuantiles, extra) {
			got, want := h.Quantile(q), nearestRank(vals, q)
			if math.Abs(float64(got-want)) > 0.01*float64(want) {
				rt.Fatalf("Quantile(%v) = %d, exact %d: error above 1%%", q, got, want)
			}
		}
	})
}

func TestHistogramMergeEqualsSingle(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		seed := rapid.Uint64().Draw(rt, "seed")
		shape := rapid.IntRange(0, 3).Draw(rt, "shape")
		n := rapid.IntRange(0, 2000).Draw(rt, "n")
		cut := rapid.IntRange(0, n).Draw(rt, "cut")

		vals := genValues(seed, shape, n)
		var a, b, all Histogram
		for i, v := range vals {
			if i < cut {
				a.Record(v)
			} else {
				b.Record(v)
			}
			all.Record(v)
		}
		a.Merge(&b)
		// Values are integers below 2^41 and n <= 2000, so every partial sum
		// is exact in float64 and the whole struct must match bit for bit.
		if a != all {
			rt.Fatalf("Merge differs from single recording: count %d/%d min %d/%d max %d/%d",
				a.Count(), all.Count(), a.Min(), all.Min(), a.Max(), all.Max())
		}
		for _, q := range probeQuantiles {
			if a.Quantile(q) != all.Quantile(q) {
				rt.Fatalf("Quantile(%v) %d != %d", q, a.Quantile(q), all.Quantile(q))
			}
		}
	})
}

func TestHistogramEdges(t *testing.T) {
	t.Parallel()
	var h Histogram
	if h.Quantile(0.5) != 0 || h.Mean() != 0 || h.Count() != 0 {
		t.Fatal("empty histogram must report zeros")
	}
	h.Record(-5)
	if h.Min() != 0 || h.Max() != 0 {
		t.Fatalf("negative value must record as 0, got min %d max %d", h.Min(), h.Max())
	}
	big := MaxTrackable * 4
	h.Record(big)
	// Above MaxTrackable the value lands in the overflow bucket, whose
	// quantile is Max.
	if q := h.Quantile(0.99); h.Max() != big || h.Quantile(1) != big || q != big {
		t.Fatalf("overflow value: max %d q1 %d q.99 %d, want max %d", h.Max(), h.Quantile(1), q, big)
	}
	h.Merge(nil)
	h.Reset()
	if h.Count() != 0 {
		t.Fatal("Reset must empty the histogram")
	}
	// Every bucket's bounds must tile the range with no gap or overlap.
	prevHi := int64(-1)
	for i := range trackedBuckets {
		lo, hi := bucketBounds(i)
		if lo != prevHi+1 || hi < lo || bucketOf(lo) != i || bucketOf(hi) != i {
			t.Fatalf("bucket %d = [%d,%d], previous hi %d", i, lo, hi, prevHi)
		}
		prevHi = hi
	}
	if prevHi != MaxTrackable {
		t.Fatalf("last bucket ends at %d, want %d", prevHi, MaxTrackable)
	}
}

func TestHistogramRecordAllocatesNothing(t *testing.T) {
	h := new(Histogram)
	v := int64(1)
	allocs := testing.AllocsPerRun(1000, func() {
		h.Record(v)
		v = v*3 + 7
	})
	if allocs != 0 {
		t.Fatalf("Record allocates %v per call, want 0", allocs)
	}
}

func TestSummaryHandComputed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                   string
		in                     []float64
		n                      int
		min, max, mean, median float64
		variance               float64
		q                      float64
		quantile               float64
	}{
		{
			name: "eight", in: []float64{2, 4, 4, 4, 5, 5, 7, 9}, n: 8,
			min: 2, max: 9, mean: 5, median: 4.5, variance: 32.0 / 7,
			q: 0.9, quantile: 7.6,
		},
		{
			name: "single", in: []float64{1}, n: 1,
			min: 1, max: 1, mean: 1, median: 1, variance: 0,
			q: 0.9, quantile: 1,
		},
		{
			name: "unsorted", in: []float64{10, -3, 2.5}, n: 3,
			min: -3, max: 10, mean: 9.5 / 3, median: 2.5,
			// squared deviations: (20.5/3)^2 + (18.5/3)^2 + (2/3)^2 = 766.5/9
			variance: 766.5 / 9 / 2,
			q:        0.75, quantile: 6.25,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			in := slices.Clone(c.in)
			s := Summarize(in)
			if !slices.Equal(in, c.in) {
				t.Fatal("Summarize modified its input")
			}
			near := func(field string, got, want float64) {
				t.Helper()
				if math.Abs(got-want) > 1e-12*max(1, math.Abs(want)) {
					t.Errorf("%s = %.15g, want %.15g", field, got, want)
				}
			}
			if s.N != c.n {
				t.Errorf("N = %d, want %d", s.N, c.n)
			}
			near("Min", s.Min, c.min)
			near("Max", s.Max, c.max)
			near("Mean", s.Mean, c.mean)
			near("Median", s.Median, c.median)
			near("Variance", s.Variance, c.variance)
			near("StdDev", s.StdDev, math.Sqrt(c.variance))
			near("Quantile", s.Quantile(c.q), c.quantile)
		})
	}
	if z := Summarize(nil); z.N != 0 || z.Quantile(0.5) != 0 {
		t.Fatal("empty input must give the zero Summary")
	}
}

var allocSink [][]byte

func TestRuntimeSampleDeltaCountsAllocations(t *testing.T) {
	const n, size = 1000, 1024
	allocSink = make([][]byte, n)
	s := NewRuntimeSampler()
	// Small allocations are published per cached span (runtime/mcache.go
	// refill and releaseAll), so a reading lags by up to one partly used span
	// per size class and P. A GC releases every mcache; one on each side of the
	// window makes the delta exact, which is what this test pins.
	runtime.GC()
	before := s.Read()
	for i := range allocSink {
		allocSink[i] = make([]byte, size)
	}
	runtime.GC()
	d := s.Read().Delta(before)
	allocSink = nil
	if d.AllocBytes < n*size || d.AllocObjects < n || d.GCCycles < 1 {
		t.Fatalf("delta = %d bytes / %d objects / %d GC cycles, want >= %d / >= %d / >= 1",
			d.AllocBytes, d.AllocObjects, d.GCCycles, n*size, n)
	}
	// The reading is exact: one more 1 KiB allocation reads as exactly one
	// more object and at least 1024 more bytes, with no GC needed.
	b0 := s.Read()
	allocSink = [][]byte{make([]byte, size)}
	if d := s.Read().Delta(b0); d.AllocObjects != 2 || d.AllocBytes != 1024+uint64(unsafe.Sizeof([]byte(nil))) {
		t.Fatalf("exact delta of one slice header and one 1 KiB array = %d bytes / %d objects, want %d / 2",
			d.AllocBytes, d.AllocObjects, 1024+unsafe.Sizeof([]byte(nil)))
	}
	allocSink = nil
	if allocs := testing.AllocsPerRun(100, func() { _ = s.Read() }); allocs != 0 {
		t.Fatalf("RuntimeSampler.Read allocates %v per call, want 0", allocs)
	}
}

func TestPeakRSS(t *testing.T) {
	t.Parallel()
	if got := maxRSSBytes(10, "darwin"); got != 10 {
		t.Errorf("darwin: %d, want 10 (bytes)", got)
	}
	if got := maxRSSBytes(10, "linux"); got != 10240 {
		t.Errorf("linux: %d, want 10240 (KiB)", got)
	}
	if _, ok := PeakRSS(nil); ok {
		t.Error("PeakRSS(nil) must report false")
	}
	path, err := exec.LookPath("true")
	if err != nil {
		t.Skipf("environment precondition: no 'true' binary: %v", err)
	}
	cmd := exec.Command(path) //nolint:gosec // G204: path is exec.LookPath("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run %s: %v", path, err)
	}
	rss, ok := PeakRSS(cmd.ProcessState)
	if !ok {
		t.Skip("platform reports no ru_maxrss")
	}
	// A mis-normalised value is off by 1024: a trivial process would then read
	// below 64 KiB (bytes taken as KiB the other way) or above 1 GiB.
	if rss < 64<<10 || rss > 1<<30 {
		t.Fatalf("PeakRSS(true) = %d bytes, outside [64 KiB, 1 GiB]", rss)
	}
}

// TestHistogramOverflowKeepsTrackedQuantiles is the regression test of audit
// C19: a value above MaxTrackable must not widen the bucket of tracked values,
// so the median of {MaxTrackable-10, MaxTrackable+1e12} stays within
// QuantileRelError of MaxTrackable-10.
func TestHistogramOverflowKeepsTrackedQuantiles(t *testing.T) {
	t.Parallel()
	var h Histogram
	h.Record(MaxTrackable - 10)
	h.Record(MaxTrackable + 1e12)
	want := float64(MaxTrackable - 10)
	if got := h.Quantile(0.5); math.Abs(float64(got)-want)/want > QuantileRelError {
		t.Fatalf("p50 = %d, want within %v of %d", got, QuantileRelError, MaxTrackable-10)
	}
	if got := h.Quantile(0.99); got != MaxTrackable+1e12 {
		t.Fatalf("p99 = %d, want Max %d", got, MaxTrackable+int64(1e12))
	}
}

// TestQuantileRelErrorIsTheMidpointBound is the regression test of audit C20:
// the published bound equals 1/(2·subCount) and holds for every bucket's
// extreme values.
func TestQuantileRelErrorIsTheMidpointBound(t *testing.T) {
	t.Parallel()
	if got := QuantileRelError; got != 0.0078125 {
		t.Fatalf("QuantileRelError = %v, want 1/128", got)
	}
	for i := range trackedBuckets {
		lo, hi := bucketBounds(i)
		mid := lo + (hi-lo)/2
		for _, v := range []int64{lo, hi} {
			if v > 0 && math.Abs(float64(mid-v))/float64(v) > QuantileRelError {
				t.Fatalf("bucket %d [%d,%d]: midpoint %d off %d by more than the bound", i, lo, hi, mid, v)
			}
		}
	}
}

// TestHistogramBucketsRoundTrip pins that Buckets, Min, Max and Sum are the
// complete state: FromBuckets rebuilds an identical histogram, and merging
// rebuilt histograms equals recording every value into one (audit C6, C18).
func TestHistogramBucketsRoundTrip(t *testing.T) {
	t.Parallel()
	var a, b, all Histogram
	for i := int64(0); i < 5000; i++ {
		v := i*i*37 + i%7
		all.Record(v)
		if i%3 == 0 {
			a.Record(v)
		} else {
			b.Record(v)
		}
	}
	all.Record(MaxTrackable + 5)
	b.Record(MaxTrackable + 5)
	rebuild := func(h *Histogram) *Histogram {
		var bs []Bucket
		h.Buckets(func(x Bucket) { bs = append(bs, x) })
		r, err := FromBuckets(bs, h.Min(), h.Max(), h.Sum())
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ra, rb := rebuild(&a), rebuild(&b)
	if *ra != a || *rb != b {
		t.Fatal("FromBuckets did not rebuild the histogram exactly")
	}
	ra.Merge(rb)
	if *ra != all {
		t.Fatal("merge of rebuilt histograms differs from direct recording")
	}
	if all.Mean() != float64(all.Sum())/float64(all.Count()) {
		t.Fatal("Mean is not Sum/Count")
	}
	for _, bad := range [][]Bucket{{{Index: NumBuckets, Count: 1}}, {{Index: 3, Count: 0}}, {{Index: 3, Count: 1}, {Index: 3, Count: 1}}} {
		if _, err := FromBuckets(bad, 0, 10, 10); !errors.Is(err, ErrInvalidHistogram) {
			t.Fatalf("FromBuckets(%v) = %v, want ErrInvalidHistogram", bad, err)
		}
	}
}
