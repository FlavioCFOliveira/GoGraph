// Package gcgate forces a garbage collection only when the process's live heap
// is large enough for the collection to bound a memory peak that matters.
//
// # Responsibility
//
// The checkpoint (store/checkpoint) and its capture (store/snapshot) force
// collections at fixed points to keep a large store's checkpoint peak near its
// live heap instead of near twice it (rmp #3144). On a small heap the same
// collection bounds nothing worth bounding, yet each one is a full
// stop-the-world cycle with its fixed costs: waking every mark worker,
// sweeping, and returning pages to the OS. This package owns the decision
// "is the live heap large enough to force a collection?" and nothing else: it
// never sets GOGC or GOMEMLIMIT, and it never collects on its own initiative.
//
// # Prior art
//
// The Go runtime itself declines to collect a small heap: the pacer never sets
// a heap goal below heapMinimum, 4 MiB at GOGC=100 (golang/go go1.27.3,
// src/runtime/mgcpacer.go, defaultHeapMinimum). The Go compiler goes further
// and reads the heap from runtime/metrics to hold collections off until the
// heap reaches a size at which they pay (golang/go go1.27.3,
// src/cmd/compile/internal/base/startheap.go, AdjustStartingHeap). This
// package applies the same rule to a forced collection: it is taken only above
// a live-heap threshold, read from /gc/heap/live:bytes.
//
// # Concurrency
//
// Every function is safe for concurrent use. The live heap is process-wide,
// which is the right scope: the peak a forced collection bounds is the
// process's heap, not one store's.
package gcgate

import (
	"runtime"
	"runtime/metrics"
)

// CheckpointThreshold is the live heap, in bytes, at or above which a
// checkpoint forces its collections (rmp #3175).
//
// Below it a skipped collection leaves the capture's garbage to the GC pacer,
// which adds about half the live heap to the checkpoint's peak. Measured on a
// synthetic store (one checkpoint, forced against skipped): live 16.6 MiB,
// peak +7.5 MiB; live 53.6 MiB, peak +25.3 MiB; live 150 MiB, +60 MiB; live
// 490 MiB, +136 MiB. At 64 MiB a skip therefore costs at most about 32 MiB of
// peak, while every store the former deterministic simulator checkpointed ran on a 2-6 MiB live
// heap and skips, and the audited production store (1.6-4.1 GiB live) keeps
// every forced collection and the rmp #3144 bound.
const CheckpointThreshold = 64 << 20

// liveHeapMetric is the runtime/metrics name of the live heap marked by the
// previous collection.
const liveHeapMetric = "/gc/heap/live:bytes"

// LiveHeap returns the bytes of heap the previous garbage collection marked
// live, or 0 when the runtime does not report the metric.
//
// The value lags the heap by at most one cycle: between two collections the
// pacer keeps the heap below its goal, about twice this value at GOGC=100.
func LiveHeap() uint64 {
	var s [1]metrics.Sample
	s[0].Name = liveHeapMetric
	metrics.Read(s[:])
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}

// CollectIfLiveAtLeast forces a garbage collection when the live heap is at
// least threshold bytes, and reports whether it did. A threshold of 0 always
// collects.
func CollectIfLiveAtLeast(threshold uint64) bool {
	if threshold > 0 && LiveHeap() < threshold {
		return false
	}
	runtime.GC()
	return true
}
