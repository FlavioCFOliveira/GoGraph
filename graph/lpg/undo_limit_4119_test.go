package lpg_test

// Regression test of rmp #4119: what the commit does after a write that
// undo.ErrTxUndoLimit refused.
//
// Layer: short.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestCommitAfterTheUndoLimit_4119: the caller ignores the refusal and commits. A write
// refused before any change leaves the earlier writes to be stored; one that stopped
// half-way makes the commit fail and store nothing.
func TestCommitAfterTheUndoLimit_4119(t *testing.T) {
	testfw.Begin(t)
	const maxTxUndo = 256 << 10
	value := func(c string) lpg.PropertyValue { return lpg.StringValue(c + strings.Repeat("-", 900)) }

	t.Run("refused whole", func(t *testing.T) {
		testfw.Begin(t)
		const nodes = 600 // their old values are more than maxTxUndo
		open := func(limit int64) *store4102 {
			s := openStore4102(t, limit)
			for i := range nodes {
				s.must(s.g.SetNodeProperty(fmt.Sprint("n", i), "v", value("old")))
			}
			return s
		}
		s := open(maxTxUndo)
		var werr error
		writes := 0
		cerr := s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
			w := s.g.Writer(tx)
			if err := w.AddNode("earlier"); err != nil {
				return err
			}
			// Each call is one write of the storage transaction, on a node of its own.
			for writes < nodes && werr == nil {
				werr = w.SetNodeProperty(fmt.Sprint("n", writes), "v", value("new"))
				if werr == nil {
					writes++
				}
			}
			return nil
		})
		if !errors.Is(werr, undo.ErrTxUndoLimit) || writes == 0 {
			t.Fatalf("after %d writes: %v, want some writes and then undo.ErrTxUndoLimit", writes, werr)
		}
		if cerr != nil {
			t.Fatalf("commit: %v", cerr)
		}
		// The writes before the refusal, made without the limit, give the expected state.
		want := open(0)
		want.must(want.g.AddNode("earlier"))
		for i := range writes {
			want.must(want.g.SetNodeProperty(fmt.Sprint("n", i), "v", value("new")))
		}
		if got, expected := s.state(), want.state(); got != expected {
			t.Errorf("the store has\n%s\nwant\n%s", got, expected)
		}
	})

	t.Run("stopped half-way", func(t *testing.T) {
		testfw.Begin(t)
		const rels, maxWrites = 100, 40
		s := openStore4102(t, maxTxUndo)
		for range rels {
			s.must(s.g.AddEdgeLabeledWithProperty("a", "d", 1, "T", "p", value("old")))
		}
		before := s.state()
		var werr error
		cerr := s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
			w := s.g.Writer(tx)
			if err := w.AddNode("earlier"); err != nil {
				return err
			}
			// Each call writes every one of the rels relationships.
			for k := 0; k < maxWrites && werr == nil; k++ {
				werr = w.SetEdgeProperty("a", "d", "p", value(fmt.Sprint("new", k)))
			}
			return nil
		})
		if !errors.Is(werr, undo.ErrTxUndoLimit) {
			t.Fatalf("the write gives %v, want undo.ErrTxUndoLimit", werr)
		}
		if !errors.Is(cerr, paged.ErrWriteFailed) || !errors.Is(cerr, werr) {
			t.Errorf("commit: %v, want paged.ErrWriteFailed wrapping %v", cerr, werr)
		}
		if after := s.state(); after != before {
			t.Errorf("the store has\n%s\nwant\n%s", after, before)
		}
	})
}
