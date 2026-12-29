package server_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/config"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// wireDepth is the limit of docs/bolt.md.
const wireDepth = 128

// nested returns the text of a list nested to depth levels.
func nested(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }

// depthOf returns the levels of a list that holds one list or none.
func depthOf(v packstream.Value) int {
	n := 0
	for {
		l, ok := v.([]packstream.Value)
		if !ok {
			return n
		}
		n++
		if len(l) == 0 {
			return n
		}
		v = l[0]
	}
}

// expectLimit reads a FAILURE with the code and the number of the limit.
func expectLimit(t *testing.T, c *boltTestClient) {
	t.Helper()
	f := c.recvFailure(t)
	if f.Code != limitCode || !strings.Contains(f.Message, fmt.Sprint(wireDepth)) {
		t.Errorf("FAILURE %q %q, want %s and the limit in the text", f.Code, f.Message, limitCode)
	}
}

// expectRecovers proves FAILED and the way out of it: a request is IGNORED, RESET
// succeeds, and the same connection serves the next statement.
func expectRecovers(t *testing.T, c *boltTestClient) {
	t.Helper()
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	if m := c.recvResponse(t); kindOf(m) != kindOf(&proto.Ignored{}) {
		t.Fatalf("a request after the FAILURE: %T, want IGNORED", m)
	}
	c.sendRequest(t, &proto.Reset{})
	c.recvSuccess(t)
	c.run(t, "RETURN 7 AS x", nil)
	if rows, _ := c.pullAll(t); len(rows) != 1 || rows[0][0] != packstream.Value(int64(7)) {
		t.Fatalf("after RESET: %v", rows)
	}
}

// TestNesting_FailureOnTheWire: a row that cannot be encoded gives FAILURE, wherever it
// is in the result, and the rows before it arrive whole (rmp #4067).
func TestNesting_FailureOnTheWire(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{Auth: server.NoAuthHandler{}})
	deep := nested(wireDepth + 1)
	third := "UNWIND range(1, 5) AS i RETURN CASE i WHEN 3 THEN " + deep + " ELSE i END AS v"
	for _, tc := range []struct {
		name, query string
		pull        int64
		rows        int
	}{
		{"first row", "RETURN " + deep + " AS v", -1, 0},
		{"behind a scalar of its row", "RETURN 1 AS a, 'text' AS b, " + deep + " AS v", -1, 0},
		{"third row", third, -1, 2},
		{"third row, page of two", third, 2, 2},
		{"third row, page of one", third, 1, 2},
		{"in a map", "RETURN {a: {b: " + nested(wireDepth-1) + "}} AS v", -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openReady(t, addr, 5, 4)
			c.run(t, tc.query, nil)
			rows := 0
			for done := false; !done; {
				c.sendRequest(t, &proto.Pull{N: tc.pull, QID: -1})
				for page := true; page; {
					switch m := c.recvResponse(t).(type) {
					case *proto.Record:
						rows++
						if m.Data[0] != packstream.Value(int64(rows)) {
							t.Errorf("row %d is %v", rows, m.Data)
						}
					case *proto.Success:
						if more, _ := m.Metadata["has_more"].(bool); !more {
							t.Fatalf("the stream ended with SUCCESS %v after %d rows", m.Metadata, rows)
						}
						page = false
					case *proto.Failure:
						if m.Code != limitCode || !strings.Contains(m.Message, fmt.Sprint(wireDepth)) {
							t.Errorf("FAILURE %q %q", m.Code, m.Message)
						}
						page, done = false, true
					default:
						t.Fatalf("%T", m)
					}
				}
			}
			if rows != tc.rows {
				t.Errorf("%d rows before the FAILURE, want %d", rows, tc.rows)
			}
			expectRecovers(t, c)
		})
	}
}

// TestNesting_LimitArrivesWhole: a value of 128 levels is delivered.
func TestNesting_LimitArrivesWhole(t *testing.T) {
	testfw.Begin(t)
	c := openReady(t, startTestServer(t, server.Options{Auth: server.NoAuthHandler{}}), 5, 4)
	c.run(t, "RETURN "+nested(wireDepth)+" AS v", nil)
	rows, _ := c.pullAll(t)
	if len(rows) != 1 || depthOf(rows[0][0]) != wireDepth {
		t.Fatalf("%d rows, depth %d; want one of %d levels", len(rows), depthOf(rows[0][0]), wireDepth)
	}
}

// TestNesting_Transactions: the failure rolls an explicit transaction back; a writing
// statement of its own has been committed at RUN, as docs/bolt.md says.
func TestNesting_Transactions(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{Auth: server.NoAuthHandler{}})
	for _, tc := range []struct {
		label    string
		explicit bool
		left     int64
	}{{"InTx", true, 0}, {"Auto", false, 1}} {
		c := openReady(t, addr, 5, 4)
		if tc.explicit {
			c.begin(t)
		}
		c.run(t, "CREATE (:"+tc.label+") RETURN "+nested(wireDepth+1)+" AS v", nil)
		c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
		expectLimit(t, c)
		expectRecovers(t, c)
		c.run(t, "MATCH (n:"+tc.label+") RETURN count(n) AS n", nil)
		if rows, _ := c.pullAll(t); len(rows) != 1 || rows[0][0] != packstream.Value(tc.left) {
			t.Errorf("%s: %v nodes, want %d", tc.label, rows, tc.left)
		}
	}
}

// TestNesting_Plan: the metadata of a SUCCESS can be nested too deep too: the plan of a
// long statement.
func TestNesting_Plan(t *testing.T) {
	testfw.Begin(t)
	c := openReady(t, startTestServer(t, server.Options{Auth: server.NoAuthHandler{}}), 5, 4)
	c.run(t, "EXPLAIN UNWIND [1] AS x "+strings.Repeat("WITH x LIMIT 5 ", 200)+"RETURN x", nil)
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	expectLimit(t, c)
	expectRecovers(t, c)
}

// TestNesting_DriverGetsTheErrorOnce: the official driver gets the error of the statement
// at the first attempt, and goes on with the same connection.
func TestNesting_DriverGetsTheErrorOnce(t *testing.T) {
	testfw.Begin(t)
	srv, err := server.NewServer(newEngine(t), server.Options{Auth: server.NoAuthHandler{}})
	if err != nil {
		t.Fatal(err)
	}
	ln := &acceptCounter{Listener: listen(t)}
	serveCtx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(serveCtx, ln) }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	driver, err := neo4j.NewDriverWithContext("bolt://"+ln.Addr().String(), neo4j.NoAuth(), func(c *config.Config) { c.MaxConnectionPoolSize = 1 })
	if err != nil {
		t.Fatal(err)
	}
	session := driver.NewSession(ctx, neo4j.SessionConfig{})
	attempts := 0
	_, err = session.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
		attempts++
		res, err := tx.Run(ctx, "RETURN "+nested(wireDepth+1)+" AS v", nil)
		if err != nil {
			return nil, err
		}
		return res.Collect(ctx)
	})
	var ne *neo4j.Neo4jError
	if !errors.As(err, &ne) || ne.Code != limitCode {
		t.Errorf("error %v, want %s", err, limitCode)
	}
	if attempts != 1 {
		t.Errorf("%d attempts, want 1", attempts)
	}
	res, err := session.Run(ctx, "RETURN 1 AS x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rec, err := res.Single(ctx); err != nil || rec.Values[0] != any(int64(1)) {
		t.Errorf("the next statement: %v, %v", rec, err)
	}
	if n := ln.n.Load(); n != 1 {
		t.Errorf("the driver opened %d connections, want 1", n)
	}
	if err := errors.Join(session.Close(ctx), driver.Close(ctx)); err != nil {
		t.Error(err)
	}
	stop()
	if err := waitServe(t, done); err != nil {
		t.Error(err)
	}
}
