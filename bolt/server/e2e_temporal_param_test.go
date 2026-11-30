package server_test

// e2e_temporal_param_test.go — rmp #2200: temporal PARAMETERS sent by a real
// neo4j-go-driver. Before the fix the server refused every one of them with
// Neo.ClientError.Statement.TypeError, because the decoder hands a temporal
// parameter over as a PackStream Struct that BindParams did not accept.

import (
	"context"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

// TestE2E_TemporalParameterRoundTrip sends each driver temporal type as a
// parameter and asserts that Cypher sees the value the engine builds itself
// (the `eq` column) and that the driver reads the same value back (`v`).
func TestE2E_TemporalParameterRoundTrip(t *testing.T) {
	ctx := context.Background()
	driver, _ := newDriverForTest(t)
	session := driver.NewSession(ctx, neo4j.SessionConfig{})
	defer func() { _ = session.Close(ctx) }() // test teardown

	lisbon, err := time.LoadLocation("Europe/Lisbon")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	for _, tc := range []struct {
		name    string
		param   any
		literal string // the same value built by Cypher
		same    func(got any) bool
	}{
		{"Date", neo4j.DateOf(time.Date(2020, 6, 15, 0, 0, 0, 0, time.UTC)), "date('2020-06-15')",
			func(got any) bool {
				d, ok := got.(neo4j.Date)
				return ok && d.Time().Format("2006-01-02") == "2020-06-15"
			}},
		{"LocalTime", neo4j.LocalTimeOf(time.Date(0, 1, 1, 12, 30, 45, 5, time.UTC)), "localtime('12:30:45.000000005')",
			func(got any) bool {
				lt, ok := got.(neo4j.LocalTime)
				return ok && lt.Time().Format("15:04:05.000000000") == "12:30:45.000000005"
			}},
		{"Time", neo4j.OffsetTimeOf(time.Date(0, 1, 1, 12, 30, 45, 0, time.FixedZone("", 2*3600))), "time('12:30:45+02:00')",
			func(got any) bool {
				tm, ok := got.(neo4j.Time)
				_, off := tm.Time().Zone()
				return ok && tm.Time().Format("15:04:05") == "12:30:45" && off == 2*3600
			}},
		{"LocalDateTime", neo4j.LocalDateTimeOf(time.Date(2024, 2, 29, 13, 45, 30, 7, time.UTC)), "localdatetime('2024-02-29T13:45:30.000000007')",
			func(got any) bool {
				ldt, ok := got.(neo4j.LocalDateTime)
				return ok && ldt.Time().Equal(time.Date(2024, 2, 29, 13, 45, 30, 7, time.UTC))
			}},
		// The driver sends an offset DateTime only for a zone NAMED "Offset" (its
		// documented convention); any other zone is sent by its IANA name.
		{"DateTime offset", time.Date(2024, 2, 29, 13, 45, 30, 0, time.FixedZone("Offset", -5*3600)), "datetime('2024-02-29T13:45:30-05:00')",
			func(got any) bool {
				dt, ok := got.(time.Time)
				_, off := dt.Zone()
				return ok && dt.Equal(time.Date(2024, 2, 29, 18, 45, 30, 0, time.UTC)) && off == -5*3600
			}},
		{"DateTime named zone", time.Date(2024, 7, 1, 9, 0, 0, 0, lisbon), "datetime('2024-07-01T09:00[Europe/Lisbon]')",
			func(got any) bool {
				dt, ok := got.(time.Time)
				return ok && dt.Equal(time.Date(2024, 7, 1, 8, 0, 0, 0, time.UTC)) && dt.Location().String() == "Europe/Lisbon"
			}},
		{"Duration", neo4j.DurationOf(14, 3, 3725, 500), "duration({months: 14, days: 3, seconds: 3725, nanoseconds: 500})",
			func(got any) bool {
				d, ok := got.(neo4j.Duration)
				return ok && d.Months == 14 && d.Days == 3 && d.Seconds == 3725 && d.Nanos == 500
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := session.Run(ctx, "RETURN $p AS v, $p = "+tc.literal+" AS eq", map[string]any{"p": tc.param})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			rec, err := res.Single(ctx)
			if err != nil {
				t.Fatalf("Single: %v", err)
			}
			if eq, _ := rec.Get("eq"); eq != true {
				t.Errorf("$p = %s is %v, want true", tc.literal, eq)
			}
			if v, _ := rec.Get("v"); !tc.same(v) {
				t.Errorf("read back %T %v", v, v)
			}
		})
	}
}
