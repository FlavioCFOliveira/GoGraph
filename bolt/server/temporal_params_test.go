package server

// temporal_params_test.go — rmp #2200: inbound temporal parameters.
//
// decodeTemporalParams is the inverse of exprValueToPackstream for the six
// temporal kinds. These tests pin the inverse property for both DateTime
// conventions, the refusal of malformed and non-temporal Structs, the nested
// rewrite, and the end-to-end RUN path.

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// temporalSamples covers every temporal kind, a fixed and a named zone, years
// outside four digits, and a non-zero nanosecond field.
func temporalSamples(t *testing.T) []expr.Value {
	t.Helper()
	lisbon, err := time.LoadLocation("Europe/Lisbon")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	return []expr.Value{
		expr.NewDate(2020, 6, 15),
		expr.NewDate(-44, 3, 15),
		expr.NewDate(12336, 1, 21),
		expr.NewLocalTime(23, 59, 59, 999_999_999),
		expr.NewTime(12, 30, 45, 1, 2*3600),
		expr.NewTime(0, 0, 0, 0, -18*3600),
		expr.NewLocalDateTime(2024, 2, 29, 13, 45, 30, 123_456_789),
		expr.NewLocalDateTime(12336, 1, 21, 0, 48, 48, 808_464_432),
		expr.NewDateTime(2024, 2, 29, 13, 45, 30, 5, time.UTC),
		expr.NewDateTime(2024, 2, 29, 13, 45, 30, 5, time.FixedZone("", -5*3600-30*60)),
		expr.NewDateTime(2024, 7, 1, 9, 0, 0, 0, lisbon),
		expr.NewDuration(14, -3, 3725, 500),
		expr.NewDuration(0, 0, -1, 999_999_999),
	}
}

// sameTemporal reports whether got is the temporal want: same kind, same value
// as the engine compares it, and the same rendering (which also covers the zone).
func sameTemporal(want, got expr.Value) bool {
	if want.Kind() != got.Kind() {
		return false
	}
	eq, _ := want.Equal(got).(expr.BoolValue)
	return bool(eq) && want.String() == got.String()
}

// TestTemporalFromStruct_InvertsTheEncoder pins decode(encode(v)) == v for every
// temporal kind, under both the Bolt v5 (UTC) and the v4.4 (legacy) DateTime
// conventions.
func TestTemporalFromStruct_InvertsTheEncoder(t *testing.T) {
	t.Parallel()
	for _, major := range []uint8{4, 5} {
		for _, v := range temporalSamples(t) {
			s, ok := exprValueToPackstream(v, major).(packstream.Struct)
			if !ok {
				t.Fatalf("v%d %v: encoder produced %T, want a Struct", major, v, exprValueToPackstream(v, major))
			}
			got, ok := temporalFromStruct(s)
			if !ok {
				t.Fatalf("v%d %v: Struct %c %v was not decoded", major, v, s.Tag, s.Fields)
			}
			if !sameTemporal(v, got) {
				t.Errorf("v%d: decode(encode(%v)) = %v (%T)", major, v, got, got)
			}
		}
	}
}

// TestTemporalFromStruct_RefusesMalformed pins that a Struct which is not a
// well-formed temporal is left for BindParams to refuse.
func TestTemporalFromStruct_RefusesMalformed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		s    packstream.Struct
	}{
		{"point 2D: 3D SRID", packstream.Struct{Tag: tagPoint2D, Fields: []packstream.Value{int64(9157), 1.0, 2.0}}},
		{"point 3D: 2D SRID", packstream.Struct{Tag: tagPoint3D, Fields: []packstream.Value{int64(4326), 1.0, 2.0, 3.0}}},
		{"point: unknown SRID", packstream.Struct{Tag: tagPoint2D, Fields: []packstream.Value{int64(1234), 1.0, 2.0}}},
		{"point: integer coordinate", packstream.Struct{Tag: tagPoint2D, Fields: []packstream.Value{int64(7203), int64(1), 2.0}}},
		{"point: float SRID", packstream.Struct{Tag: tagPoint2D, Fields: []packstream.Value{7203.0, 1.0, 2.0}}},
		{"point 3D: three fields", packstream.Struct{Tag: tagPoint3D, Fields: []packstream.Value{int64(9157), 1.0, 2.0}}},
		{"unknown tag", packstream.Struct{Tag: 0x01, Fields: []packstream.Value{int64(1)}}},
		{"date: no field", packstream.Struct{Tag: tagDate}},
		{"date: string field", packstream.Struct{Tag: tagDate, Fields: []packstream.Value{"1"}}},
		{"date: epoch day overflows seconds", packstream.Struct{Tag: tagDate, Fields: []packstream.Value{int64(1) << 62}}},
		{"local time: negative", packstream.Struct{Tag: tagLocalTime, Fields: []packstream.Value{int64(-1)}}},
		{"local time: a full day", packstream.Struct{Tag: tagLocalTime, Fields: []packstream.Value{nanosPerDay}}},
		{"time: offset beyond 18h", packstream.Struct{Tag: tagTime, Fields: []packstream.Value{int64(0), int64(18*3600 + 1)}}},
		{"local date-time: nano out of range", packstream.Struct{Tag: tagLocalDateTime, Fields: []packstream.Value{int64(0), int64(1_000_000_000)}}},
		{"date-time: two fields", packstream.Struct{Tag: tagDateTimeUTC, Fields: []packstream.Value{int64(0), int64(0)}}},
		{"date-time: unknown zone", packstream.Struct{Tag: tagDateTimeZoneIDUTC, Fields: []packstream.Value{int64(0), int64(0), "Nowhere/Atlantis"}}},
		{"date-time: EST, no name of Neo4j", packstream.Struct{Tag: tagDateTimeZoneIDUTC, Fields: []packstream.Value{int64(0), int64(0), "EST"}}},
		{"date-time: the zone of the host", packstream.Struct{Tag: tagDateTimeZoneIDLeg, Fields: []packstream.Value{int64(0), int64(0), "Local"}}},
		{"date-time: zone not a string", packstream.Struct{Tag: tagDateTimeZoneIDLeg, Fields: []packstream.Value{int64(0), int64(0), int64(1)}}},
		{"duration: nanos out of range", packstream.Struct{Tag: tagDuration, Fields: []packstream.Value{int64(0), int64(0), int64(0), int64(1_000_000_000)}}},
	} {
		if got, ok := temporalFromStruct(tc.s); ok {
			t.Errorf("%s: decoded to %v, want it left undecoded", tc.name, got)
		}
	}
}

// TestTemporalFromStruct_ClockChange decodes a legacy wall clock that the zone skips or
// repeats: it moves past the gap, and takes the first offset (rmp #3921).
func TestTemporalFromStruct_ClockChange(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct{ wall, want string }{
		{"2020-03-08T02:30:00", "2020-03-08T03:30-04:00[America/New_York]"},
		{"2020-11-01T01:30:00", "2020-11-01T01:30-04:00[America/New_York]"},
	} {
		w, err := time.Parse("2006-01-02T15:04:05", tc.wall)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := temporalFromStruct(packstream.Struct{Tag: tagDateTimeZoneIDLeg, Fields: []packstream.Value{w.Unix(), int64(0), "America/New_York"}})
		if !ok || got.String() != tc.want {
			t.Errorf("%s: decoded to %v, %v, want %s", tc.wall, got, ok, tc.want)
		}
	}
}

// TestDecodeTemporalParams_Nested pins the in-place rewrite at every depth, that
// a Point Struct becomes an expr.PointValue (rmp #2048), and that a Struct of an
// unknown tag is left untouched.
func TestDecodeTemporalParams_Nested(t *testing.T) {
	t.Parallel()
	date := packstream.Struct{Tag: tagDate, Fields: []packstream.Value{int64(18428)}} // 2020-06-15
	point := packstream.Struct{Tag: 0x58, Fields: []packstream.Value{int64(7203), 1.0, 2.0}}
	other := packstream.Struct{Tag: 0x01, Fields: []packstream.Value{int64(1)}}
	params := map[string]packstream.Value{
		"top":   date,
		"list":  []packstream.Value{int64(1), date},
		"map":   map[string]packstream.Value{"d": date, "l": []packstream.Value{date}},
		"point": point,
		"other": other,
	}
	decodeTemporalParams(params)
	want := expr.NewDate(2020, 6, 15)
	got := []packstream.Value{
		params["top"],
		params["list"].([]packstream.Value)[1],
		params["map"].(map[string]packstream.Value)["d"],
		params["map"].(map[string]packstream.Value)["l"].([]packstream.Value)[0],
	}
	for i, g := range got {
		if g != want {
			t.Errorf("position %d: %v (%T), want %v", i, g, g, want)
		}
	}
	if params["point"] != (expr.PointValue{SRID: 7203, X: 1, Y: 2}) {
		t.Errorf("point Struct decoded to %v (%T), want point({srid:7203, x:1.0, y:2.0})", params["point"], params["point"])
	}
	if !reflect.DeepEqual(params["other"], other) {
		t.Errorf("a Struct of an unknown tag was changed to %v", params["other"])
	}
}

// TestHandleRun_TemporalParameterRoundTrip drives RUN + PULL: each temporal sent
// as its Struct reads back as the same Struct, and compares equal in Cypher to
// the value the engine builds itself. Before rmp #2200 every case was a
// Neo.ClientError.Statement.TypeError.
func TestHandleRun_TemporalParameterRoundTrip(t *testing.T) {
	t.Parallel()
	for _, v := range temporalSamples(t) {
		sess := newReadySession(t)
		sess.setBoltVersion(proto.Version{Major: 5, Minor: 4})
		sent := exprValueToPackstream(v, 5)
		msgs, err := sess.HandleMessage(context.Background(), &proto.Run{
			Query:      "RETURN $p AS p",
			Parameters: map[string]packstream.Value{"p": sent},
			Extra:      map[string]packstream.Value{},
		})
		if err != nil {
			t.Fatalf("RUN %v: %v", v, err)
		}
		if f, isFailure := msgs[0].(*proto.Failure); isFailure {
			t.Fatalf("RUN with temporal %v: FAILURE %s: %s", v, f.Code, f.Message)
		}
		msgs, err = sess.HandleMessage(context.Background(), &proto.Pull{N: -1, QID: -1})
		if err != nil || len(msgs) != 2 {
			t.Fatalf("PULL %v: %v, %d messages %v", v, err, len(msgs), msgs)
		}
		rec, ok := msgs[0].(*proto.Record)
		if !ok || len(rec.Data) != 1 {
			t.Fatalf("PULL %v: first message %#v, want one RECORD with one field", v, msgs[0])
		}
		if !reflect.DeepEqual(rec.Data[0], sent) {
			t.Errorf("sent %v, read back %v", sent, rec.Data[0])
		}
	}
}

// TestHandleRun_PointParameterRoundTrip: since rmp #2048 a Point2D or Point3D
// parameter binds as a point and is returned as the same structure. (Before, a
// spatial Struct was refused as a client type error.)
func TestHandleRun_PointParameterRoundTrip(t *testing.T) {
	t.Parallel()
	for _, sent := range []packstream.Struct{
		{Tag: tagPoint2D, Fields: []packstream.Value{int64(4326), 12.5, 55.25}},
		{Tag: tagPoint3D, Fields: []packstream.Value{int64(4979), 12.5, 55.25, 100.0}},
	} {
		sess := newReadySession(t)
		msgs, err := sess.HandleMessage(context.Background(), &proto.Run{
			Query:      "RETURN $p AS p",
			Parameters: map[string]packstream.Value{"p": sent},
			Extra:      map[string]packstream.Value{},
		})
		if err != nil || !isSuccess(msgs) {
			t.Fatalf("RUN with %v: msgs=%#v err=%v", sent, msgs, err)
		}
		msgs, err = sess.HandleMessage(context.Background(), &proto.Pull{N: -1, QID: -1})
		if err != nil {
			t.Fatalf("PULL: %v", err)
		}
		rec, ok := msgs[0].(*proto.Record)
		if !ok || len(rec.Data) != 1 || !reflect.DeepEqual(rec.Data[0], sent) {
			t.Fatalf("PULL: %#v, want one RECORD holding %#v", msgs[0], sent)
		}
	}
}
