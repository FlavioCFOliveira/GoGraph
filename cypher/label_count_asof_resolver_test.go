package cypher

// label_count_asof_resolver_test.go — [lpgLabelResolver.ResolveLabelCountAsOf]
// (rmp #2773).
//
// The resolver is the seam between the operator and the substrate. These tests
// pin the method's contract at that seam: the same answer as the bitmap.
//
// Race-clean; short layer. No metrics backend is installed, but these share the
// package's fixtures and do not call t.Parallel().

import "testing"

// TestResolveLabelCountAsOf_AgreesWithTheBitmapUnderLiveHistory pins the
// method's contract with a snapshot-pinned resolver while a held reader keeps a
// later write's history live: it answers, and its answer is the filtered
// bitmap's cardinality and the fixture's node count. The in-memory engine's
// exact-count decline and the label-index clone this test once measured were
// deleted with that engine (D642).
func TestResolveLabelCountAsOf_AgreesWithTheBitmapUnderLiveHistory(t *testing.T) {
	eng := newSharedEntryRig(t)
	// The resolver is pinned BEFORE the write, exactly as Engine.Run pins one for
	// the duration of a statement.
	src := pinnedStatsSource(t, eng)
	liveHistory(t, eng.g, "asof-resolver")

	got, ok := src.ResolveLabelCountAsOf("N")
	if !ok {
		t.Fatal("ResolveLabelCountAsOf declined; the live resolver must always answer")
	}
	// The oracle is the SCAN's own answer, not a constant: the two are the same
	// question and may never disagree.
	if want := int64(src.ResolveLabelBitmap("N").GetCardinality()); got != want {
		t.Errorf("ResolveLabelCountAsOf(N) = %d, the filtered bitmap's cardinality is %d", got, want)
	}
	if got != sharedEntryNodes {
		t.Errorf("ResolveLabelCountAsOf(N) = %d, want %d — and if the bitmap agrees with a "+
			"wrong number, both paths are wrong", got, sharedEntryNodes)
	}
}

// TestResolveLabelCountAsOf_UnknownLabelIsZero pins the boundary the operator
// relies on: an unknown label counts zero and answers ok, matching the empty
// bitmap ResolveLabelBitmap returns, so the operator never falls through to a
// bitmap resolve for a label nothing carries.
func TestResolveLabelCountAsOf_UnknownLabelIsZero(t *testing.T) {
	src := pinnedStatsSource(t, newSharedEntryRig(t))
	got, ok := src.ResolveLabelCountAsOf("NeverInternedLabel")
	if !ok || got != 0 {
		t.Fatalf("ResolveLabelCountAsOf(unknown) = (%d, %v), want (0, true)", got, ok)
	}
	if card := src.ResolveLabelBitmap("NeverInternedLabel").GetCardinality(); card != 0 {
		t.Fatalf("the bitmap for an unknown label has cardinality %d, want 0: the two "+
			"answers must agree", card)
	}
}
