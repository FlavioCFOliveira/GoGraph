package stats

import (
	"math"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"unsafe"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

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
