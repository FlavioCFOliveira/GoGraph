package record

import (
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCheckValueAgreesWithAppendValue_4102: CheckValue refuses a value exactly when
// AppendValue does, with the same error, and allocates nothing for one it accepts.
func TestCheckValueAgreesWithAppendValue_4102(t *testing.T) {
	testfw.Begin(t)
	scalars := []value.PropertyValue{
		{},
		value.StringValue(""), value.StringValue("x"), value.BytesValue([]byte{1}), value.BytesValue(nil),
		value.Int64Value(-1), value.Float64Value(1.5), value.BoolValue(true),
		value.TimeValue(time.Unix(0, 0)), value.TimeValue(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)),
		value.TimeValue(time.Date(1000, 1, 1, 0, 0, 0, 0, time.UTC)),
		value.TemporalValue(value.Temporal{Kind: value.TemporalDate, Days: 1}),
		value.TemporalValue(value.Temporal{Kind: value.TemporalDate, Days: 1, Nanos: 1}),
		value.TemporalValue(value.Temporal{}),
		value.PointValue(value.Point{SRID: 7203, X: 1, Y: 2}), value.PointValue(value.Point{SRID: 9157, X: 1, Y: 2, Z: 3}),
		value.PointValue(value.Point{SRID: 1}),
	}
	all := append([]value.PropertyValue{value.ListValue(nil)}, scalars...)
	for _, v := range scalars {
		all = append(all, value.ListValue([]value.PropertyValue{value.Int64Value(1), v}),
			value.ListValue([]value.PropertyValue{value.ListValue([]value.PropertyValue{v})}))
	}
	refused := 0
	for _, v := range all {
		_, want := AppendValue(nil, v)
		got := CheckValue(v)
		if (got == nil) != (want == nil) || got != nil && (got.Error() != want.Error() || !errors.Is(got, ErrInvalidValue)) {
			t.Errorf("%v: CheckValue gives %v, AppendValue %v", v, got, want)
		}
		if got != nil {
			refused++
		} else if n := testing.AllocsPerRun(10, func() { _ = CheckValue(v) }); n != 0 { // nil, as before
			t.Errorf("CheckValue(%v) allocates %v times", v, n)
		}
	}
	if refused == 0 || refused == len(all) {
		t.Errorf("%d of %d values refused", refused, len(all))
	}
}
