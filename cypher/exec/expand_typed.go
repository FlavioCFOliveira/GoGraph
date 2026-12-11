package exec

// expand_typed.go — the typed traversal of [Expand] over a [RelTypeIndex]
// (rmp #3332).
//
// A typed hop used to read every slot of a source's run and test each slot's
// type. With an index it reads only the slots of the accepted types: the cursor
// walks a SELECTION — a type block of the index, or the merge of several — and
// maps each entry back to its CSR position. Everything downstream of the
// position (the type test, cyphermorphism, the destination gates, the emitted
// identity, multiplicity) is unchanged, and the selection is in run order, so
// the rows and their order are exactly the full scan's.
//
// The index is used only when it is the shared index of THIS Init's pair and
// column, as the [RelTypeIndexSource] reports. A live run (a write transaction's
// per-source adjacency, rmp #2883), a hop with no type filter, and a run of at
// most [typedMinRun] slots keep the full scan.

// WithRelTypeIndexSource sets the source of the shared [RelTypeIndex] a typed
// hop walks (rmp #3332). nil, the default, scans every slot of each run and
// tests its type. Returns op for chaining; call before Init.
func (op *Expand) WithRelTypeIndexSource(src RelTypeIndexSource) *Expand {
	if src == nil {
		op.typed = nil
		return op
	}
	op.typed = &expandTyped{src: src}
	return op
}

// RelTypeIndexServed reports whether THIS Init walks a type index. It is a
// diagnostic seam for tests that must prove the typed path fired.
func (op *Expand) RelTypeIndexServed() bool {
	return op.typed != nil && op.typed.idx != nil
}

// resolveTypeIndex decides, once per Init, whether this hop walks a type index,
// and resolves the accepted codes it walks. It consults the shared source only
// when the pair or the column differs from the previous Init's.
func (op *Expand) resolveTypeIndex() {
	t := op.typed
	if t == nil {
		return
	}
	t.idx = nil
	if op.edgeType == "" || !op.admit.Active() || (op.live != nil && op.live.src != nil) {
		return
	}
	col := op.admit.col
	// The pair is identified by its arrays, never by comparing the interfaces:
	// an implementation need not be a comparable type.
	fv, fe, re := firstElem(op.fwdVerts), firstElem(op.fwdEdges), firstElem(op.revEdges)
	if !t.lastValid || t.lastCol != col || t.lastFwdVerts != fv || t.lastFwdEdges != fe ||
		t.lastRevEdges != re || t.lastFwdLen != len(op.fwdEdges) || t.lastRevLen != len(op.revEdges) {
		t.lastIdx = t.src(op.fwd, op.rev, col)
		t.lastFwdVerts, t.lastFwdEdges, t.lastRevEdges = fv, fe, re
		t.lastFwdLen, t.lastRevLen = len(op.fwdEdges), len(op.revEdges)
		t.lastCol, t.lastValid = col, true
	}
	idx := t.lastIdx
	if idx == nil || idx.col != col || len(idx.fwdPerm) != len(op.fwdEdges) {
		return
	}
	if op.dir != DirOut && idx.revPerm != nil && len(idx.revPerm) != len(op.revEdges) {
		return
	}
	t.accept = op.admit.mask.appendCodes(t.accept[:0])
	t.idx = idx
}

// selectFwdTyped narrows the forward cursor, just loaded with the source's whole
// run, to the selection of the accepted types.
//
// # A selected slot needs no type test
//
// Every slot of the selection carries one of t.accept, which is exactly the set
// of codes the admission mask accepts ([RelTypeMask.appendCodes]); the index
// serves only the admission view's own column ([Expand.resolveTypeIndex]) and is
// never built over an arc carrying a second type ([BuildRelTypeIndex]). So
// [RelTypeAdmit.Fwd] answers true for every selected slot, and
// [Expand.advanceFwdEdge] does not ask it (rmp #3354).
func (op *Expand) selectFwdTyped() {
	s, e := op.fwdStart, op.fwdEnd
	if e-s <= typedMinRun {
		return
	}
	t := op.typed
	var sel []uint32
	sel, t.fwdBuf, t.fwdTmp = selectTyped(t.idx.col.fwdCodes, t.idx.fwdPerm, s, e, t.accept, t.fwdBuf, t.fwdTmp)
	op.fwdSel, op.fwdSelBase = sel, s
	op.fwdStart, op.fwdEnd = 0, uint64(len(sel))
}

// selectRevTyped is [Expand.selectFwdTyped] for the reverse cursor, when the
// index carries the reverse permutation. That permutation exists only when the
// column resolves every reverse slot to exactly one type, so
// [RelTypeAdmit.Rev] would answer (true, true) for every selected slot and
// [Expand.advanceRevEdge] does not ask it (rmp #3354).
func (op *Expand) selectRevTyped() {
	t := op.typed
	if t.idx.revPerm == nil {
		return
	}
	s, e := op.revStart, op.revEnd
	if e-s <= typedMinRun {
		return
	}
	var sel []uint32
	sel, t.revBuf, t.revTmp = selectTyped(t.idx.col.revCodes, t.idx.revPerm, s, e, t.accept, t.revBuf, t.revTmp)
	op.revSel, op.revSelBase = sel, s
	op.revStart, op.revEnd = 0, uint64(len(sel))
}

// HasDstAdmit reports whether a far-endpoint predicate has been pushed into this
// traversal ([Expand.WithDstAdmit]), so a planner does not replace one it did
// not set.
func (op *Expand) HasDstAdmit() bool { return op.dstAdmit != nil }
