package nodegrowth

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// sampleEvery is the number of inserted nodes between two resident samples.
const sampleEvery = 5_000

// growthSizes are the node populations, in ascending order. Only the first
// runs outside the soak layer.
var growthSizes = []int{250_000, 1_000_000, 4_000_000}

// The resident estimate is total mapped memory minus memory released to the
// OS; see the package documentation.
const (
	metricTotal    = "/memory/classes/total:bytes"
	metricReleased = "/memory/classes/heap/released:bytes"
)

// residentSampler reads the runtime's resident estimate without allocating.
type residentSampler struct {
	s [2]metrics.Sample
}

func newResidentSampler() *residentSampler {
	r := &residentSampler{}
	r.s[0].Name = metricTotal
	r.s[1].Name = metricReleased
	return r
}

// resident returns the current resident estimate in bytes.
func (r *residentSampler) resident() uint64 {
	metrics.Read(r.s[:])
	return r.s[0].Value.Uint64() - r.s[1].Value.Uint64()
}

// settle runs two full collections, returns freed memory to the OS, and
// reports HeapAlloc afterwards.
func settle() uint64 {
	runtime.GC()
	runtime.GC()
	debug.FreeOSMemory()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// growthResult is one load's measurement.
type growthResult struct {
	peak, steady, live uint64
}

func (r growthResult) ratio() float64 { return float64(r.peak) / float64(r.steady) }

// loadOnce loads n nodes into a fresh graph and measures it. The caller's
// timer runs only across the load itself.
func loadOnce(b *testing.B, n int, rs *residentSampler) growthResult {
	b.Helper()
	b.StopTimer()
	base := settle()
	g := lpg.New[string, float64](adjlist.Config{})
	var peak uint64
	b.StartTimer()
	for i := range n {
		k := "__cx_" + strconv.FormatUint(uint64(i), 16)
		if err := g.SetNodeLabel(k, "P1"); err != nil {
			b.Fatalf("SetNodeLabel(%q): %v", k, err)
		}
		if err := g.SetNodeProperty(k, "sid", lpg.StringValue(fmt.Sprintf("p%08d", i))); err != nil {
			b.Fatalf("SetNodeProperty(%q): %v", k, err)
		}
		if (i+1)%sampleEvery == 0 {
			if res := rs.resident(); res > peak {
				peak = res
			}
		}
	}
	b.StopTimer()
	live := settle() - base
	steady := rs.resident()
	runtime.KeepAlive(g)
	if err := g.Close(); err != nil {
		b.Fatalf("Close: %v", err)
	}
	b.StartTimer()
	return growthResult{peak: peak, steady: steady, live: live}
}

// BenchmarkNodeGrowthPeak reports the peak-over-steady resident memory ratio
// of a monotonic node load into an lpg.Graph at three population sizes. The
// method, the layer gating, and the command that reproduces the reference
// table are in the package documentation.
func BenchmarkNodeGrowthPeak(b *testing.B) {
	for i, n := range growthSizes {
		b.Run("n="+strconv.Itoa(n), func(b *testing.B) {
			if i > 0 {
				testlayers.RequireSoak(b)
			}
			rs := newResidentSampler()
			var worst growthResult
			for range b.N {
				r := loadOnce(b, n, rs)
				if worst.steady == 0 || r.ratio() > worst.ratio() {
					worst = r
				}
			}
			const mib = 1 << 20
			b.ReportMetric(worst.ratio(), "peak/steady")
			b.ReportMetric(float64(worst.peak)/mib, "peak-MiB")
			b.ReportMetric(float64(worst.steady)/mib, "steady-MiB")
			b.ReportMetric(float64(worst.live)/mib, "live-MiB")
		})
	}
}
