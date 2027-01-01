package cypher

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestNamesPoll_4131: the names of a long list are resolved for each row, and the resolution looks
// at the context on its way through them.
func TestNamesPoll_4131(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	names := make([]string, 3*namesPerCheck)
	labels := "CREATE (a"
	for i := range names {
		names[i] = "L" + strconv.Itoa(i)
		labels += ":" + names[i]
	}
	runWrite(t, e, labels+")") // a label that does not exist ends the list
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	ps := pagedOf(e.g.ReadAt(snap))
	for _, n := range []int{10, len(names)} {
		ctx, cancel := context.WithCancel(t.Context())
		for _, ended := range []bool{false, true} {
			if ended {
				cancel()
			}
			toks, _, errLabels := pagedLabelTokens(ctx, ps, names[:n], nil)
			_, _, errTypes := pagedHopTypes(ctx, ps, &ast.RelationshipPattern{Types: names[:n]}, nil)
			if !ended && len(toks) != n {
				t.Errorf("%d of %d labels known", len(toks), n)
			}
			want := ended && n > namesPerCheck
			if errors.Is(errLabels, context.Canceled) != want || errors.Is(errTypes, context.Canceled) != want {
				t.Errorf("%d names, context ended %v: errors %v and %v", n, ended, errLabels, errTypes)
			}
		}
		cancel()
	}
}
