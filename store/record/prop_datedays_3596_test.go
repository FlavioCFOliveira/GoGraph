package record

import (
	"encoding/binary"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// TestPropEntry_DateDays pins PropEntry.DateDays (rmp #3596) to DecodeValue:
// it returns a Date's day count exactly when DecodeValue decodes the entry as
// a Date, and false for every other entry, malformed ones included.
func TestPropEntry_DateDays(t *testing.T) {
	enc := func(tv value.Temporal) []byte {
		body, err := tv.AppendBinary(nil)
		if err != nil {
			t.Fatalf("AppendBinary %+v: %v", tv, err)
		}
		return body
	}
	prefixed := func(body []byte) []byte {
		return append(binary.AppendUvarint(nil, uint64(len(body))), body...)
	}
	date := enc(value.Temporal{Kind: value.TemporalDate, Days: 15842})
	preEpoch := enc(value.Temporal{Kind: value.TemporalDate, Days: -25567})
	cases := []struct {
		name string
		e    PropEntry
	}{
		{"date", PropEntry{Kind: KindTemporal, Data: prefixed(date)}},
		{"date before the epoch", PropEntry{Kind: KindTemporal, Data: prefixed(preEpoch)}},
		{"local time", PropEntry{Kind: KindTemporal, Data: prefixed(enc(value.Temporal{Kind: value.TemporalLocalTime, Nanos: 5}))}},
		{"duration", PropEntry{Kind: KindTemporal, Data: prefixed(enc(value.Temporal{Kind: value.TemporalDuration, Days: 3}))}},
		{"date body truncated", PropEntry{Kind: KindTemporal, Data: prefixed(date[:len(date)-1])}},
		{"date body with a trailing byte", PropEntry{Kind: KindTemporal, Data: prefixed(append(append([]byte(nil), date...), 0))}},
		{"empty body", PropEntry{Kind: KindTemporal, Data: prefixed(nil)}},
		{"length overruns", PropEntry{Kind: KindTemporal, Data: append([]byte{byte(len(date) + 4)}, date...)}},
		{"no length", PropEntry{Kind: KindTemporal}},
		{"out of line", PropEntry{Kind: KindTemporal, OutOfLine: true}},
		{"integer", PropEntry{Kind: KindInt64, Data: binary.AppendVarint(nil, 15842)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			days, ok := tc.e.DateDays()
			var wantDays int64
			wantOK := false
			if !tc.e.OutOfLine {
				if v, err := DecodeValue(tc.e.Kind, tc.e.Data); err == nil {
					if tv, isT := v.Temporal(); isT && tv.Kind == value.TemporalDate {
						wantDays, wantOK = tv.Days, true
					}
				}
			}
			if ok != wantOK || days != wantDays {
				t.Fatalf("DateDays = (%d, %v), DecodeValue gives (%d, %v)", days, ok, wantDays, wantOK)
			}
		})
	}
	if testing.AllocsPerRun(10, func() { _, _ = cases[0].e.DateDays() }) != 0 {
		t.Fatal("DateDays allocates")
	}
}
