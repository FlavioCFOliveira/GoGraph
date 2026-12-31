package lpg_test

// Regression test of rmp #4119: what the commit does after a write that
// undo.ErrTxUndoLimit or undo.ErrUndoSpace refused.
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
	const bound = 256 << 10
	for _, lc := range []struct {
		name  string
		space int64 // the bound on the live undo space; 0 keeps the default
		want  error
	}{
		{"transaction limit", 0, undo.ErrTxUndoLimit},
		{"store space", bound, undo.ErrUndoSpace},
	} {
		t.Run(lc.name, func(t *testing.T) {
			testfw.Begin(t)
			commitAfterRefusal4119(t, bound, lc.space, lc.want)
		})
	}
}

// held4119 is the number of nodes whose old values [whileHeld4119] keeps.
const held4119 = 100

// whileHeld4119 returns the error of fill, which runs while another transaction, rolled back after it, holds part
// of the undo space. One transaction alone meets its own limit before the space of the store: the first
// page of a stream that was idle is not counted until its transaction ends (store/undo, space.go).
func whileHeld4119(t *testing.T, s *store4102, value lpg.PropertyValue, fill func() error) (err error) {
	t.Helper()
	release := errors.New("release")
	herr := s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
		w := s.g.Writer(tx)
		for i := range held4119 {
			if err := w.SetNodeProperty(fmt.Sprint("h", i), "v", value); err != nil {
				return err
			}
		}
		err = fill()
		return release
	})
	if !errors.Is(herr, release) {
		t.Fatalf("the holding transaction: %v", herr)
	}
	return err
}

func commitAfterRefusal4119(t *testing.T, maxTxUndo, space int64, want error) {
	value := func(c string) lpg.PropertyValue { return lpg.StringValue(c + strings.Repeat("-", 900)) }

	t.Run("refused whole", func(t *testing.T) {
		testfw.Begin(t)
		const nodes = 600 // their old values are more than maxTxUndo
		open := func(limit, space int64) *store4102 {
			s := openStore4102Space(t, limit, space)
			for i := range nodes {
				s.must(s.g.SetNodeProperty(fmt.Sprint("n", i), "v", value("old")))
			}
			for i := range held4119 {
				s.must(s.g.SetNodeProperty(fmt.Sprint("h", i), "v", value("old")))
			}
			return s
		}
		s := open(maxTxUndo, space)
		var werr error
		writes := 0
		fill := func() error {
			return s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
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
		}
		var cerr error
		if space == 0 {
			cerr = fill()
		} else {
			cerr = whileHeld4119(t, s, value("held"), fill)
		}
		if !errors.Is(werr, want) || writes == 0 {
			t.Fatalf("after %d writes: %v, want some writes and then %v", writes, werr, want)
		}
		if cerr != nil {
			t.Fatalf("commit: %v", cerr)
		}
		// The writes before the refusal, made without the limit, give the expected state.
		full := open(0, 0)
		full.must(full.g.AddNode("earlier"))
		for i := range writes {
			full.must(full.g.SetNodeProperty(fmt.Sprint("n", i), "v", value("new")))
		}
		if got, expected := s.state(), full.state(); got != expected {
			t.Errorf("the store has\n%s\nwant\n%s", got, expected)
		}
	})

	t.Run("stopped half-way", func(t *testing.T) {
		testfw.Begin(t)
		const rels, maxWrites = 100, 40
		s := openStore4102Space(t, maxTxUndo, space)
		for range rels {
			s.must(s.g.AddEdgeLabeledWithProperty("a", "d", 1, "T", "p", value("old")))
		}
		for i := range held4119 {
			s.must(s.g.SetNodeProperty(fmt.Sprint("h", i), "v", value("old")))
		}
		before := s.state()
		var werr error
		fill := func() error {
			return s.g.ApplyVersioned(func(tx lpg.WriteTx) error {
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
		}
		var cerr error
		if space == 0 {
			cerr = fill()
		} else {
			cerr = whileHeld4119(t, s, value("held"), fill)
		}
		if !errors.Is(werr, want) {
			t.Fatalf("the write gives %v, want %v", werr, want)
		}
		if !errors.Is(cerr, paged.ErrWriteFailed) || !errors.Is(cerr, werr) {
			t.Errorf("commit: %v, want paged.ErrWriteFailed wrapping %v", cerr, werr)
		}
		if after := s.state(); after != before {
			t.Errorf("the store has\n%s\nwant\n%s", after, before)
		}
	})
}
