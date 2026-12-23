package exec

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/sortseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// errSortKey is the error of the keys below.
var errSortKey = errors.New("sort key")

// keyErrorRows emits n rows of one integer, i at row i.
type keyErrorRows struct {
	n, i int
	row  [1]expr.Value
}

func (k *keyErrorRows) Init(context.Context) error { k.i = 0; return nil }
func (k *keyErrorRows) Close() error               { return nil }
func (k *keyErrorRows) Next(out *Row) (bool, error) {
	if k.i >= k.n {
		return false, nil
	}
	k.row[0] = expr.IntegerValue(int64(k.i))
	k.i++
	*out = k.row[:]
	return true, nil
}

// TestSortKeyErrorEndsTheSort runs Sort and Top, in both arms of the key decoration, with
// a key that fails at one row, and with one that finds the context cancelled there. The
// operator returns the error and no row, and works again after a new Init.
func TestSortKeyErrorEndsTheSort(t *testing.T) {
	testfw.Begin(t)
	for _, legacy := range []bool{false, true} {
		restore := sortseam.SetKeyDecorationDisabled(legacy)
		for _, n := range []int{1, 2, 40, 5000} {
			for _, bound := range []int{-1, 0, 1, 3, n, 2 * n} { // -1 is a Sort
				for _, at := range []int{0, n / 2, n - 1} {
					for _, want := range []error{errSortKey, context.Canceled} {
						name := fmt.Sprintf("legacy=%t/n=%d/bound=%d/at=%d/%v", legacy, n, bound, at, want)
						checkKeyError(t, name, n, bound, at, want)
					}
				}
			}
		}
		restore()
	}
}

func checkKeyError(t *testing.T, name string, n, bound, at int, want error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failing := true
	keys := []SortKey{{Ascending: true}, {Eval: func(row Row) (expr.Value, error) {
		if v, ok := row[0].(expr.IntegerValue); failing && ok && int(v) == at {
			if errors.Is(want, context.Canceled) {
				cancel()
				return nil, ctx.Err()
			}
			return nil, want
		}
		return row[0], nil
	}}}
	var op Operator
	var err error
	if bound < 0 {
		op, err = NewSort(&keyErrorRows{n: n}, keys, 0)
	} else {
		op, err = NewTop(&keyErrorRows{n: n}, keys, bound, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	drain := func(ctx context.Context) (rows int, err error) {
		if err := op.Init(ctx); err != nil {
			return 0, err
		}
		var row Row
		for {
			ok, err := op.Next(&row)
			if err != nil || !ok {
				return rows, err
			}
			rows++
		}
	}
	if rows, err := drain(ctx); rows != 0 || !errors.Is(err, want) {
		t.Errorf("%s: %d rows, error %v, want none and %v", name, rows, err, want)
	}
	failing = false
	all := n
	if bound >= 0 {
		all = min(n, bound)
	}
	if rows, err := drain(context.Background()); rows != all || err != nil {
		t.Errorf("%s: %d rows, error %v after a new Init, want %d", name, rows, err, all)
	}
	if err := op.Close(); err != nil {
		t.Error(err)
	}
}
