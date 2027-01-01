package graphml

// temporal_range.go — the year range of an exported temporal (rmp #3762).
//
// lpg.Temporal accepts any int64 day or second count, but the openCypher
// temporal types span the years -999,999,999 to +999,999,999 (java.time
// Year.MIN_VALUE and Year.MAX_VALUE; the TCK's Temporal10.feature uses both
// ends). The property-write boundary refuses a value outside the range since
// rmp #3767, but a store written before it may still hold one. The writer
// refuses, and the reader refuses, a Date, LocalDateTime or DateTime whose
// rendered year lies outside the range, so every exported temporal is one a
// store accepts and every imported one could have been exported.
// graph/io/jsonl holds the same check.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// checkTemporalRange returns an error wrapping [lpg.ErrInvalidTemporal] when t
// is a Date, LocalDateTime or DateTime whose year lies outside
// -999999999..+999999999 ([lpg.Temporal.YearInRange]: the check is on the
// numeric fields, never on the rendered text). Time, LocalTime and Duration
// carry no year and always pass.
func checkTemporalRange(t lpg.Temporal) error {
	if !t.YearInRange() {
		return fmt.Errorf("%w: %+v: year outside -999999999..+999999999", lpg.ErrInvalidTemporal, t)
	}
	return nil
}
