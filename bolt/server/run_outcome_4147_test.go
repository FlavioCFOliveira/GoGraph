package server_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
)

// serve4147 serves eng and returns the address; the server ends with the test.
func serve4147(t *testing.T, eng *cypher.Engine) string {
	t.Helper()
	srv, err := server.NewServer(eng, server.Options{Auth: server.NoAuthHandler{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ln := listen(t)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background(), ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := errors.Join(srv.Shutdown(ctx), waitServe(t, done)); err != nil {
			t.Error(err)
		}
	})
	return ln.Addr().String()
}

// exec4147 runs query on eng and returns the number of its rows.
func exec4147(t *testing.T, eng *cypher.Engine, query string) (rows int) {
	t.Helper()
	res, err := eng.RunAny(t.Context(), query, nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
		rows++
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatal(err)
	}
	return rows
}

// TestRunSaysWhatIsStored_4147: the RUN of an autocommit write has its SUCCESS when the write is
// stored, and a FAILURE when it is not. RUN is sent alone, as by a client that loses its connection
// before the PULL.
func TestRunSaysWhatIsStored_4147(t *testing.T) {
	testfw.Begin(t)
	eng := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), cypher.EngineOptions{MaxResultRows: 100})
	exec4147(t, eng, "CREATE CONSTRAINT u FOR (n:U) REQUIRE n.k IS UNIQUE")
	exec4147(t, eng, "CREATE (:U {k: 1})")
	addr := serve4147(t, eng)
	for _, tc := range []struct {
		query string
		nodes int
	}{
		{"CREATE (n:W) RETURN n", 1},
		{"MERGE (n:W {k: 1}) RETURN n.k AS k", 1},
		{"CREATE (:W), (:U {k: 1})", 0},
		{"CREATE (:W) WITH 1 AS x UNWIND [1, 0] AS d RETURN x / d AS q", 0},
		{"CREATE (:W) WITH 1 AS o UNWIND range(1, 500) AS i RETURN i", 0},
		{"CREATE (:W) RETURN toInteger([1]) AS q", 0},
	} {
		before := exec4147(t, eng, "MATCH (n:W) RETURN 1 AS i")
		c := openReady(t, addr, 5, 4)
		resp, err := c.roundTrip(&proto.Run{Query: tc.query, Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}})
		if err != nil {
			t.Fatal(err)
		}
		_, ok := resp.(*proto.Success)
		if n := exec4147(t, eng, "MATCH (n:W) RETURN 1 AS i") - before; n != tc.nodes || ok != (n == 1) {
			t.Errorf("%s: %d nodes are stored, want %d, and RUN got %+v", tc.query, n, tc.nodes, resp)
		}
		if !ok { // the connection is as good as after any failed RUN
			c.sendRequest(t, &proto.Reset{})
			c.recvSuccess(t)
			c.run(t, "RETURN 1 AS i", nil)
			c.pullAll(t)
		}
		c.close(t)
	}
	// A reading statement keeps its rows, and fails behind them.
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.run(t, "UNWIND [1, 0] AS d RETURN 1 / d AS q", nil)
}

type brokenHost4147 struct{}

func (brokenHost4147) IncCounter(name string, _ uint64)            { panic("host: " + name) }
func (brokenHost4147) ObserveLatency(name string, _ time.Duration) { panic("host: " + name) }
func (brokenHost4147) SetGauge(name string, _ float64)             { panic("host: " + name) }

// TestBrokenMetricsBackend_4147: the metrics backend of the host panics at every call. Each client
// gets the answers it would get without that, that of its COMMIT above all, and the graph closes.
func TestBrokenMetricsBackend_4147(t *testing.T) {
	testfw.Begin(t)
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(prev)
	metrics.SetBackend(brokenHost4147{})
	defer metrics.SetBackend(nil)
	eng := newEngine(t)
	addr := serve4147(t, eng)
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.run(t, "CREATE (n:W) RETURN n", nil)
	c.pullAll(t)
	c.run(t, "UNWIND range(1, 6) AS i CALL { CREATE (:W) } IN TRANSACTIONS OF 2 ROWS", nil)
	c.pullAll(t)
	c.begin(t)
	c.run(t, "CREATE (n:W) RETURN n", nil)
	c.pullAll(t)
	if s := c.commit(t); !strings.HasPrefix(s.Metadata["bookmark"].(string), "FB:") {
		t.Errorf("COMMIT: %+v", s)
	}
	c.begin(t)
	c.run(t, "CREATE (n:W) RETURN n", nil)
	c.pullAll(t)
	c.rollback(t)
	if n := exec4147(t, eng, "MATCH (n:W) RETURN 1 AS i"); n != 8 {
		t.Errorf("%d nodes are stored, want 8", n)
	}
}
