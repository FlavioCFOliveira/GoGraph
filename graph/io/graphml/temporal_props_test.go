package graphml

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestTemporalPropertyCodec_3186 pins the GraphML form of a PropTemporal:
// attr.type "temporal", value "<kind>:<canonical text>", parsed back identical;
// a malformed value is an error, never a silent string.
func TestTemporalPropertyCodec_3186(t *testing.T) {
	t.Parallel()
	for _, want := range []lpg.Temporal{
		{Kind: lpg.TemporalDate, Days: 18263},
		{Kind: lpg.TemporalTime, Nanos: 1, Offset: -3600},
		{Kind: lpg.TemporalDateTime, Seconds: 1_719_820_800, Offset: 3600, Zone: "Europe/Lisbon"},
		{Kind: lpg.TemporalDuration, Months: 1, Seconds: -1, Nanos: 999_999_999},
	} {
		v := lpg.TemporalValue(want)
		if typ := graphMLAttrType(v.Kind()); typ != "temporal" {
			t.Fatalf("attr.type = %q, want temporal", typ)
		}
		s, err := serialisePropertyValue(v)
		if err != nil {
			t.Fatalf("serialise %+v: %v", want, err)
		}
		back, err := deserialisePropertyValue("temporal", s)
		if err != nil {
			t.Fatalf("deserialise %q: %v", s, err)
		}
		if got, ok := back.Temporal(); !ok || got != want {
			t.Fatalf("round trip %q -> %+v, want %+v", s, got, want)
		}
	}
	if _, err := deserialisePropertyValue("temporal", "date:not-a-date"); err == nil {
		t.Fatal("a malformed temporal was accepted")
	}
}
