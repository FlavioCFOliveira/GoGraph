package temporalbound

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMain runs the package's tests under the test framework.
func TestMain(m *testing.M) { testfw.Main(m) }

// TestCheckAndKeeping: Check refuses an out-of-range temporal at any list
// depth with value.ErrInvalidTemporal and passes an in-range one and other
// kinds; Keeping is true only under KeepStored.
func TestCheckAndKeeping(t *testing.T) {
	testfw.Begin(t)
	const maxDay = 365241780471
	bad := value.TemporalValue(value.Temporal{Kind: value.TemporalDate, Days: maxDay + 1})
	good := value.TemporalValue(value.Temporal{Kind: value.TemporalDate, Days: maxDay})
	nested := value.ListValue([]value.PropertyValue{value.ListValue([]value.PropertyValue{value.Int64Value(1), bad})})
	for _, v := range []value.PropertyValue{bad, nested} {
		if err := Check("k", v); !errors.Is(err, value.ErrInvalidTemporal) {
			t.Errorf("Check(%v) = %v; want value.ErrInvalidTemporal", v, err)
		}
	}
	for _, v := range []value.PropertyValue{good, value.ListValue([]value.PropertyValue{good}), value.StringValue("x"), value.Int64Value(7)} {
		if err := Check("k", v); err != nil {
			t.Errorf("Check(%v) = %v; want nil", v, err)
		}
	}
	if Keeping(context.Background()) || !Keeping(KeepStored(context.Background())) {
		t.Fatal("Keeping does not follow KeepStored")
	}
	if a := testing.AllocsPerRun(100, func() { _ = Check("k", good) }); a != 0 {
		t.Fatalf("Check of an in-range temporal allocates %v times", a)
	}
}
