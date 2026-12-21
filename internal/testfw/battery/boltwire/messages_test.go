package boltwire

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// tagTelemetry is the TELEMETRY signature (bolt/message.adoc, Bolt 5.4+);
// bolt/proto defines no constant for it.
const tagTelemetry = 0x54

// messageSpec is one Bolt message of the specification: its signature, its
// field count, the first version that defines it, and a generator of a random
// instance as a bolt/proto value.
type messageSpec struct {
	name     string
	tag      byte
	fields   int
	since    proto.Version
	request  bool
	generate func(r *rand.Rand) any
}

func versionAtLeast(v, min proto.Version) bool {
	return v.Major > min.Major || v.Major == min.Major && v.Minor >= min.Minor
}

func randMap(r *rand.Rand) map[string]packstream.Value {
	budget := 512
	m := make(map[string]packstream.Value)
	for range r.IntN(4) {
		m[genString(r, &budget)] = genValue(r, 2, &budget)
	}
	return m
}

func randList(r *rand.Rand) []packstream.Value {
	budget := 512
	l := make([]packstream.Value, r.IntN(4))
	for i := range l {
		l[i] = genValue(r, 2, &budget)
	}
	return l
}

// messageSpecs lists every request and response message of Bolt 4.4–5.6 that
// bolt/proto models, with the signatures and field counts of
// bolt/message.adoc.
var messageSpecs = []messageSpec{
	{"HELLO", proto.TagHello, 1, proto.Version{Major: 4, Minor: 4}, true, func(r *rand.Rand) any { return &proto.Hello{Extra: randMap(r)} }},
	{"LOGON", proto.TagLogon, 1, proto.Version{Major: 5, Minor: 1}, true, func(r *rand.Rand) any { return &proto.Logon{Auth: randMap(r)} }},
	{"LOGOFF", proto.TagLogoff, 0, proto.Version{Major: 5, Minor: 1}, true, func(*rand.Rand) any { return &proto.Logoff{} }},
	{"GOODBYE", proto.TagGoodbye, 0, proto.Version{Major: 4, Minor: 4}, true, func(*rand.Rand) any { return &proto.Goodbye{} }},
	{"RESET", proto.TagReset, 0, proto.Version{Major: 4, Minor: 4}, true, func(*rand.Rand) any { return &proto.Reset{} }},
	{"RUN", proto.TagRun, 3, proto.Version{Major: 4, Minor: 4}, true, func(r *rand.Rand) any {
		b := 1024
		return &proto.Run{Query: genString(r, &b), Parameters: randMap(r), Extra: randMap(r)}
	}},
	{"PULL", proto.TagPull, 1, proto.Version{Major: 4, Minor: 4}, true, func(r *rand.Rand) any {
		return &proto.Pull{N: randgen.Int64(r, math.MinInt64, math.MaxInt64), QID: randgen.Int64(r, -1, math.MaxInt64)}
	}},
	{"DISCARD", proto.TagDiscard, 1, proto.Version{Major: 4, Minor: 4}, true, func(r *rand.Rand) any {
		return &proto.Discard{N: randgen.Int64(r, math.MinInt64, math.MaxInt64), QID: randgen.Int64(r, -1, math.MaxInt64)}
	}},
	{"BEGIN", proto.TagBegin, 1, proto.Version{Major: 4, Minor: 4}, true, func(r *rand.Rand) any { return &proto.Begin{Extra: randMap(r)} }},
	{"COMMIT", proto.TagCommit, 0, proto.Version{Major: 4, Minor: 4}, true, func(*rand.Rand) any { return &proto.Commit{} }},
	{"ROLLBACK", proto.TagRollback, 0, proto.Version{Major: 4, Minor: 4}, true, func(*rand.Rand) any { return &proto.Rollback{} }},
	{"ROUTE", proto.TagRoute, 3, proto.Version{Major: 4, Minor: 4}, true, func(r *rand.Rand) any {
		// Bolt 4.4+ carries {db, imp_user} in the third field; null is the
		// default database.
		var db packstream.Value
		if r.IntN(2) == 0 {
			db = map[string]packstream.Value{"db": "neo4j"}
		}
		return &proto.Route{Routing: randMap(r), Bookmarks: randList(r), DB: db}
	}},
	{"SUCCESS", proto.TagSuccess, 1, proto.Version{Major: 4, Minor: 4}, false, func(r *rand.Rand) any { return &proto.Success{Metadata: randMap(r)} }},
	{"FAILURE", proto.TagFailure, 1, proto.Version{Major: 4, Minor: 4}, false, func(r *rand.Rand) any {
		b := 1024
		return &proto.Failure{Code: genString(r, &b), Message: genString(r, &b)}
	}},
	{"IGNORED", proto.TagIgnored, 0, proto.Version{Major: 4, Minor: 4}, false, func(*rand.Rand) any { return &proto.Ignored{} }},
	{"RECORD", proto.TagRecord, 1, proto.Version{Major: 4, Minor: 4}, false, func(r *rand.Rand) any { return &proto.Record{Data: randList(r)} }},
}

// messageEqual reports whether two decoded bolt/proto messages are equal.
func messageEqual(a, b any) bool {
	switch x := a.(type) {
	case *proto.Hello:
		y, ok := b.(*proto.Hello)
		return ok && valueEqual(x.Extra, y.Extra)
	case *proto.Logon:
		y, ok := b.(*proto.Logon)
		return ok && valueEqual(x.Auth, y.Auth)
	case *proto.Run:
		y, ok := b.(*proto.Run)
		return ok && x.Query == y.Query && valueEqual(x.Parameters, y.Parameters) && valueEqual(x.Extra, y.Extra)
	case *proto.Pull:
		y, ok := b.(*proto.Pull)
		return ok && *x == *y
	case *proto.Discard:
		y, ok := b.(*proto.Discard)
		return ok && *x == *y
	case *proto.Begin:
		y, ok := b.(*proto.Begin)
		return ok && valueEqual(x.Extra, y.Extra)
	case *proto.Route:
		y, ok := b.(*proto.Route)
		return ok && valueEqual(x.Routing, y.Routing) && valueEqual(x.Bookmarks, y.Bookmarks) && valueEqual(x.DB, y.DB)
	case *proto.Success:
		y, ok := b.(*proto.Success)
		return ok && valueEqual(x.Metadata, y.Metadata)
	case *proto.Failure:
		y, ok := b.(*proto.Failure)
		return ok && *x == *y
	case *proto.Record:
		y, ok := b.(*proto.Record)
		return ok && valueEqual(x.Data, y.Data)
	case *proto.Logoff, *proto.Goodbye, *proto.Reset, *proto.Commit, *proto.Rollback, *proto.Ignored:
		return fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b)
	default:
		return false
	}
}

// encodeMessage encodes m as a request or a response.
func encodeMessage(m any, request bool) ([]byte, error) {
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	encodeFn := proto.EncodeResponse
	if request {
		encodeFn = proto.EncodeRequest
	}
	if err := encodeFn(enc, m); err != nil {
		return nil, err
	}
	if err := enc.Flush(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// TestEveryMessageOfEveryVersionRoundTrips encodes random instances of every
// message each supported Bolt version defines, checks the structure signature
// and field count against bolt/message.adoc, and decodes them back.
func TestEveryMessageOfEveryVersionRoundTrips(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	n := testfw.AtLeast(r, 30)
	for _, v := range proto.SupportedVersions {
		for _, ms := range messageSpecs {
			if !versionAtLeast(v, ms.since) {
				continue
			}
			t.Run(fmt.Sprintf("v%d.%d/%s", v.Major, v.Minor, ms.name), func(t *testing.T) {
				for range n {
					m := ms.generate(r)
					b, err := encodeMessage(m, ms.request)
					if err != nil {
						t.Fatalf("encode %T: %v", m, err)
					}
					tag, fields, err := packstream.NewDecoder(bytes.NewReader(b)).ReadStructHeader()
					if err != nil || tag != ms.tag || fields != ms.fields {
						t.Fatalf("%s header: tag %#x fields %d (%v), spec tag %#x fields %d", ms.name, tag, fields, err, ms.tag, ms.fields)
					}
					decodeFn := proto.DecodeResponse
					if ms.request {
						decodeFn = proto.DecodeRequest
					}
					got, err := decodeFn(packstream.NewDecoder(bytes.NewReader(b)))
					if err != nil {
						t.Fatalf("decode %s (% x...): %v", ms.name, head(b), err)
					}
					if !messageEqual(m, got) {
						t.Fatalf("%s round trip: sent %+v, decoded %+v", ms.name, m, got)
					}
				}
			})
		}
	}
}

// TestTelemetryMessageDecodes requires DecodeRequest to accept TELEMETRY
// {api: Integer} (bolt/message.adoc, "Request message TELEMETRY", Bolt 5.4+:
// "If the client ignores the hint, the server must still accept the TELEMETRY
// message"). bolt/proto advertises 5.4–5.6 but has no TELEMETRY message.
func TestTelemetryMessageDecodes(t *testing.T) {
	testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3710: bolt/proto has no TELEMETRY message (Bolt 5.4+)")
	in := []byte{0xB1, tagTelemetry, 0x01}
	if _, err := proto.DecodeRequest(packstream.NewDecoder(bytes.NewReader(in))); err != nil {
		t.Fatalf("TELEMETRY 1 (% x): %v", in, err)
	}
}
