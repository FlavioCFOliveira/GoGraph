package csr

// radix.go — LSD radix ordering of long neighbour runs (rmp #3050).
//
// The least-significant-digit byte radix sort below is ported from
// github.com/shawnsmithdev/zermelo/v2 (zermelo.go, sortBYOB) at commit
// 385516e4283fc35531fbd7cd2e6c017d87703148, and adapted: it sorts packed
// (destination, input position) keys instead of bare integers, builds every
// digit's histogram in one pass, skips a pass whose digit is constant across
// the run, and applies the resulting permutation to the parallel columns.
// [radixSortCutoff] is zermelo's measured comparison-sort cutoff for 64-bit
// keys (compSortCutoff64).
//
// zermelo is distributed under the MIT License:
//
//	The MIT License (MIT)
//
//	Copyright (c) 2014 Shawn Smith
//
//	Permission is hereby granted, free of charge, to any person obtaining a copy
//	of this software and associated documentation files (the "Software"), to deal
//	in the Software without restriction, including without limitation the rights
//	to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
//	copies of the Software, and to permit persons to whom the Software is
//	furnished to do so, subject to the following conditions:
//
//	The above copyright notice and this permission notice shall be included in all
//	copies or substantial portions of the Software.
//
//	THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
//	IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
//	FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
//	AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
//	LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
//	OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
//	SOFTWARE.
//
// # Why the result is identical to the merge sort's
//
// The ordering contract (order.go) is a STABLE sort by the total key
// (destination, handle). A stable sort's output is unique, so any stable
// algorithm reproduces it exactly. The radix pass sorts by destination only and
// is stable because each key carries its input position in its low 32 bits, so
// no two keys are equal. Each group of equal destinations is then ordered by
// handle with the stable [mergeSortRun]. Stable by destination, then stable by
// handle within a destination, is the stable sort by (destination, handle).

import (
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// radixSortCutoff is the run length above which [OrderRuns] uses
// [radixSortRun] instead of [mergeSortRun].
const radixSortCutoff = 256

// radixSortRun orders one run in place by the total key (destination, handle),
// moving the parallel columns under the same permutation, and reports true. It
// reports false, leaving the run untouched, when the packed key cannot represent
// the run: a destination above math.MaxUint32 or a run longer than 2^32 slots.
// The caller then falls back to [mergeSortRun].
//
// keys and buf must each hold at least len(edges) values. The column scratch
// buffers follow [mergeSortRun]'s contract. It allocates nothing.
func radixSortRun[W any](
	edges []graph.NodeID, weights []W, handles []uint64,
	keys, buf []uint64,
	scratchD []graph.NodeID, scratchW []W, scratchH []uint64,
) bool {
	n := len(edges)
	if uint64(n) > math.MaxUint32+1 {
		return false
	}
	keys, buf = keys[:n], buf[:n]

	// One pass builds the packed keys and the histogram of every destination
	// byte. A permutation does not change a histogram, so the counts stay valid
	// for every later pass.
	var counts [4][256]int
	for i, d := range edges {
		if d > math.MaxUint32 {
			return false
		}
		keys[i] = uint64(d)<<32 | uint64(i)
		counts[0][uint8(d)]++
		counts[1][uint8(d>>8)]++
		counts[2][uint8(d>>16)]++
		counts[3][uint8(d>>24)]++
	}

	from, to := keys, buf
	for p := range counts {
		c := &counts[p]
		shift := uint(32 + 8*p)
		// A digit shared by every key makes the pass an identity permutation.
		if c[uint8(from[0]>>shift)] == n {
			continue
		}
		sum := 0
		for b, cnt := range c {
			c[b] = sum
			sum += cnt
		}
		for _, k := range from {
			b := uint8(k >> shift)
			to[c[b]] = k
			c[b]++
		}
		from, to = to, from
	}

	// from holds the keys in order. The destination is the key's high half, so
	// the edges column is rewritten directly; the other columns are gathered
	// through the input position in the low half.
	if weights != nil {
		for k, key := range from {
			scratchW[k] = weights[uint32(key)]
		}
		copy(weights, scratchW[:n])
	}
	if handles != nil {
		for k, key := range from {
			scratchH[k] = handles[uint32(key)]
		}
		copy(handles, scratchH[:n])
	}
	for k, key := range from {
		edges[k] = graph.NodeID(key >> 32)
	}

	if handles == nil {
		return true
	}
	// Order each group of parallel slots (equal destination) by handle.
	for lo := 0; lo < n; {
		hi := lo + 1
		for hi < n && edges[hi] == edges[lo] {
			hi++
		}
		if hi-lo > 1 {
			mergeSortRun(edges[lo:hi], subSlice(weights, uint64(lo), uint64(hi)), handles[lo:hi],
				scratchD, scratchW, scratchH)
		}
		lo = hi
	}
	return true
}
