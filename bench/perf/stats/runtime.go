package stats

import (
	"math"
	"runtime/metrics"
)

// Metric names read by RuntimeSampler, from runtime/metrics.
const (
	metricAllocBytes   = "/gc/heap/allocs:bytes"
	metricAllocObjects = "/gc/heap/allocs:objects"
	metricGCCycles     = "/gc/cycles/total:gc-cycles"
	metricGCCPU        = "/cpu/classes/gc/total:cpu-seconds"
	metricHeapObjects  = "/memory/classes/heap/objects:bytes"
)

// RuntimeSample is one reading of the process-wide allocation and GC counters.
//
// AllocBytes, AllocObjects and GCCycles are cumulative since process start;
// GCCPUSeconds is the cumulative GC CPU time estimate; HeapObjectsBytes is the
// heap occupied by objects at the time of the reading. The difference of two
// readings (Delta) is the cost of what ran between them. Allocation volume is
// used instead of a point sample of used memory because it does not depend on
// when the GC last ran (docs/test-layers.md).
//
// Precision: the runtime publishes small allocations per cached span
// (runtime/mcache.go, refill and releaseAll), so a reading can lag by up to one
// partly used span per size class and P until that span is refilled or a GC
// releases it. Over a window much larger than a span the relative error is
// negligible; a window of a few small allocations can read as zero.
//
// The counters are process-wide: a delta taken on one worker also includes
// allocations made concurrently by other goroutines.
//
// A RuntimeSample is a plain value and safe to copy and read concurrently.
type RuntimeSample struct {
	AllocBytes       uint64
	AllocObjects     uint64
	GCCycles         uint64
	GCCPUSeconds     float64
	HeapObjectsBytes uint64
}

// Delta returns s minus earlier for the cumulative counters. HeapObjectsBytes
// is a level, not a counter, so the result carries s's value.
func (s RuntimeSample) Delta(earlier RuntimeSample) RuntimeSample {
	return RuntimeSample{
		AllocBytes:       s.AllocBytes - earlier.AllocBytes,
		AllocObjects:     s.AllocObjects - earlier.AllocObjects,
		GCCycles:         s.GCCycles - earlier.GCCycles,
		GCCPUSeconds:     s.GCCPUSeconds - earlier.GCCPUSeconds,
		HeapObjectsBytes: s.HeapObjectsBytes,
	}
}

// RuntimeSampler reads RuntimeSample values without allocating after
// construction. It owns its metric buffer, so there is no package-level state.
//
// A RuntimeSampler is not safe for concurrent use: keep one per worker.
type RuntimeSampler struct {
	buf [5]metrics.Sample
}

// NewRuntimeSampler returns a sampler for the five metrics of RuntimeSample.
func NewRuntimeSampler() *RuntimeSampler {
	s := &RuntimeSampler{}
	s.buf[0].Name = metricAllocBytes
	s.buf[1].Name = metricAllocObjects
	s.buf[2].Name = metricGCCycles
	s.buf[3].Name = metricGCCPU
	s.buf[4].Name = metricHeapObjects
	return s
}

// Read returns the current reading. A metric the running toolchain does not
// provide reads as zero.
func (s *RuntimeSampler) Read() RuntimeSample {
	metrics.Read(s.buf[:])
	return RuntimeSample{
		AllocBytes:       uint64Of(s.buf[0].Value),
		AllocObjects:     uint64Of(s.buf[1].Value),
		GCCycles:         uint64Of(s.buf[2].Value),
		GCCPUSeconds:     float64Of(s.buf[3].Value),
		HeapObjectsBytes: uint64Of(s.buf[4].Value),
	}
}

func uint64Of(v metrics.Value) uint64 {
	if v.Kind() == metrics.KindUint64 {
		return v.Uint64()
	}
	return 0
}

func float64Of(v metrics.Value) float64 {
	if v.Kind() == metrics.KindFloat64 {
		f := v.Float64()
		if !math.IsNaN(f) {
			return f
		}
	}
	return 0
}
