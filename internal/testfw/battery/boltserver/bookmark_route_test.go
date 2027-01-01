package boltserver

// Bookmarks and ROUTE responses, as docs/bolt.md documents them.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// bookmarkOf returns the bookmark in SUCCESS metadata, or "" when it has none.
func bookmarkOf(meta map[string]packstream.Value) string {
	bm, _ := meta["bookmark"].(string)
	return bm
}

// writeWithBookmark runs an autocommit write and returns the bookmark of its
// terminal SUCCESS.
func (c *client) writeWithBookmark(q string) string {
	c.t.Helper()
	run := c.expect("RUN "+q, runMsg(q, nil), kSuccess)
	if _, ok := run.meta["bookmark"]; ok {
		c.t.Fatalf("RUN SUCCESS carries a bookmark %v; it belongs on the terminal SUCCESS", run.meta)
	}
	bm := bookmarkOf(c.expect("PULL "+q, pullAll, kSuccess).meta)
	if bm == "" {
		c.t.Fatalf("the terminal SUCCESS of autocommit %q carries no bookmark", q)
	}
	return bm
}

// TestBookmarks checks docs/bolt.md, Protocol conformance notes, bookmark: an
// autocommit statement's terminal SUCCESS and a COMMIT SUCCESS carry a
// bookmark, a statement inside an explicit transaction does not; bookmarks
// increase (each Server numbers its own, rmp #3772); a read
// that presents the bookmark of a write, on another connection, sees the
// write; an unknown bookmark is accepted (incoming bookmarks are logged and
// otherwise ignored).
func TestBookmarks(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	srv := startServer(t, f.eng, &server.Options{})
	vers := modernVersions()
	writer := login(t, srv.addr, testfw.Pick(env.Rand(), vers))
	reader := login(t, srv.addr, testfw.Pick(env.Rand(), vers))

	bm1 := writer.writeWithBookmark("CREATE (:BM {i: 1}) RETURN 1")
	readWith := func(bm string, want int64) {
		t.Helper()
		mode := testfw.Pick(env.Rand(), []string{"r", "w"})
		reader.expect("BEGIN with the bookmark", beginMsg(map[string]packstream.Value{"bookmarks": []packstream.Value{bm}, "mode": mode}), kSuccess)
		if v := reader.value("MATCH (n:BM) RETURN count(n) AS c"); v != want {
			t.Fatalf("a transaction begun with bookmark %s counts %v :BM nodes, want %d", bm, v, want)
		}
		if bookmarkOf(reader.expect("COMMIT", &proto.Commit{}, kSuccess).meta) == "" {
			t.Fatal("COMMIT SUCCESS carries no bookmark")
		}
		run := runMsg("MATCH (n:BM) RETURN count(n) AS c", nil)
		run.Extra["bookmarks"] = []packstream.Value{bm}
		reader.expect("autocommit RUN with the bookmark", run, kSuccess)
		rep := reader.expect("PULL", pullAll, kSuccess)
		if rep.records[0][0] != want {
			t.Fatalf("an autocommit read with bookmark %s counts %v :BM nodes, want %d", bm, rep.records[0][0], want)
		}
	}
	readWith(bm1, 1)

	writer.expect("BEGIN", beginMsg(nil), kSuccess)
	run := writer.expect("RUN in a transaction", runMsg("CREATE (:BM {i: 2}) RETURN 1", nil), kSuccess)
	pull := writer.expect("PULL in a transaction", pullAll, kSuccess)
	for _, rep := range []reply{run, pull} {
		if bm, ok := rep.meta["bookmark"]; ok {
			t.Fatalf("a SUCCESS inside an explicit transaction carries bookmark %v", bm)
		}
	}
	bm2 := bookmarkOf(writer.expect("COMMIT", &proto.Commit{}, kSuccess).meta)
	if bm2 <= bm1 {
		t.Fatalf("COMMIT bookmark %q does not follow the earlier %q", bm2, bm1)
	}
	readWith(bm2, 2)
	readWith("FB:k-not-a-bookmark", 2)
}

// TestBookmarkCausality runs, at each published stress level, that many
// goroutines, each with a writer and a reader connection: every autocommit
// write's bookmark is handed to the reader, whose transaction must see the
// write. Connections are distinct, so the property is the Bolt bookmark's
// causal chaining (bolt/message.adoc, BEGIN bookmarks), under concurrent
// commits of the other goroutines.
func TestBookmarkCausality(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	srv := startServer(t, f.eng, &server.Options{})
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	levels := stress.Levels(env)
	for _, level := range levels {
		stress.Run(t, env, stress.Config{
			Levels: []int{level},
			Ops:    testfw.AtLeast(env.Rand(), 6) * level,
			Workers: []stress.Worker{func(_ context.Context, g *stress.Goroutine) error {
				return bookmarkChain(srv.addr, ver, fmt.Sprintf("%d-%d", g.Level, g.Index), g)
			}},
		})
	}
}

// bookmarkChain is one goroutine of TestBookmarkCausality.
func bookmarkChain(addr string, ver proto.Version, id string, g *stress.Goroutine) error {
	var conns [2]*boltConn
	defer func() {
		for _, c := range conns {
			if c != nil {
				c.close()
			}
		}
	}()
	for i := range conns {
		c, err := dialBolt(addr, ver, nil)
		if err != nil {
			return err
		}
		conns[i] = c
		rep, err := c.authenticate(authMap(principal, credentials))
		if err != nil {
			return fmt.Errorf("authenticate: %w", err)
		}
		if rep.kind != kSuccess {
			return fmt.Errorf("authenticate: %s", rep)
		}
	}
	writer, reader := conns[0], conns[1]
	params := map[string]packstream.Value{"w": id}
	for k := 1; k <= g.Ops && !g.Stopped(); k++ {
		rep, err := writer.roundTrip(runMsg("CREATE (:BMC {w: $w}) RETURN 1", params))
		if err != nil {
			return fmt.Errorf("write %d RUN: %w", k, err)
		}
		if rep.kind != kSuccess {
			return fmt.Errorf("write %d RUN: %s", k, rep)
		}
		if rep, err = writer.roundTrip(pullAll); err != nil {
			return fmt.Errorf("write %d PULL: %w", k, err)
		}
		bm := bookmarkOf(rep.meta)
		if rep.kind != kSuccess || bm == "" {
			return fmt.Errorf("write %d PULL: %s with bookmark %q", k, rep, bm)
		}
		steps := []any{
			beginMsg(map[string]packstream.Value{"bookmarks": []packstream.Value{bm}, "mode": "r"}),
			runMsg("MATCH (n:BMC {w: $w}) RETURN count(n) AS c", params),
			pullAll,
			&proto.Commit{},
		}
		for i, msg := range steps {
			rep, err := reader.roundTrip(msg)
			if err != nil {
				return err
			}
			if rep.kind != kSuccess {
				return fmt.Errorf("reader step %d after write %d: %s", i, k, rep)
			}
			if i == 2 && (len(rep.records) != 1 || rep.records[0][0] != int64(k)) {
				return fmt.Errorf("goroutine %s: a read with bookmark %s of write %d counts %v nodes, want %d", id, bm, k, rep.records, k)
			}
		}
	}
	return nil
}

// TestRoute checks docs/bolt.md, Routing: ROUTE in READY answers a
// single-host table (WRITE, READ and ROUTE at the listener address, TTL 300);
// before authentication it is refused with Request.Invalid and no table; in a
// transaction it is a protocol error that rolls the transaction back and
// closes the connection.
func TestRoute(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	srv := startServer(t, f.eng, &server.Options{})
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	routes := []*proto.Route{
		{Routing: map[string]packstream.Value{"address": srv.addr}},
		{Routing: map[string]packstream.Value{}, DB: "neo4j"},
		{Routing: map[string]packstream.Value{"address": "elsewhere:7687"}, Bookmarks: []packstream.Value{"FB:k00000001"}},
	}
	c := login(t, srv.addr, ver)
	for i, r := range routes {
		rep := c.expect(fmt.Sprintf("ROUTE %d in READY", i), r, kSuccess)
		if err := checkRoutingTable(rep.meta, srv.addr); err != nil {
			t.Fatalf("ROUTE %d: %v", i, err)
		}
	}
	c.alive("the session after ROUTE")

	pre := dial(t, srv.addr, ver, nil)
	pre.expect("HELLO", helloFor(ver, nil), kSuccess)
	rep := pre.do(routes[0])
	if rep.kind != kClosed && (rep.kind != kFailure || rep.code != codeInvalid) {
		t.Fatalf("ROUTE before LOGON: %s, want FAILURE %s", rep, codeInvalid)
	}
	pre.mustClose("ROUTE before LOGON", ioTimeout)

	tx := login(t, srv.addr, ver)
	tx.expect("BEGIN", beginMsg(nil), kSuccess)
	tx.value("CREATE (:RouteTx) RETURN 1")
	rep = tx.do(routes[0])
	if rep.kind != kClosed && (rep.kind != kFailure || rep.code != codeInvalid) {
		t.Fatalf("ROUTE in TX_READY: %s, want FAILURE %s", rep, codeInvalid)
	}
	tx.mustClose("ROUTE in TX_READY", ioTimeout)
	awaitNoTransactions(t, srv, boundWithin)
	if n := f.mustCount(ctx, t, "RouteTx"); n != 0 {
		t.Fatalf("%d :RouteTx nodes after ROUTE in a transaction, want 0 (rolled back)", n)
	}
}

// bookmarkNumber parses the counter of a bookmark "FB:kXXXXXXXX".
func bookmarkNumber(t *testing.T, bm string) uint64 {
	t.Helper()
	number := bm
	if parts := strings.SplitN(bm, ":", 3); len(parts) == 3 { // the store and the instant follow
		number = parts[0] + ":" + parts[1]
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(number, "FB:k"), 16, 64)
	if err != nil || !strings.HasPrefix(bm, "FB:k") {
		t.Fatalf("bookmark %q is not FB:k<hex>: %v", bm, err)
	}
	return n
}

// TestBookmarkNumberingPerServer starts two servers in one process: each
// numbers its own bookmarks from 1, and commits on one never advance the
// other's numbering (rmp #3772). Autocommit and COMMIT bookmarks share a
// server's sequence.
func TestBookmarkNumberingPerServer(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	servers := [2]*client{
		login(t, startServer(t, f.eng, &server.Options{}).addr, ver),
		login(t, startServer(t, f.eng, &server.Options{}).addr, ver),
	}
	var want [2]uint64
	for i := range testfw.AtLeast(env.Rand(), 8) {
		s := env.Rand().IntN(2)
		if i < 2 {
			s = i // both servers commit before any other draw
		}
		c := servers[s]
		var bm string
		if env.Rand().IntN(2) == 0 {
			bm = c.writeWithBookmark(fmt.Sprintf("CREATE (:BMN {i: %d}) RETURN 1", i))
		} else {
			c.expect("BEGIN", beginMsg(nil), kSuccess)
			c.value(fmt.Sprintf("CREATE (:BMN {i: %d}) RETURN 1", i))
			bm = bookmarkOf(c.expect("COMMIT", &proto.Commit{}, kSuccess).meta)
		}
		want[s]++
		if got := bookmarkNumber(t, bm); got != want[s] {
			t.Fatalf("commit %d on server %d: bookmark %s (number %d), want number %d: the servers share a numbering", i, s, bm, got, want[s])
		}
	}
}
