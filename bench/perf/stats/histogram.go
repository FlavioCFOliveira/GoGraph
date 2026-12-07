package stats

import (
	"math"
	"math/bits"
)

const (
	// subBits is the number of mantissa bits kept per power of two. 64
	// sub-buckets give a bucket width of at most 1/64 of its lower bound, so
	// the bucket midpoint is within 1/128 (0.78 %) of any value in the bucket.
	subBits  = 6
	subCount = 1 << subBits

	// maxExp is the exponent of the largest tracked power of two: values up to
	// 2^(maxExp+1)-1 ns (about 36 minutes) fall in their own bucket; larger
	// values are counted in the last bucket and reported through Max.
	maxExp = 40

	// numBuckets is the fixed bucket count: subCount exact buckets for values
	// below subCount, then subCount buckets per octave from 2^subBits to 2^maxExp.
	numBuckets = subCount + (maxExp-subBits+1)*subCount
)

// MaxTrackable is the largest value, in nanoseconds, that the histogram
// places in its own bucket. Larger values are kept in the last bucket; Max
// still reports them exactly.
const MaxTrackable = int64(1)<<(maxExp+1) - 1

// Histogram is a fixed-size log-linear latency histogram over nanosecond
// values from 0 to MaxTrackable with a relative quantile error of at most
// 1 %. Count, Min and Max are exact.
//
// The zero value is an empty histogram ready to use. Record never allocates.
//
// A Histogram is not safe for concurrent use: the engine keeps one per worker
// and merges them after the workers join, so measurement adds no shared state
// to the workload it measures.
type Histogram struct {
	counts [numBuckets]uint64
	count  uint64
	sum    float64
	min    int64
	max    int64
}

// bucketOf returns the bucket index of v, which must be non-negative.
func bucketOf(v int64) int {
	if v < subCount {
		return int(v)
	}
	if v > MaxTrackable {
		return numBuckets - 1
	}
	e := bits.Len64(uint64(v)) - 1 // e >= subBits
	shift := e - subBits
	sub := int(v>>shift) - subCount
	return subCount + shift*subCount + sub
}

// bucketBounds returns the inclusive bounds of bucket i.
func bucketBounds(i int) (lo, hi int64) {
	if i < subCount {
		return int64(i), int64(i)
	}
	j := i - subCount
	shift := j / subCount
	sub := j % subCount
	lo = int64(subCount+sub) << shift
	hi = lo + int64(1)<<shift - 1
	return lo, hi
}

// Record adds one value in nanoseconds. A negative value is recorded as 0.
func (h *Histogram) Record(ns int64) {
	if ns < 0 {
		ns = 0
	}
	if h.count == 0 || ns < h.min {
		h.min = ns
	}
	if ns > h.max {
		h.max = ns
	}
	h.count++
	h.sum += float64(ns)
	h.counts[bucketOf(ns)]++
}

// Merge adds every value recorded in o to h. The result equals recording all
// of o's values into h directly. o is not modified.
func (h *Histogram) Merge(o *Histogram) {
	if o == nil || o.count == 0 {
		return
	}
	if h.count == 0 || o.min < h.min {
		h.min = o.min
	}
	if o.max > h.max {
		h.max = o.max
	}
	h.count += o.count
	h.sum += o.sum
	for i := range h.counts {
		h.counts[i] += o.counts[i]
	}
}

// Reset empties the histogram.
func (h *Histogram) Reset() { *h = Histogram{} }

// Count returns the number of recorded values.
func (h *Histogram) Count() uint64 { return h.count }

// Min returns the smallest recorded value, or 0 when the histogram is empty.
func (h *Histogram) Min() int64 { return h.min }

// Max returns the largest recorded value, or 0 when the histogram is empty.
func (h *Histogram) Max() int64 { return h.max }

// Mean returns the arithmetic mean of the recorded values, or 0 when the
// histogram is empty.
func (h *Histogram) Mean() float64 {
	if h.count == 0 {
		return 0
	}
	return h.sum / float64(h.count)
}

// Quantile returns the nearest-rank q-quantile (rank ceil(q·Count)) with a
// relative error of at most 1 % for values up to MaxTrackable. q <= 0 returns
// Min and q >= 1 returns Max; an empty histogram returns 0.
func (h *Histogram) Quantile(q float64) int64 {
	if h.count == 0 {
		return 0
	}
	if q <= 0 {
		return h.min
	}
	if q >= 1 {
		return h.max
	}
	rank := uint64(math.Ceil(q * float64(h.count)))
	if rank < 1 {
		rank = 1
	}
	var seen uint64
	for i := range h.counts {
		seen += h.counts[i]
		if seen < rank {
			continue
		}
		lo, hi := bucketBounds(i)
		if i == numBuckets-1 {
			hi = h.max
		}
		v := lo + (hi-lo)/2
		return min(max(v, h.min), h.max)
	}
	return h.max
}
