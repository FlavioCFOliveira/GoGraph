package server

import (
	"math"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestZoneWithoutSlash_4000: a DateTime in a zone whose name has no slash keeps the
// zone on the wire, in both conventions.
func TestZoneWithoutSlash_4000(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for _, name := range []string{"CET", "Japan", "EST5EDT", "Europe/Lisbon"} {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		for range 20 {
			// Noon: no zone repeats or skips it, which v4.4 could not express.
			v := expr.NewDateTime(1990+r.IntN(40), 1+r.IntN(12), 1+r.IntN(28), 12, 0, 0, r.IntN(1e9), loc)
			for major, tag := range map[uint8]byte{4: tagDateTimeZoneIDLeg, 5: tagDateTimeZoneIDUTC} {
				s, ok := exprValueToPackstream(v, major).(packstream.Struct)
				if !ok || s.Tag != tag || s.Fields[2] != name {
					t.Fatalf("v%d %v: encoded as %c %v", major, v, s.Tag, s.Fields)
				}
				if got, ok := temporalFromStruct(s); !ok || !sameTemporal(v, got) {
					t.Fatalf("v%d %v: decoded as %v", major, v, got)
				}
			}
		}
	}
}

// TestTemporalBeyondItsRange_4000: a temporal that this module cannot hold is left as
// a Struct, which BindParams refuses. The Duration came back 2^64 seconds later, the
// others with a wrong year.
func TestTemporalBeyondItsRange_4000(t *testing.T) {
	testfw.Begin(t)
	const beyond = int64(1_000_000_000) * 366 * 86400
	for _, s := range []packstream.Struct{
		{Tag: tagDuration, Fields: []packstream.Value{int64(0), int64(0), int64(math.MinInt64), int64(-1)}},
		{Tag: tagDate, Fields: []packstream.Value{beyond / 86400}},
		{Tag: tagLocalDateTime, Fields: []packstream.Value{int64(math.MaxInt64), int64(0)}},
		{Tag: tagDateTimeUTC, Fields: []packstream.Value{int64(math.MaxInt64), int64(0), int64(0)}},
		{Tag: tagDateTimeLegacy, Fields: []packstream.Value{int64(math.MinInt64), int64(0), int64(3600)}},
		{Tag: tagDateTimeZoneIDUTC, Fields: []packstream.Value{-beyond, int64(0), "Europe/Lisbon"}},
	} {
		if v, ok := temporalFromStruct(s); ok {
			t.Errorf("%c %v decoded as %v", s.Tag, s.Fields, v)
		}
	}
	// The limits themselves stay.
	for _, day := range []int64{-365243219162, 365241780471} {
		v, ok := temporalFromStruct(packstream.Struct{Tag: tagDate, Fields: []packstream.Value{day}})
		if s, _ := exprValueToPackstream(v, 5).(packstream.Struct); !ok || s.Fields[0] != day {
			t.Errorf("day %d decoded as %v", day, v)
		}
	}
}
