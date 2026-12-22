package cypher

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestKnownWidth checks when a remembered width is trusted.
func TestKnownWidth(t *testing.T) {
	testfw.Begin(t)
	leaf, parent := ir.NewAllNodesScan("n"), ir.NewAllNodesScan("m")
	schema := map[string]int{"n": 4, "expression key": 4}
	b := &buildOpts{}

	b.enterNode()
	b.noteWidth(leaf, schema, 5)
	b.leaveNode(leaf)
	if !b.width.fits(schema) || b.columns(schema) != 5 {
		t.Errorf("a noted width is forgotten: %+v", b.width)
	}
	schema["added"] = 9
	if got := b.columns(schema); got != 10 {
		t.Errorf("width %d after a column was added, want 10", got)
	}

	b.enterNode() // no parent handed the width in
	if b.width.fits(schema) {
		t.Error("a node starts from a width its parent did not hand it")
	}
	b.noteWidth(leaf, schema, 10)
	b.leaveNode(parent) // the parent of leaf noted nothing itself
	if b.width.fits(schema) {
		t.Error("a width survives a node that noted none")
	}

	b.columns(schema)
	b.handWidth()
	b.enterNode()
	if !b.width.fits(schema) {
		t.Error("a handed width is forgotten")
	}
	b.leaveNode(leaf)
	if b.width.fits(schema) {
		t.Error("a handed width survives a node that did not keep it")
	}
}
