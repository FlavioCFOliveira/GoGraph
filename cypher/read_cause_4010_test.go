package cypher

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReadFailureIsTheCause_4010: a writing statement whose pipeline failed on what a failed
// read left behind reports the read, and keeps its own error when it already is that read's.
func TestReadFailureIsTheCause_4010(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	pg := pagedGraphOf(e.g)
	read, typeErr := errors.New("read failed"), errors.New("got Integer")
	ctx := context.Background()
	err := pg.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		a := newPagedMutator(ctx, e, pg, tx, nil)
		if got := a.statementErr(NewErrResult(typeErr)); got != typeErr { //nolint:errorlint // the same value is meant
			t.Errorf("without a failed read: %v", got)
		}
		a.src.PagedReadFailed(read)
		if got := a.statementErr(NewErrResult(typeErr)); !errors.Is(got, read) || errors.Is(got, typeErr) {
			t.Errorf("after a failed read: %v", got)
		}
		wrapped := errors.Join(typeErr, read)
		if got := a.statementErr(NewErrResult(wrapped)); got != wrapped { //nolint:errorlint // the same value is meant
			t.Errorf("an error that names the read: %v", got)
		}
		return read
	})
	if !errors.Is(err, read) {
		t.Fatal(err)
	}
}
