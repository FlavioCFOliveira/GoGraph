package index

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// BSI served by range scans (sprint 382 task 3440, catalogue need N57;
// decision D10a).
//
// A BSI index (CREATE INDEX … OPTIONS {indexType: 'bsi'}, txn.IndexKindBSI,
// schema subKind 6, format §12.3) is, in the paged engine, an ordered node
// property index: a [PropIndex] over one (label, property) pair, with its own
// tree, maintained, rolled back and purged like every property index. No bit
// plane is stored and nothing is rebuilt on open. Each operation the bit-sliced
// index (graph/index/bsi) answers is answered by a range scan of that tree,
// every candidate rechecked at the reader's snapshot (D9a), plus aggregation:
//
//   - Index.Range / RangeCount (the numeric range seek, a superset the
//     caller's residual refines): [PropIndex.SeekRange] /
//     [PropIndex.CountRange] with the numeric bounds, which admit exactly the
//     integers and floats in the range;
//   - View.HasOthers / Others: [PropIndex.HasNonInt] (any holder whose value
//     is not an INTEGER: the key ranges below and above the Int64 class);
//   - View.Range + Sum / MinMax / Count of the integer values:
//     [PropIndex.IntAggregate] over the Int64 key range [lo, hi], in one pass
//     (the first and last hit in key order are the minimum and maximum);
//   - View.Count of every holder (values of any type):
//     [PropIndex.CountRange] with both bounds nil and budget math.MaxUint64.
//
// The label bitmap the bit-sliced index intersects with is the recheck's label
// test: a node is admitted only when its visible version carries the index's
// label and holds the value.

// U128 is an unsigned 128-bit integer.
//
// A U128 is a plain value and safe for concurrent reads.
type U128 struct{ Hi, Lo uint64 }

// add returns a+b modulo 2^128.
func (a U128) add(b U128) U128 {
	lo, carry := bits.Add64(a.Lo, b.Lo, 0)
	hi, _ := bits.Add64(a.Hi, b.Hi, carry)
	return U128{Hi: hi, Lo: lo}
}

// sub returns a-b modulo 2^128.
func (a U128) sub(b U128) U128 {
	lo, borrow := bits.Sub64(a.Lo, b.Lo, 0)
	hi, _ := bits.Sub64(a.Hi, b.Hi, borrow)
	return U128{Hi: hi, Lo: lo}
}

// LE reports a <= b.
func (a U128) LE(b U128) bool { return a.Hi < b.Hi || (a.Hi == b.Hi && a.Lo <= b.Lo) }

// ErrSumOverflow reports that an exact sum does not fit in int64.
var ErrSumOverflow = errors.New("index: sum exceeds the int64 range")

// Bounds of IntSums' decisions.
var (
	maxInt64U   = U128{Lo: math.MaxInt64}
	minInt64Mag = U128{Lo: 1 << 63}
	float53     = U128{Lo: 1 << 53}
)

// IntSums is the exact sum of a set of INTEGER values, split into parts: Pos is
// the sum of the non-negative values, Neg the magnitude of the sum of the
// negative values, Count the number of values. Every partial sum of the
// values, in any order, lies in [-Neg, Pos], which decides whether a
// sequential int64 or float64 accumulation of the same values could overflow
// or round. It is the bit-sliced index's bsi.Sums, field for field.
//
// An IntSums is a plain value and safe for concurrent reads.
type IntSums struct {
	Pos   U128
	Neg   U128
	Count uint64
}

// addValue adds v to s.
func (s *IntSums) addValue(v int64) {
	s.Count++
	if v >= 0 {
		s.Pos = s.Pos.add(U128{Lo: uint64(v)})
		return
	}
	s.Neg = s.Neg.add(U128{Lo: uint64(-(v + 1)) + 1}) //nolint:gosec // G115: v < 0, so -(v+1) is in [0, MaxInt64]; +1 gives |v| without overflowing at MinInt64
}

// Int64 returns the exact sum, or [ErrSumOverflow] when it leaves int64.
func (s IntSums) Int64() (int64, error) {
	if s.Neg.LE(s.Pos) {
		d := s.Pos.sub(s.Neg)
		if !d.LE(maxInt64U) {
			return 0, ErrSumOverflow
		}
		return int64(d.Lo), nil //nolint:gosec // G115: d.Lo <= MaxInt64 checked above
	}
	d := s.Neg.sub(s.Pos)
	if !d.LE(minInt64Mag) {
		return 0, ErrSumOverflow
	}
	return int64(-d.Lo), nil //nolint:gosec // G115: d.Lo <= 2^63 checked above; -2^63 wraps to MinInt64 exactly
}

// NoPartialOverflow reports that no partial sum of the values, in any order,
// leaves int64: Pos <= MaxInt64 and -Neg >= MinInt64.
func (s IntSums) NoPartialOverflow() bool { return s.Pos.LE(maxInt64U) && s.Neg.LE(minInt64Mag) }

// FloatExact reports that every value and every partial sum, in any order,
// lies within ±2^53, so a float64 accumulation of the values is exact.
func (s IntSums) FloatExact() bool { return s.Pos.LE(float53) && s.Neg.LE(float53) }

// IntAggregate is the aggregation of the INTEGER values a [PropIndex.IntAggregate]
// admits: their exact sums and count, and their least and greatest value,
// meaningful when Sums.Count > 0.
//
// An IntAggregate is a plain value and safe for concurrent reads.
type IntAggregate struct {
	Sums     IntSums
	Min, Max int64
}

// IntAggregate aggregates, at snapshot s, the INTEGER values of p's property in
// [lo, hi] held by the entities that carry p's label or type: one scan of the
// Int64 key range, every candidate rechecked (D9a). Values of any other type,
// floats included, are not aggregated (see [PropIndex.HasNonInt]). lo > hi
// yields an empty aggregate. Errors are those of the scan, and a corruption
// error when a rechecked value is not the INTEGER its key says.
func (p *PropIndex) IntAggregate(ctx context.Context, lo, hi int64, s mvcc.Snapshot) (IntAggregate, error) {
	var agg IntAggregate
	c := p.cursor(ctx, s)
	defer c.release()
	c.addIntRange(lo, hi)
	for c.Next() {
		// Next leaves the full encoding of the admitted value in c.lk.enc.
		enc := c.lk.enc
		if len(enc) != 1+8 || enc[0] != classInt {
			return IntAggregate{}, corrupt("integer key range admitted a value that is not an INTEGER")
		}
		v := int64(binary.BigEndian.Uint64(enc[1:]) ^ signBit64) //nolint:gosec // G115: inverse of appendSigned's two's-complement reinterpretation (§12.6)
		if agg.Sums.Count == 0 {
			agg.Min = v
		}
		agg.Max = v // ascending key order: the last value is the greatest
		agg.Sums.addValue(v)
	}
	if err := c.Err(); err != nil {
		return IntAggregate{}, err
	}
	return agg, nil
}

// HasNonInt reports whether, at snapshot s, an entity that carries p's label
// or type holds a value of p's property that is not an INTEGER (a float, a
// string, a list or any other kind). It scans the key ranges below and above
// the Int64 class, every candidate rechecked (D9a), and stops at the first
// admitted one. Errors are those of the scan.
func (p *PropIndex) HasNonInt(ctx context.Context, s mvcc.Snapshot) (bool, error) {
	c := p.cursor(ctx, s)
	defer c.release()
	below := [1]byte{classInt}
	above := [1]byte{classInt + 1}
	c.ranges[0] = seekRange{treeHi: c.push(below[:])}
	c.ranges[1] = seekRange{treeLo: c.push(above[:])}
	c.nr = 2
	if c.Next() {
		return true, nil
	}
	return false, c.Err()
}
