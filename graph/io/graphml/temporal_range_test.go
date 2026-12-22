package graphml

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The openCypher year range as epoch fields: the days since 1970-01-01 of
// -999999999-01-01 and +999999999-12-31, and the seconds of the first and
// last instant of those days.
const (
	minTemporalDay = -365243219162
	maxTemporalDay = 365241780471
	minTemporalSec = minTemporalDay * 86400
	maxTemporalSec = maxTemporalDay*86400 + 86399
)

// TestTemporalYearRange_3762: a Date, LocalDateTime or DateTime at either end
// of the openCypher year range -999999999..+999999999 round-trips; one step
// beyond is refused by the writer, inside a list too, with an error wrapping
// lpg.ErrInvalidTemporal, and a text beyond the range is refused by the reader
// the same way. Before rmp #3762 the writer wrote such values and the reader
// refused its own output. The values are built directly and serialised
// without a store: since rmp #3767 the store refuses them, and only a store
// written before then can hand one to the writer.
func TestTemporalYearRange_3762(t *testing.T) {
	testfw.Begin(t)
	const off = 18 * 3600
	in := []lpg.Temporal{
		{Kind: lpg.TemporalDate, Days: minTemporalDay},
		{Kind: lpg.TemporalDate, Days: maxTemporalDay},
		{Kind: lpg.TemporalLocalDateTime, Seconds: minTemporalSec},
		{Kind: lpg.TemporalLocalDateTime, Seconds: maxTemporalSec, Nanos: 999_999_999},
		{Kind: lpg.TemporalDateTime, Seconds: minTemporalSec - off, Offset: off},
		{Kind: lpg.TemporalDateTime, Seconds: maxTemporalSec + off, Nanos: 999_999_999, Offset: -off},
	}
	for _, want := range in {
		v := lpg.TemporalValue(want)
		s, err := serialisePropertyValue(v)
		if err != nil {
			t.Fatalf("write %+v: %v", want, err)
		}
		back, err := deserialisePropertyValue("temporal", s)
		if err != nil {
			t.Fatalf("read %q: %v", s, err)
		}
		if got, ok := back.Temporal(); !ok || got != want {
			t.Fatalf("round trip %q -> %+v, want %+v", s, got, want)
		}
	}
	out := []lpg.Temporal{
		{Kind: lpg.TemporalDate, Days: minTemporalDay - 1},
		{Kind: lpg.TemporalDate, Days: maxTemporalDay + 1},
		{Kind: lpg.TemporalDate, Days: -1 << 63},
		{Kind: lpg.TemporalLocalDateTime, Seconds: minTemporalSec - 1},
		{Kind: lpg.TemporalLocalDateTime, Seconds: maxTemporalSec + 1},
		{Kind: lpg.TemporalDateTime, Seconds: minTemporalSec - off - 1, Offset: off},
		{Kind: lpg.TemporalDateTime, Seconds: maxTemporalSec + off + 1, Offset: -off},
		{Kind: lpg.TemporalDateTime, Seconds: 1<<63 - 1, Offset: off},
	}
	for _, bad := range out {
		for _, v := range []lpg.PropertyValue{lpg.TemporalValue(bad), lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1), lpg.TemporalValue(bad)})} {
			if _, err := serialisePropertyValue(v); !errors.Is(err, lpg.ErrInvalidTemporal) {
				t.Errorf("write %+v (kind %v): error %v, want one wrapping lpg.ErrInvalidTemporal", bad, v.Kind(), err)
			}
		}
	}
	for _, text := range []string{"date:+1000000000-01-01", "date:-1000000000-12-31", "localdatetime:+1000000000-01-01T00:00", "datetime:-1000000000-12-31T23:59Z"} {
		if _, err := deserialisePropertyValue("temporal", text); !errors.Is(err, lpg.ErrInvalidTemporal) {
			t.Errorf("read %q: error %v, want one wrapping lpg.ErrInvalidTemporal", text, err)
		}
	}
}
