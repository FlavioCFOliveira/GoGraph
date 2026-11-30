package exec

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestDecodeTemporalBinding_ExpandedAndLegacyYears guards rmp #3185 in the
// binding decoder that mirrors cypher's decodeTemporalString: a date-time with a
// year above 9999 decodes both in the signed rendering written since the fix and
// in the unsigned one written before it.
func TestDecodeTemporalBinding_ExpandedAndLegacyYears(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		kind expr.Kind
	}{
		{"\x02+12336-01-21T00:48", expr.KindLocalDateTime},
		{"\x0212336-01-21T00:48", expr.KindLocalDateTime},
		{"\x03+12336-01-21T00:00Z", expr.KindDateTime},
		{"\x0312336-01-21T00:00+02:00", expr.KindDateTime},
	} {
		v, ok := decodeTemporalBinding(tc.raw)
		if !ok || v.Kind() != tc.kind || v.String()[0:6] != "+12336" {
			t.Errorf("decodeTemporalBinding(%q) = %v, %v; want a %v in year 12336", tc.raw, v, ok, tc.kind)
		}
	}
	for _, raw := range []string{"\x021234-01-21T00:48x", "\x0212336", "\x02123456"} {
		if v, ok := decodeTemporalBinding(raw); ok {
			t.Errorf("decodeTemporalBinding(%q) = %v; want it left undecoded", raw, v)
		}
	}
}
