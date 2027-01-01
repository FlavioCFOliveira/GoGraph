package server_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPullEndsWithItsSnapshot_4078: a client pulls some rows, the snapshot of the stream is then
// revoked and the rest of its rows is deleted. The next PULL or DISCARD ends with FAILURE, never
// with a SUCCESS after fewer rows.
func TestPullEndsWithItsSnapshot_4078(t *testing.T) {
	testfw.Begin(t)
	const rows = 200
	for _, q := range []string{"MATCH (n:N) RETURN n.i", "MATCH (n:N) WHERE n.i > 0 RETURN n", "MATCH (:N)-[r:R]->(m) RETURN r, m"} {
		for _, first := range []int64{1, rows / 2, rows - 1} {
			for _, next := range []any{&proto.Pull{N: -1, QID: -1}, &proto.Pull{N: rows, QID: -1}, &proto.Discard{N: -1, QID: -1}} {
				g := lpgtest.StringFloat64(t)
				pg, ok := g.Backend().(*paged.Graph[string, float64])
				if !ok {
					t.Fatalf("backend %T", g.Backend())
				}
				addr := startTestServerWithEngine(t, cypher.NewEngine(g), server.Options{})
				open := func() *boltTestClient {
					c := newBoltTestClient(t, addr)
					c.negotiate(t)
					c.hello(t)
					return c
				}
				c, w := open(), open()
				do := func(q string) { t.Helper(); w.run(t, q, nil); w.pullAll(t) }
				do("UNWIND range(1, 200) AS i CREATE (:N {i: i})-[:R {k: i}]->(:M {i: i})")
				do("CREATE (:Z {c: 0})")
				c.run(t, q, nil)
				c.sendRequest(t, &proto.Pull{N: first, QID: -1})
				got := int64(0)
				read := func() any {
					for {
						m := c.recvResponse(t)
						if _, ok := m.(*proto.Record); !ok {
							return m
						}
						got++
					}
				}
				if s, ok := read().(*proto.Success); !ok || got != first || s.Metadata["has_more"] != packstream.Value(true) {
					t.Fatalf("%s: the first page: %d rows, %+v", q, got, s)
				}
				do("MATCH (n) WHERE n:N OR n:M DETACH DELETE n")
				ret := pg.Components().Retention
				ret.SetBytes(1)
				for i := 0; ret.Stats().Revoked == 0; i++ {
					if i == 20_000 {
						t.Fatal("the snapshot is not revoked")
					}
					do("MATCH (n:Z) SET n.c = n.c + 1")
				}
				ret.SetBytes(0)
				c.sendRequest(t, next)
				switch m := read().(type) {
				case *proto.Failure:
					if want := "Neo.TransientError.Transaction.Outdated"; m.Code != want {
						t.Errorf("%s: code %s, want %s", q, m.Code, want)
					}
				default:
					t.Errorf("ROWS MISSING without an error: %s, %d rows of %d, then %T %+v", q, got, rows, next, m)
				}
				c.close(t)
				w.close(t)
			}
		}
	}
}
