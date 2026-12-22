package jsonl

// temporal_range.go — the year range of an exported temporal (rmp #3762).
//
// lpg.Temporal accepts any int64 day or second count, but the openCypher
// temporal types span the years -999,999,999 to +999,999,999 (java.time
// Year.MIN_VALUE and Year.MAX_VALUE; the TCK's Temporal10.feature uses both
// ends), and lpg.ParseTemporal reads back no year much beyond that. The writer
// refuses, and the reader refuses, a Date, LocalDateTime or DateTime whose
// rendered year lies outside the range, so every exported temporal reads back
// and every imported one could have been exported. graph/io/graphml holds the
// same check.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// The openCypher temporal range as epoch fields: days since 1970-01-01 of
// -999999999-01-01 and +999999999-12-31, and the seconds of the first and
// last instant of those days.
const (
	minTemporalDay = -365243219162
	maxTemporalDay = 365241780471
	minTemporalSec = minTemporalDay * 86400
	maxTemporalSec = maxTemporalDay*86400 + 86399
)

// checkTemporalRange returns an error wrapping [lpg.ErrInvalidTemporal] when t
// is a Date, LocalDateTime or DateTime whose year lies outside
// -999999999..+999999999. The check is on the numeric fields, never on the
// rendered text, which wraps for extreme seconds. Time, LocalTime and Duration
// carry no year and always pass.
func checkTemporalRange(t lpg.Temporal) error {
	ok := true
	switch t.Kind {
	case lpg.TemporalDate:
		ok = t.Days >= minTemporalDay && t.Days <= maxTemporalDay
	case lpg.TemporalLocalDateTime:
		ok = t.Seconds >= minTemporalSec && t.Seconds <= maxTemporalSec
	case lpg.TemporalDateTime:
		// The rendered year is the wall clock's, Seconds+Offset; compare
		// without forming that sum, which overflows near the int64 ends.
		off := int64(t.Offset)
		ok = t.Seconds >= minTemporalSec-off && t.Seconds <= maxTemporalSec-off
	}
	if !ok {
		return fmt.Errorf("%w: %+v: year outside -999999999..+999999999", lpg.ErrInvalidTemporal, t)
	}
	return nil
}
