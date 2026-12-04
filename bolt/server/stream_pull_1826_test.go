package server

// stream_pull_1826_test.go — Bolt streaming across PULL round trips (rmp #1826):
// the wire bytes of a streamed result are byte-identical to the materialised
// ones, PULL n pages a stream that stays open between round trips, and a cap
// hit mid-stream sends the rows below it before FAILURE (decision D5).

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// streamWireGraph builds a graph whose every entity carries at most one
// property: PackStream writes a map in Go map order, so only single-entry maps
// have a fixed byte encoding to compare.
func streamWireGraph(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngine(g)
	for _, q := range []string{
		"UNWIND range(1, 40) AS i CREATE (:P {i: i})",
		"MATCH (a:P), (b:P) WHERE b.i = a.i + 1 CREATE (a)-[:NEXT {d: a.i}]->(b)",
		"CREATE (:Q {t: date('2026-12-04')}), (:Q {t: datetime('2026-12-04T10:00:00Z')}), (:Q {t: null}), (:Q {t: [1, 'x', 2.5]})",
	} {
		r, err := eng.RunInTx(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		_ = r.Close()
	}
	return g
}

// pullTranscript runs query on a fresh session over eng, pulling n rows per
// PULL until the stream ends, and returns the PackStream bytes of every RECORD
// with the has_more flag of every PULL SUCCESS, or the FAILURE code that ended
// it.
func pullTranscript(t *testing.T, eng *cypher.Engine, query string, n int64) (records []byte, flags, failure string) {
	t.Helper()
	sess := newSession(eng, NoAuthHandler{}, "")
	sess.setBoltVersion(proto.Version{Major: 5, Minor: 0})
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	sess.setRecordSink(func(rec *proto.Record) error {
		return encodeRecordFast(enc, rec.Data)
	})
	ctx := context.Background()
	if _, err := sess.HandleMessage(ctx, helloMsg()); err != nil {
		t.Fatal(err)
	}
	resp, err := sess.HandleMessage(ctx, &proto.Run{Query: query, Extra: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := resp[0].(*proto.Failure); ok {
		return nil, "", f.Code
	}
	for i := 0; i < 1000; i++ {
		resp, err = sess.HandleMessage(ctx, &proto.Pull{N: n, QID: -1})
		if err != nil {
			t.Fatal(err)
		}
		switch m := resp[len(resp)-1].(type) {
		case *proto.Failure:
			_ = enc.Flush()
			return buf.Bytes(), flags, m.Code
		case *proto.Success:
			more, _ := m.Metadata["has_more"].(bool)
			flags += fmt.Sprintf("%v ", more)
			if !more {
				if err := enc.Flush(); err != nil {
					t.Fatal(err)
				}
				return buf.Bytes(), flags, ""
			}
		default:
			t.Fatalf("PULL answered %T", m)
		}
	}
	t.Fatal("the stream never ended")
	return nil, "", ""
}

// TestStreamedPull_WireBytesIdentical: for every query and every PULL size,
// the streamed session sends exactly the RECORD bytes and has_more sequence of
// a materialised one.
func TestStreamedPull_WireBytesIdentical(t *testing.T) {
	g := streamWireGraph(t)
	streamed := cypher.NewEngine(g)
	materialised := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxDeferredResults: -1})
	for _, q := range []string{
		"MATCH (n:P) RETURN n.i AS i, toString(n.i) AS s, n.i * 0.5 AS f, n.i % 2 = 0 AS b ORDER BY i",
		"MATCH (n:P) RETURN n ORDER BY n.i",
		"MATCH (a:P)-[r:NEXT]->(b) RETURN a, r, b ORDER BY a.i",
		"MATCH p = (a:P)-[:NEXT*2]->(b) RETURN p ORDER BY a.i",
		"MATCH (q:Q) RETURN q.t AS t ORDER BY toString(q.t)",
		"UNWIND range(1, 25) AS x RETURN x, [x, x * 2] AS l, {k: x} AS m, null AS z",
		"MATCH (n:P) RETURN count(n) AS c, sum(n.i) AS s",
		// Result root = RETURN projection: entities encoded straight from the
		// snapshot (rmp #1825). A label scan's order is the same on both engines.
		"MATCH (n:P) RETURN n",
		"MATCH (n:P) RETURN n.i AS i, n, n AS again",
		"MATCH (a:P)-[r:NEXT]->(b) RETURN a, r, b",
		"MATCH (a:P)<-[r:NEXT]-(b) RETURN r, b.i AS bi",
		"MATCH (a:P)-[r:NEXT]-(b) RETURN r",
		"MATCH (q:Q) RETURN q",
	} {
		for _, n := range []int64{-1, 1, 7} {
			wantRec, wantFlags, wantFail := pullTranscript(t, materialised, q, n)
			gotRec, gotFlags, gotFail := pullTranscript(t, streamed, q, n)
			if wantFail != "" || gotFail != "" {
				t.Fatalf("%s (PULL %d): failures %q / %q", q, n, wantFail, gotFail)
			}
			if !bytes.Equal(wantRec, gotRec) {
				t.Fatalf("%s (PULL %d): RECORD bytes differ (%d vs %d bytes)", q, n, len(wantRec), len(gotRec))
			}
			if wantFlags != gotFlags {
				t.Fatalf("%s (PULL %d): has_more %q vs %q", q, n, wantFlags, gotFlags)
			}
		}
	}
	if s := g.MVCCStats().ActiveSnapshots; s != 0 {
		t.Fatalf("%d snapshots held after every stream ended", s)
	}
}

// TestStreamedPull_StaysOpenAcrossPulls: between two PULLs the stream holds one
// snapshot, and the rows a writer commits meanwhile are not in it.
func TestStreamedPull_StaysOpenAcrossPulls(t *testing.T) {
	g := streamWireGraph(t)
	eng := cypher.NewEngine(g)
	sess := newSession(eng, NoAuthHandler{}, "")
	ctx := context.Background()
	if _, err := sess.HandleMessage(ctx, helloMsg()); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.HandleMessage(ctx, &proto.Run{Query: "MATCH (n:P) RETURN n.i AS i", Extra: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	first, err := sess.HandleMessage(ctx, &proto.Pull{N: 5, QID: -1})
	if err != nil {
		t.Fatal(err)
	}
	if got := g.MVCCStats().ActiveSnapshots; got != 1 {
		t.Fatalf("%d snapshots between PULLs, want the stream's 1", got)
	}
	w, err := eng.RunInTx(ctx, "UNWIND range(100, 109) AS i CREATE (:P {i: i})", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	rest, err := sess.HandleMessage(ctx, &proto.Pull{N: -1, QID: -1})
	if err != nil {
		t.Fatal(err)
	}
	if rows := len(first) - 1 + len(rest) - 1; rows != 40 {
		t.Fatalf("the stream returned %d rows, want the 40 of its snapshot", rows)
	}
	if got := g.MVCCStats().ActiveSnapshots; got != 0 {
		t.Fatalf("%d snapshots after the stream ended", got)
	}
}

// TestStreamedPull_CapMidStream is decision D5: the rows below the cap are sent,
// then FAILURE LimitExceeded.
func TestStreamedPull_CapMidStream(t *testing.T) {
	g := streamWireGraph(t)
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxResultRows: 10})
	sess := newSession(eng, NoAuthHandler{}, "")
	// The serve loop's sink writes each RECORD as it is produced, which is what
	// puts the rows below the cap on the wire before the FAILURE.
	sent := 0
	sess.setRecordSink(func(*proto.Record) error { sent++; return nil })
	ctx := context.Background()
	if _, err := sess.HandleMessage(ctx, helloMsg()); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.HandleMessage(ctx, &proto.Run{Query: "MATCH (n:P) RETURN n.i AS i", Extra: map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	resp, err := sess.HandleMessage(ctx, &proto.Pull{N: -1, QID: -1})
	if err != nil {
		t.Fatal(err)
	}
	f, ok := resp[len(resp)-1].(*proto.Failure)
	if !ok || f.Code != "Neo.ClientError.General.LimitExceeded" {
		t.Fatalf("last response %#v, want FAILURE LimitExceeded", resp[len(resp)-1])
	}
	if sent != 10 {
		t.Fatalf("%d RECORDs before the FAILURE, want the 10 below the cap", sent)
	}
	if got := g.MVCCStats().ActiveSnapshots; got != 0 {
		t.Fatalf("%d snapshots after the capped stream", got)
	}
}
