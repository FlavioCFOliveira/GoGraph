package stats

import (
	"errors"
	"fmt"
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
	// values are counted in the overflow bucket and reported through Max.
	maxExp = 40

	// trackedBuckets is the count of value buckets: subCount exact buckets
	// for values below subCount, then subCount buckets per octave from
	// 2^subBits to 2^maxExp.
	trackedBuckets = subCount + (maxExp-subBits+1)*subCount

	// overflow is the index of the bucket of values above MaxTrackable.
	overflow = trackedBuckets

	// NumBuckets is the bucket count of every Histogram: the tracked buckets
	// and the overflow bucket, whose index is NumBuckets-1.
	NumBuckets = trackedBuckets + 1
)

// MaxTrackable is the largest value, in nanoseconds, that the histogram
// places in a value bucket. Larger values are kept in the overflow bucket;
// Max still reports them exactly.
const MaxTrackable = int64(1)<<(maxExp+1) - 1

// QuantileRelError is the bound of the relative error of Quantile for a rank
// whose value is at most MaxTrackable: a value bucket is at most 1/subCount of
// its lower bound wide, and Quantile returns its midpoint, so the error is at
// most 1/(2·subCount) = 1/128 = 0.78125 %.
const QuantileRelError = 1.0 / (2 * subCount)

// ErrInvalidHistogram reports bucket data that does not describe a histogram.
var ErrInvalidHistogram = errors.New("stats: invalid histogram")

// Bucket is one non-empty bucket of a histogram: its index in
// [0, NumBuckets) and its count. It is a plain value, safe for concurrent use.
type Bucket struct {
	Index int
	Count uint64
}

// Histogram is a fixed-size log-linear latency histogram over nanosecond
// values from 0 to MaxTrackable with a relative quantile error of at most
// QuantileRelError (0.78125 %). Count, Min, Max, Sum and Mean are exact;
// values above MaxTrackable share the overflow bucket, so a quantile whose
// rank falls there is reported as Max.
//
// The zero value is an empty histogram ready to use. Record never allocates.
//
// A Histogram is not safe for concurrent use: the engine keeps one per worker
// and merges them after the workers join, so measurement adds no shared state
// to the workload it measures.
type Histogram struct {
	counts [NumBuckets]uint64
	count  uint64
	sum    int64
	min    int64
	max    int64
}

// bucketOf returns the bucket index of v, which must be non-negative.
func bucketOf(v int64) int {
	if v < subCount {
		return int(v)
	}
	if v > MaxTrackable {
		return overflow
	}
	e := bits.Len64(uint64(v)) - 1 // e >= subBits
	shift := e - subBits
	sub := int(v>>shift) - subCount
	return subCount + shift*subCount + sub
}

// bucketBounds returns the inclusive bounds of value bucket i (i < overflow).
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
	h.sum += ns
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

// Sum returns the exact sum of the recorded values in nanoseconds. It
// overflows only after 2^63 ns (about 292 years) of recorded time.
func (h *Histogram) Sum() int64 { return h.sum }

// Mean returns the arithmetic mean of the recorded values, Sum/Count, or 0
// when the histogram is empty.
func (h *Histogram) Mean() float64 {
	if h.count == 0 {
		return 0
	}
	return float64(h.sum) / float64(h.count)
}

// Buckets calls f for every non-empty bucket in index order. With Count, Min,
// Max and Sum it is the complete state of h: FromBuckets rebuilds it.
func (h *Histogram) Buckets(f func(Bucket)) {
	for i, c := range &h.counts {
		if c != 0 {
			f(Bucket{Index: i, Count: c})
		}
	}
}

// FromBuckets rebuilds a histogram from the values Buckets, Min, Max and Sum
// report. It fails with ErrInvalidHistogram when an index is out of range or
// repeated, a count is zero, or min > max on a non-empty histogram.
func FromBuckets(buckets []Bucket, minNs, maxNs, sum int64) (*Histogram, error) {
	h := &Histogram{min: minNs, max: maxNs, sum: sum}
	for _, b := range buckets {
		if b.Index < 0 || b.Index >= NumBuckets || b.Count == 0 || h.counts[b.Index] != 0 {
			return nil, fmt.Errorf("%w: bucket %d count %d", ErrInvalidHistogram, b.Index, b.Count)
		}
		h.counts[b.Index] = b.Count
		h.count += b.Count
	}
	if h.count > 0 && (minNs < 0 || minNs > maxNs) {
		return nil, fmt.Errorf("%w: min %d max %d", ErrInvalidHistogram, minNs, maxNs)
	}
	if h.count == 0 && (minNs != 0 || maxNs != 0 || sum != 0) {
		return nil, fmt.Errorf("%w: empty histogram with min %d max %d sum %d", ErrInvalidHistogram, minNs, maxNs, sum)
	}
	return h, nil
}

// Quantile returns the nearest-rank q-quantile (rank ceil(q·Count)): the
// midpoint of the rank's bucket clamped to [Min, Max], within QuantileRelError
// of the exact value when that value is at most MaxTrackable, and Max when the
// rank falls in the overflow bucket. q <= 0 returns Min and q >= 1 returns
// Max; an empty histogram returns 0.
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
		if i == overflow {
			return h.max
		}
		lo, hi := bucketBounds(i)
		v := lo + (hi-lo)/2
		return min(max(v, h.min), h.max)
	}
	return h.max
}
