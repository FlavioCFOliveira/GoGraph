package exec

// revtofwd.go — shared reverse-CSR → forward-CSR position mapping (rmp #1692).
//
// A reverse-edge slot encodes an edge whose stored direction is
// (fwdSrc -> revUID), where fwdSrc = revEdges[revPos] and revUID is the vertex
// owning that reverse adjacency. Its forward counterpart lives in fwdSrc's
// forward adjacency at the position whose destination is revUID. The reverse
// CSR is the transpose of the forward CSR, so the mapping is a bijection per
// logical edge.
//
// This logic was first implemented inside [VarLengthExpand] for the
// per-instance multigraph relationship-typing fix (rmp #1685/#1689). It is
// extracted here as a package-level free function so [ShortestPath] and
// [AllShortestPaths] reuse the SAME handle-disambiguated mapping when they emit
// the VLE flat-list encoding, rather than forking the operator (rmp #1692). The
// behaviour is byte-identical to the original method; [VarLengthExpand.Init]
// now delegates to [buildRevToFwd].
//
// PARALLEL edges (a multigraph fwdSrc->revUID pair with several slots) are the
// reason this is not a first-match scan: every reverse slot would otherwise map
// onto the FIRST forward slot, so the relationship hydrator would report one
// merged type and the coalesced property union for every parallel reverse hop.
// Two disambiguation strategies, preferred first:
//
//   - Handle-exact. When both CSRs carry handles, match the reverse slot to the
//     forward slot whose stable handle is identical. csr.BuildReverse keeps one
//     handle per logical edge across both directions, so this recovers the exact
//     instance and is delete-stable. Mirrors [Expand.lookupFwdEdgePosByHandle].
//
//   - Positional-ordinal (fallback when either CSR lacks handles — a pre-handle
//     snapshot). The k-th reverse (fwdSrc->revUID) slot pairs with the k-th
//     forward (fwdSrc->revUID) slot. A pair with one slot degenerates to the
//     original first-match scan.
//
// Entry ^uint64(0) marks "unresolved" (an out-of-range vertex or a missing
// forward counterpart); callers fall back to the synthetic reverse position in
// that rare case.
//
// # The transpose replay, and why it exists for EXACTNESS rather than for speed
//
// Both strategies above have a case they cannot resolve — an out-of-range vertex
// or a missing forward counterpart — and report it as [unresolvedFwdPos], which
// every caller answers by falling back to the synthetic reverse position. For
// hydration that is a serviceable stand-in. For a TYPE FILTER it is not: there is
// nothing to test the edge against, so the check has to stay permissive and admit
// an edge the filter may exclude. That is precisely the hazard rmp #2220 hit and
// #2236 had to remove before a typed two-sided search could be admitted.
//
// [fwdToRevByTranspose] pairs the slots with no unresolvable case at all. Every
// reverse CSR this module builds comes from [csr.CSR.BuildReverse], a
// counting-sort transpose that scatters forward slots into destination buckets in
// (u ascending, then u's own slot order); REPLAYING that scatter reproduces the
// pairing directly, and either validates completely or declines completely.
// [NewRelTypeColumnFor] projects the forward type column along it to obtain a
// reverse type column — an admission answer that is exact for every slot, or
// absent, never permissive (rmp #2251). It used to build a reverse-position bitset
// per query instead ([revTypeAdmitSet], retired with the position-keyed filter map
// it was derived from), which cost O(V+E) once per query AND once per
// relationship-type set; the column is a function of the CSR pair alone and is
// built once for all of them.
//
// The replay is an alternative, not an optimisation, and the measurement says so.
// It is O(V+E) against the scan's O(E·d), yet BenchmarkRevToFwd puts it only
// 1.19× ahead at n=20000 (583 µs against 711 µs) while allocating 2.1× the bytes
// and 3 allocations against 1: the scan's 2M comparisons are sequential array
// reads at roughly 0.35 ns each, whereas the replay's writes scatter across
// destination buckets. Asymptotics did not decide this one. So the scan remains
// the position mapping for every caller — [VarLengthExpand],
// [AllShortestPaths] and [ShortestPath] alike, byte-identical and with its
// allocation profile untouched — and the replay is used only where its exactness
// is load-bearing.
//
// Being a replay of another function's internals, it validates rather than
// assumes. A caller may hand an operator any [CSRAdjacency] as its reverse —
// several in-tree tests pass a placeholder, and a hand-built reverse need not use
// the canonical scatter order — so every paired slot is checked as it is
// produced: the reverse slot must record the forward slot's source, and, when
// both CSRs carry handles, the same handle. One mismatch abandons the replay, and
// the typed two-sided search then declines rather than guessing.
// [TestBuildRevToFwd_TransposeMatchesScan] pins the replay against the scan over
// every fixture shape, so the two provably agree wherever both apply.

import "github.com/FlavioCFOliveira/GoGraph/graph"

// unresolvedFwdPos is the sentinel an entry of the revToFwd mapping carries when
// the reverse slot has no resolvable forward counterpart (an out-of-range vertex
// or a missing forward edge). Callers fall back to the synthetic reverse
// position in that case.
const unresolvedFwdPos = ^uint64(0)

// buildRevToFwd builds the reverse-CSR-position → forward-CSR-position mapping
// for every reverse-edge slot. The returned slice is parallel to revEdges
// (len == len(revEdges)); index it by a reverse-CSR position to obtain the
// forward-CSR position of the SAME physical edge, or [unresolvedFwdPos] when the
// slot has no resolvable forward counterpart.
//
// fwdHandles/revHandles may be nil (a pre-handle snapshot); when
// either is nil the positional-ordinal fallback is used instead of the
// handle-exact pairing.
//
// This is the per-slot scan, unchanged since rmp #1692. The transpose replay the
// file comment describes is NOT wired in here: measurement put it only 1.19×
// ahead while allocating twice the bytes, so it earns its place on exactness
// alone and is used only by [revTypeAdmitSet], where exactness is what matters.
func buildRevToFwd(
	fwdVerts []uint64, fwdEdges []graph.NodeID, fwdHandles []uint64,
	revVerts []uint64, revEdges []graph.NodeID, revHandles []uint64,
) []uint64 {
	out := make([]uint64, len(revEdges))
	useHandles := fwdHandles != nil && revHandles != nil
	for revUID := uint64(0); revUID+1 < uint64(len(revVerts)); revUID++ {
		start, end := revVerts[revUID], revVerts[revUID+1]
		for revPos := start; revPos < end; revPos++ {
			fwdSrc := uint64(revEdges[revPos])
			if fwdSrc+1 >= uint64(len(fwdVerts)) {
				out[revPos] = unresolvedFwdPos
				continue
			}
			fStart, fEnd := fwdVerts[fwdSrc], fwdVerts[fwdSrc+1]
			if useHandles {
				out[revPos] = matchFwdByHandle(fwdEdges, fwdHandles, fStart, fEnd, revUID, revHandles[revPos])
				continue
			}
			// Positional-ordinal fallback: this reverse slot is the
			// ordinal-th (fwdSrc -> revUID) reverse entry; pair it with the
			// ordinal-th matching forward entry.
			ordinal := uint64(0)
			for rp := start; rp <= revPos; rp++ {
				if uint64(revEdges[rp]) == fwdSrc {
					ordinal++
				}
			}
			out[revPos] = matchFwdByOrdinal(fwdEdges, fStart, fEnd, revUID, ordinal)
		}
	}
	return out
}

// matchFwdByHandle returns the forward position in [fStart,fEnd) whose
// destination is revUID and whose stable handle equals handle, or
// [unresolvedFwdPos] when none matches.
// Since rmp #2141/#2142 the forward run is destination-ordered, so this is
// O(log d + r) — binary-search to the destination run, then walk only that run to
// match the handle — rather than O(d).
func matchFwdByHandle(fwdEdges []graph.NodeID, fwdHandles []uint64, fStart, fEnd, revUID, handle uint64) uint64 {
	lo, hi := dstRun(fwdEdges, fStart, fEnd, revUID)
	for fp := lo; fp < hi; fp++ {
		if fwdHandles[fp] == handle {
			return fp
		}
	}
	return unresolvedFwdPos
}

// projectFwdToRevByTranspose pairs each forward-CSR position with the reverse-CSR
// position of the same physical edge and hands the pair to apply, by replaying the
// counting-sort scatter [csr.CSR.BuildReverse] performs: walking the forward CSR
// in (u ascending, slot order), the k-th arc into destination v lands at reverse
// position revVerts[v]+k. It reports whether the reverse CSR really is that
// transpose.
//
// Cost is O(V+E) time and one []uint64 of len(revVerts) — no adjacency scanning,
// which is the whole point (see the file comment).
//
// # What is validated, and why the validation is sufficient
//
// The replay computes a candidate pairing from the FORWARD CSR alone, so it must
// prove the reverse CSR agrees rather than assume it:
//
//   - the slice shapes must be those of a transpose (equal edge counts, equal
//     vertex-offset lengths) — a placeholder reverse CSR fails here;
//   - the reverse bucket for v must have room for the arc (revPos < revVerts[v+1]),
//     so a reverse CSR with a different in-degree distribution cannot be misread;
//   - the reverse slot must record this arc's source u, which pins the pairing to
//     the right (u,v) pair;
//   - when both CSRs carry handles, the reverse slot's handle must equal the
//     forward slot's, which pins WHICH of several parallel u→v arcs it is —
//     BuildReverse copies the handle to exactly the slot this replay computes.
//
// With handles present the pairing is therefore edge-exact. Without them the
// parallel arcs of one (u,v) pair are indistinguishable in both CSRs, so any
// pairing among them is equally correct — and the replay's is the k-th-to-k-th
// pairing, which is precisely what [matchFwdByOrdinal] defines.
// # It PROJECTS rather than materialising a mapping
//
// Every caller wants to carry something ALONG the pairing, not to keep the pairing
// itself, so each validated pair is handed to apply. Materialising it instead
// costs one uint64 per forward arc — 7.68 MB on the 960k-arc cypher_scale fixture,
// which showed up as a +22.55% B/op regression on the cold-engine benchmark while
// the structure being built accounted for only 7.32 MB of it.
//
// # apply may be called before a later validation fails
//
// The replay validates each pair as it produces it, so a run that ultimately
// returns false will already have applied every pair up to the failure. A caller
// must therefore either overwrite every destination on its fallback path (which
// [NewRelTypeColumnFor] does) or project into a scratch of its own.
func projectFwdToRevByTranspose(
	fwdVerts []uint64, fwdEdges []graph.NodeID, fwdHandles []uint64,
	revVerts []uint64, revEdges []graph.NodeID, revHandles []uint64,
	apply func(fwdPos, revPos uint64),
) bool {
	if len(revEdges) != len(fwdEdges) ||
		len(revVerts) != len(fwdVerts) ||
		len(fwdVerts) == 0 {
		return false
	}
	useHandles := fwdHandles != nil && revHandles != nil &&
		len(fwdHandles) >= len(fwdEdges) && len(revHandles) >= len(revEdges)

	cursor := acquireTransposeCursor(len(revVerts))
	defer releaseTransposeCursor(cursor)
	for u := uint64(0); u+1 < uint64(len(fwdVerts)); u++ {
		for k := fwdVerts[u]; k < fwdVerts[u+1]; k++ {
			v := uint64(fwdEdges[k])
			if v+1 >= uint64(len(revVerts)) {
				return false
			}
			revPos := revVerts[v] + (*cursor)[v]
			if revPos >= revVerts[v+1] {
				return false
			}
			(*cursor)[v]++
			if uint64(revEdges[revPos]) != u {
				return false
			}
			if useHandles && revHandles[revPos] != fwdHandles[k] {
				return false
			}
			apply(k, revPos)
		}
	}
	return true
}

// matchFwdByOrdinal returns the ordinal-th (1-based) forward position in
// [fStart,fEnd) whose destination is revUID, or [unresolvedFwdPos] when fewer
// than ordinal such positions exist.
// Since rmp #2141/#2142 every slot sharing a destination forms one CONTIGUOUS
// run, so the ordinal-th match is simply the ordinal-th element of that run:
// O(log d) with no scan at all. ordinal is 1-based, as the caller counts it.
func matchFwdByOrdinal(fwdEdges []graph.NodeID, fStart, fEnd, revUID, ordinal uint64) uint64 {
	if ordinal == 0 {
		return unresolvedFwdPos
	}
	lo, hi := dstRun(fwdEdges, fStart, fEnd, revUID)
	if fp := lo + ordinal - 1; fp < hi {
		return fp
	}
	return unresolvedFwdPos
}

// revToFwdMemo holds one [buildRevToFwd] result together with the identity of the
// six CSR arrays it was built from, so an operator re-Init'd with the SAME CSR
// pair reuses the table instead of rebuilding it (rmp #2243, #2244).
//
// # Why Init is the wrong place for an unguarded build
//
// Init is not called once per query. A traversal whose source comes from an outer
// pattern sits under a CorrelatedApply, which re-Inits its inner plan for every
// outer row, so an unguarded O(V+E) build runs once per outer ROW. On the r4audit
// harness that is 200 identical builds per query.
//
// # Why the key is the arrays and not a once-only flag
//
// [ShortestPath] once guarded the same build with a once-only flag. That relied
// on the operator seeing one CSR pair for its whole life, which [AdjacencySource]
// does not promise: the pair is resolved at every Init (rmp #2317), so a
// statement that writes edges between two Inits may hand the operator a
// different pair, and the flag then served the old pair's table (rmp #3190,
// TestShortestPath_ReInitOverADifferentPairMatchesAFreshOperator). All three
// operators now use this memo. Keying on the arrays makes reuse exact by
// construction. A CSR snapshot is immutable once built, so two calls naming the
// same arrays at the same lengths name the same contents; and because the memo
// holds pointers into the arrays it was built from, those arrays cannot be freed
// and their addresses reused while it holds them, so a stale table can never be
// mistaken for a current one.
//
// The memo is deliberately NOT cleared by an operator's Close: CorrelatedApply
// Closes and re-Inits the same instance, and keeping the table across that is
// the point. It retains at most one CSR pair beyond the operator's current one.
//
// A revToFwdMemo is not safe for concurrent use; it belongs to one operator.
type revToFwdMemo struct {
	fwdVerts, fwdHandles, revVerts, revHandles *uint64
	fwdEdges, revEdges                         *graph.NodeID
	lens                                       [6]int
	table                                      []uint64
	built                                      bool
}

// get returns the reverse→forward position table for the given CSR arrays,
// building it only when they differ from the arrays of the previous call.
func (m *revToFwdMemo) get(
	fwdVerts []uint64, fwdEdges []graph.NodeID, fwdHandles []uint64,
	revVerts []uint64, revEdges []graph.NodeID, revHandles []uint64,
) []uint64 {
	lens := [6]int{len(fwdVerts), len(fwdEdges), len(fwdHandles), len(revVerts), len(revEdges), len(revHandles)}
	fv, fe, fh := firstElem(fwdVerts), firstElem(fwdEdges), firstElem(fwdHandles)
	rv, re, rh := firstElem(revVerts), firstElem(revEdges), firstElem(revHandles)
	if m.built && m.lens == lens &&
		m.fwdVerts == fv && m.fwdEdges == fe && m.fwdHandles == fh &&
		m.revVerts == rv && m.revEdges == re && m.revHandles == rh {
		return m.table
	}
	m.table = buildRevToFwd(fwdVerts, fwdEdges, fwdHandles, revVerts, revEdges, revHandles)
	m.fwdVerts, m.fwdEdges, m.fwdHandles = fv, fe, fh
	m.revVerts, m.revEdges, m.revHandles = rv, re, rh
	m.lens = lens
	m.built = true
	return m.table
}

// RevToFwdSource returns a reverse→forward position table SHARED across
// operators for the CSR pair (fwd, rev), or nil when it holds none for that exact
// pair (rmp #3328).
//
// # Why operators need one
//
// [revToFwdMemo] amortises the O(V+E) build across the re-Inits of ONE operator,
// but the operator tree is rebuilt for every execution of a statement, so a query
// repeated against an unchanged graph rebuilt the whole table every time —
// 85–87 % of CPU on the Portal BASE `<-[:T*a..b]-` queries at 8 workers. The table
// is a pure function of the pair, so whoever caches the pair can cache it too.
//
// # The contract an implementation must honour
//
//   - A non-nil result MUST equal [BuildRevToFwd](fwd, rev) element for element.
//     The simplest way to honour it is to build it with that function.
//   - It MUST be immutable: every operator reads it and none writes it, from as
//     many goroutines as share the pair.
//   - It MUST be safe for concurrent use.
//
// nil is always a correct answer: the operator then builds its own table through
// its [revToFwdMemo], exactly as without a source.
type RevToFwdSource func(fwd, rev CSRAdjacency) []uint64

// BuildRevToFwd builds the reverse-CSR-position → forward-CSR-position table of
// the pair (fwd, rev): the table [VarLengthExpand], [ShortestPath] and
// [AllShortestPaths] build for a reverse-traversing search, indexed by reverse
// position, with [unresolvedFwdPos] (^uint64(0)) for a slot that has no forward
// counterpart. It is exported for a [RevToFwdSource] implementation, which must
// return exactly this table.
func BuildRevToFwd(fwd, rev CSRAdjacency) []uint64 {
	return buildRevToFwd(
		fwd.VerticesSlice(), fwd.EdgesSlice(), fwd.HandlesSlice(),
		rev.VerticesSlice(), rev.EdgesSlice(), rev.HandlesSlice(),
	)
}

// resolve returns the table for the pair (fwd, rev), whose arrays the remaining
// arguments are: src's shared table when src is non-nil and holds one for the
// pair, otherwise the memoised per-operator table ([revToFwdMemo.get]).
func (m *revToFwdMemo) resolve(
	src RevToFwdSource, fwd, rev CSRAdjacency,
	fwdVerts []uint64, fwdEdges []graph.NodeID, fwdHandles []uint64,
	revVerts []uint64, revEdges []graph.NodeID, revHandles []uint64,
) []uint64 {
	if src != nil {
		if t := src(fwd, rev); t != nil {
			return t
		}
	}
	return m.get(fwdVerts, fwdEdges, fwdHandles, revVerts, revEdges, revHandles)
}

// firstElem returns a pointer to s[0], or nil for an empty slice. Two slices
// with the same first element and the same length view the same array range.
func firstElem[T any](s []T) *T {
	if len(s) == 0 {
		return nil
	}
	return &s[0]
}
