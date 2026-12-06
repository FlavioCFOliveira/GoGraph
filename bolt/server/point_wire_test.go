package server_test

// point_wire_test.go — POINT over the Bolt wire (rmp #2048). The structures
// follow the Bolt structure semantics
// (neo4j.com/docs/bolt/current/bolt/structure-semantics/): Point2D is tag 0x58
// with fields srid::Integer, x::Float, y::Float; Point3D is tag 0x59 with a
// fourth field z::Float. Points travel in both directions: in RECORDs and as RUN
// parameters.

import (
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
)

func TestPoint_WireRoundTrip(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, server.Options{})
	c := newBoltTestClient(t, addr)
	defer c.close(t)
	c.negotiate(t)
	c.hello(t)

	p2 := packstream.Struct{Tag: 0x58, Fields: []packstream.Value{int64(4326), 12.994341, 55.611784}}
	p3 := packstream.Struct{Tag: 0x59, Fields: []packstream.Value{int64(9157), 1.0, 2.0, 3.5}}
	c.run(t, `RETURN point({x: 2.3, y: 4.5}) AS a, point({x: 1, y: 2, z: 3.5}) AS b,
		$p2 AS c, $p3 AS d, $p2.latitude AS lat, $p3 = point({x: 1, y: 2, z: 3.5}) AS eq,
		[$p2] AS l`, map[string]any{"p2": p2, "p3": p3})
	recs, _ := c.pullAll(t)
	if len(recs) != 1 {
		t.Fatalf("records = %v, want one", recs)
	}
	want := []packstream.Value{
		packstream.Struct{Tag: 0x58, Fields: []packstream.Value{int64(7203), 2.3, 4.5}},
		p3,
		p2,
		p3,
		55.611784,
		true,
		[]packstream.Value{p2},
	}
	if !reflect.DeepEqual(recs[0], want) {
		t.Fatalf("record = %#v\nwant     %#v", recs[0], want)
	}
}

// TestPoint_WireParamMalformedIsRefused: a Point struct whose SRID does not match
// its dimension, or whose coordinate is not a Float, is not a point; BindParams
// refuses it as an unsupported parameter type.
func TestPoint_WireParamMalformedIsRefused(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, server.Options{})
	for _, bad := range []packstream.Struct{
		{Tag: 0x58, Fields: []packstream.Value{int64(9157), 1.0, 2.0}},      // 3D SRID in a Point2D
		{Tag: 0x59, Fields: []packstream.Value{int64(7203), 1.0, 2.0, 3.0}}, // 2D SRID in a Point3D
		{Tag: 0x58, Fields: []packstream.Value{int64(1234), 1.0, 2.0}},      // unknown SRID
		{Tag: 0x58, Fields: []packstream.Value{int64(7203), int64(1), 2.0}}, // Integer coordinate
		{Tag: 0x58, Fields: []packstream.Value{int64(7203), 1.0}},           // missing field
	} {
		c := newBoltTestClient(t, addr)
		c.negotiate(t)
		c.hello(t)
		c.sendRequest(t, &proto.Run{Query: "RETURN $p", Parameters: map[string]packstream.Value{"p": bad}, Extra: map[string]any{}})
		if _, ok := c.recvResponse(t).(*proto.Failure); !ok {
			t.Errorf("malformed point %#v was accepted", bad)
		}
		c.close(t)
	}
}
