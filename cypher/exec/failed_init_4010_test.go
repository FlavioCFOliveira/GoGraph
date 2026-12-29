package exec

import (
	"context"
	"errors"
	"testing"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

var errRead4010 = errors.New("read failed")

// failingRange4010 is an index whose read fails.
type failingRange4010 struct{}

func (failingRange4010) RangeBitmap(_, _ expr.Value) *roaring64.Bitmap { return roaring64.New() }

func (failingRange4010) RangeBitmapContext(context.Context, expr.Value, expr.Value) (*roaring64.Bitmap, error) {
	return nil, errRead4010
}

// TestFailedInitHasNoColumnarProducer_4010: a plan whose Init failed offers no columnar drain
// and reports the failure. The drain pulled rows from a scan that never began and panicked.
func TestFailedInitHasNoColumnarProducer_4010(t *testing.T) {
	testfw.Begin(t)
	op, err := NewColumnarProject(NewNodeByIndexRangeScan(failingRange4010{}, RangeBound{}, RangeBound{}), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rs := Run(t.Context(), op, nil)
	if _, ok := rs.ColumnarProducer(); ok {
		t.Error("the failed plan offers a columnar drain")
	}
	if rs.Next() || !errors.Is(rs.Err(), errRead4010) {
		t.Errorf("error %v, want that of the read", rs.Err())
	}
	_ = rs.Close() // the read error is what the test is about
}
