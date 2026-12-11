package stats

import "runtime"

// RuntimeSample is one exact reading of the process-wide allocation and GC
// counters.
//
// AllocBytes, AllocObjects and GCCycles are cumulative since process start
// (runtime.MemStats TotalAlloc, Mallocs and NumGC). The difference of two
// readings (Delta) is the exact cost of what ran between them in the whole
// process. Allocation volume is used instead of a point sample of used memory
// because it does not depend on when the GC last ran (docs/test-layers.md).
//
// A RuntimeSample is a plain value and safe to copy and read concurrently.
type RuntimeSample struct {
	AllocBytes   uint64
	AllocObjects uint64
	GCCycles     uint64
}

// Delta returns s minus earlier.
func (s RuntimeSample) Delta(earlier RuntimeSample) RuntimeSample {
	return RuntimeSample{
		AllocBytes:   s.AllocBytes - earlier.AllocBytes,
		AllocObjects: s.AllocObjects - earlier.AllocObjects,
		GCCycles:     s.GCCycles - earlier.GCCycles,
	}
}

// Add returns s plus o, counter by counter.
func (s RuntimeSample) Add(o RuntimeSample) RuntimeSample {
	return RuntimeSample{
		AllocBytes:   s.AllocBytes + o.AllocBytes,
		AllocObjects: s.AllocObjects + o.AllocObjects,
		GCCycles:     s.GCCycles + o.GCCycles,
	}
}

// RuntimeSampler reads exact RuntimeSample values without allocating after
// construction. It owns its MemStats buffer, so there is no package-level
// state.
//
// Precision and cost: Read calls runtime.ReadMemStats, which stops the world
// and flushes every P's allocation cache, so the reading is exact to the
// byte and the object. A runtime/metrics reading would be cheaper but lags by
// the used slots of every cached span (runtime/mcache.go, refill and
// releaseAll). The cost is the price of exactness: about 19 µs on an Apple M4,
// a pause of every goroutine, and empty allocation caches afterwards, so the
// first allocations of each size class that follow are slower than usual.
// The caller must therefore never read while a measured region of another
// goroutine runs, and must account for the cold caches it leaves behind.
//
// A RuntimeSampler is not safe for concurrent use: keep one per goroutine.
type RuntimeSampler struct {
	ms runtime.MemStats
}

// NewRuntimeSampler returns a sampler.
func NewRuntimeSampler() *RuntimeSampler { return &RuntimeSampler{} }

// Read returns the current exact reading.
func (s *RuntimeSampler) Read() RuntimeSample {
	runtime.ReadMemStats(&s.ms)
	return RuntimeSample{AllocBytes: s.ms.TotalAlloc, AllocObjects: s.ms.Mallocs, GCCycles: uint64(s.ms.NumGC)}
}
