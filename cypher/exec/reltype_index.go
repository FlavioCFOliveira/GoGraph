package exec

// reltype_index.go — the per-direction relationship-type permutation that lets
// a typed expand visit only the arcs of the types it asks for (rmp #3332).
//
// # What it fixes
//
// A source's neighbour run is ordered by (destination, handle), so the arcs of
// one type are scattered through it, and a typed expand used to read every slot
// of the run and discard the wrong types: 91.8 % of the 689.6 M slots read on the
// Portal BASE profile were discarded.
//
// # The structure
//
// For each direction, perm holds, for every node's run [s, e), the run's relative
// offsets stably sorted by type code. Because the sort is stable and the run is
// (destination, handle)-ordered, the offsets of one type stay in ascending order,
// so walking a type block visits that type's arcs in exactly the order the full
// scan emits them. A type block is located by binary search over the codes of
// the permuted positions, so no per-node offset table is needed: the cost is
// O(k log d) per source for k accepted types, then O(matching arcs).
//
// The CSR itself is untouched. Reordering the runs by (type, destination) was
// rejected because the flat (destination, handle) order is what the expand-into
// seek, the intersection operators, the reverse→forward table and the on-disk
// slot order rely on (graph-theory-expert, rmp #3332 FINDING #3643).
//
// # When there is no index
//
// [BuildRelTypeIndex] returns nil — and the operator keeps the full scan — when
// any arc carries more than one type (the Go API's patch list): one permutation
// cannot place an arc in two blocks. The reverse permutation is built only when
// every reverse slot's type is known ([RelTypeAdmit.RevExact] and no reverse
// patch list); otherwise the reverse direction keeps the full scan.
//
// # Ownership and concurrency
//
// A RelTypeIndex is immutable once built and safe for concurrent use. It is keyed
// to the exact CSR pair and [RelTypeColumn] it was built from, exactly as the
// column is keyed to its pair: applied to another pair it would name other arcs.

import (
	"math/bits"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// RelTypeIndex is the per-direction type permutation of one CSR pair and its
// [RelTypeColumn]. Build one with [BuildRelTypeIndex].
//
// A RelTypeIndex is immutable once built and safe for concurrent use.
type RelTypeIndex struct {
	// col is the column the permutations were derived from. An operator uses the
	// index only when its own admission view reads this same column.
	col *RelTypeColumn
	// fwdPerm[s+i] is the i-th offset, by stable type order, of the run that
	// starts at forward position s. len == len(forward arcs).
	fwdPerm []uint32
	// revPerm is the same over the reverse runs, or nil when the reverse types
	// are not exact.
	revPerm []uint32
}

// RelTypeIndexSource returns a [RelTypeIndex] SHARED across operators for the
// CSR pair (fwd, rev) and the column col, or nil when it holds none for exactly
// that pair and column (rmp #3332).
//
// # The contract an implementation must honour
//
//   - A non-nil result MUST be what [BuildRelTypeIndex](fwd, rev, col) returns.
//   - It MUST be immutable and safe for concurrent use.
//
// nil is always a correct answer: the operator then scans every slot of each
// run and tests its type, exactly as without a source.
type RelTypeIndexSource func(fwd, rev CSRAdjacency, col *RelTypeColumn) *RelTypeIndex

// BuildRelTypeIndex builds the type permutations of the pair (fwd, rev) from
// col, or returns nil when no index can describe the pair: a nil argument, a
// column not sized to the pair, or a forward arc carrying more than one type.
// The reverse permutation is present only when col resolves every reverse slot
// to exactly one type.
//
// The build is O(V + E) per direction: one stable counting sort per run whose
// codes are not already ordered.
func BuildRelTypeIndex(fwd, rev CSRAdjacency, col *RelTypeColumn) *RelTypeIndex {
	if fwd == nil || col == nil || col.fwdExtra != nil {
		return nil
	}
	fwdPerm, ok := buildTypePerm(fwd.VerticesSlice(), col.fwdCodes, len(fwd.EdgesSlice()))
	if !ok {
		return nil
	}
	idx := &RelTypeIndex{col: col, fwdPerm: fwdPerm}
	if rev != nil && col.revExact && col.revExtra == nil {
		if revPerm, rok := buildTypePerm(rev.VerticesSlice(), col.revCodes, len(rev.EdgesSlice())); rok {
			idx.revPerm = revPerm
		}
	}
	return idx
}

// RelTypeIndexBytes reports the resident footprint of the permutations: 4 bytes
// per indexed arc per direction. It does not count the column or the CSR.
func (x *RelTypeIndex) RelTypeIndexBytes() int64 {
	if x == nil {
		return 0
	}
	return int64(len(x.fwdPerm)+len(x.revPerm)) * 4
}

// buildTypePerm returns the stable type permutation of every run of verts over
// codes, or ok false when codes is not sized to the arcs or a run lies outside
// them.
func buildTypePerm(verts []uint64, codes []uint32, arcs int) (perm []uint32, ok bool) {
	if len(codes) != arcs {
		return nil, false
	}
	perm = make([]uint32, arcs)
	if arcs == 0 || len(verts) < 2 {
		return perm, true
	}
	rank, ranks := codeRanks(codes)
	var counts []uint32
	for u := 0; u+1 < len(verts); u++ {
		s, e := verts[u], verts[u+1]
		if e < s || e > uint64(arcs) || e-s > uint64(^uint32(0)) {
			return nil, false
		}
		run := codes[s:e]
		out := perm[s:e]
		if codesOrdered(run) {
			for i := range out {
				out[i] = uint32(i)
			}
			continue
		}
		if counts == nil {
			counts = make([]uint32, ranks+1)
		}
		clear(counts)
		for _, c := range run {
			counts[rank(c)+1]++
		}
		for r := 1; r < len(counts); r++ {
			counts[r] += counts[r-1]
		}
		for i, c := range run {
			r := rank(c)
			out[counts[r]] = uint32(i)
			counts[r]++
		}
	}
	return perm, true
}

// codesOrdered reports whether run is non-decreasing, which is the identity
// permutation's precondition and the common case for a node of one type.
func codesOrdered(run []uint32) bool {
	for i := 1; i < len(run); i++ {
		if run[i] < run[i-1] {
			return false
		}
	}
	return true
}

// denseRankLimit bounds the code value a dense rank table is built for. Codes
// are LabelIDs plus one, and a schema shares that space between node labels and
// relationship types, so it is small in practice; above the limit a map is used.
const denseRankLimit = 1 << 20

// codeRanks returns a function mapping each code of codes to its rank among the
// distinct codes, ascending, and the number of distinct codes. Rank order equals
// code order, which is what keeps type blocks searchable by code.
func codeRanks(codes []uint32) (rank func(uint32) uint32, n int) {
	var maxCode uint32
	for _, c := range codes {
		maxCode = max(maxCode, c)
	}
	if maxCode < denseRankLimit {
		table := make([]uint32, uint64(maxCode)+1)
		for _, c := range codes {
			table[c] = 1
		}
		for c := range table {
			if table[c] != 0 {
				table[c] = uint32(n)
				n++
			}
		}
		return func(c uint32) uint32 { return table[c] }, n
	}
	seen := make(map[uint32]struct{})
	for _, c := range codes {
		seen[c] = struct{}{}
	}
	sorted := make([]uint32, 0, len(seen))
	for c := range seen {
		sorted = append(sorted, c)
	}
	slices.Sort(sorted)
	m := make(map[uint32]uint32, len(sorted))
	for i, c := range sorted {
		m[c] = uint32(i)
	}
	return func(c uint32) uint32 { return m[c] }, len(sorted)
}

// typeBlock returns the half-open range [lo, hi) of perm indices, within the
// run [s, e), whose arcs carry code. The block is empty when no arc does.
func typeBlock(codes, perm []uint32, s, e uint64, code uint32) (lo, hi uint64) {
	lo = typeLowerBound(codes, perm, s, s, e, code)
	if code == ^uint32(0) {
		return lo, e
	}
	return lo, typeLowerBound(codes, perm, s, lo, e, code+1)
}

// typeLowerBound returns the first perm index i in [from, e) whose arc carries a
// code of at least code; the arc at perm index i of the run starting at s is
// position s+perm[i].
func typeLowerBound(codes, perm []uint32, s, from, e uint64, code uint32) uint64 {
	lo, hi := from, e
	for lo < hi {
		mid := lo + (hi-lo)/2
		if codes[s+uint64(perm[mid])] < code {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// appendCodes appends every code the mask accepts, ascending, to dst.
func (m *RelTypeMask) appendCodes(dst []uint32) []uint32 {
	for w := m.lo; w != 0; w &= w - 1 {
		dst = append(dst, uint32(bits.TrailingZeros64(w))+1)
	}
	for i, word := range m.hi {
		for w := word; w != 0; w &= w - 1 {
			lid := uint64(i+1)*64 + uint64(bits.TrailingZeros64(w))
			dst = append(dst, uint32(lid)+1)
		}
	}
	return dst
}

// selectTyped returns the perm indices of the run [s, e) whose arcs carry one of
// codes, in ascending run-offset order — the order the full scan visits them.
// One code is a sub-slice of perm; several are merged into buf, which is
// returned for reuse alongside the selection.
func selectTyped(codes, perm []uint32, s, e uint64, accept, buf, tmp []uint32) (sel, newBuf, newTmp []uint32) {
	if len(accept) == 1 {
		lo, hi := typeBlock(codes, perm, s, e, accept[0])
		return perm[lo:hi:hi], buf, tmp
	}
	buf = buf[:0]
	for _, code := range accept {
		lo, hi := typeBlock(codes, perm, s, e, code)
		if lo == hi {
			continue
		}
		block := perm[lo:hi]
		if len(buf) == 0 {
			buf = append(buf, block...)
			continue
		}
		tmp = mergeAscending(tmp[:0], buf, block)
		buf, tmp = tmp, buf
	}
	if buf == nil {
		// A non-nil empty selection keeps the operator in typed mode, which is
		// what makes an empty match cost nothing rather than a full scan.
		buf = make([]uint32, 0, 1)
	}
	return buf, buf, tmp
}

// mergeAscending appends the ascending merge of a and b to dst.
func mergeAscending(dst, a, b []uint32) []uint32 {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if a[i] <= b[j] {
			dst = append(dst, a[i])
			i++
		} else {
			dst = append(dst, b[j])
			j++
		}
	}
	dst = append(dst, a[i:]...)
	return append(dst, b[j:]...)
}

// lowerBoundDstSel returns the first index i in [from, to) of sel whose arc's
// destination, edges[base+sel[i]], is at least dst. sel must be in ascending
// run-offset order, which makes the destinations non-decreasing.
func lowerBoundDstSel(edges []graph.NodeID, base uint64, sel []uint32, from, to, dst uint64) uint64 {
	lo, hi := from, to
	for lo < hi {
		mid := lo + (hi-lo)/2
		if uint64(edges[base+uint64(sel[mid])]) < dst {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// dstRunSel is [dstRun] over a typed selection: the index range of sel, within
// [from, to), whose arcs land on dst.
func dstRunSel(edges []graph.NodeID, base uint64, sel []uint32, from, to, dst uint64) (lo, hi uint64) {
	lo = lowerBoundDstSel(edges, base, sel, from, to, dst)
	hi = lo
	for hi < to && uint64(edges[base+uint64(sel[hi])]) == dst {
		hi++
	}
	return lo, hi
}
