package server_test

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// What the official drivers for Python, JavaScript, .NET and Java and cypher-shell need of
// the server (rmp #4161). The tests speak the protocol as those drivers do.

type extras = map[string]packstream.Value

// open4161 logs in on Bolt 5.minor with the given extras in HELLO.
func open4161(t *testing.T, addr string, minor uint8, hello extras) *boltTestClient {
	t.Helper()
	c := newBoltTestClient(t, addr)
	if v := c.negotiateVersion(t, 5, minor); v.Minor != minor {
		t.Fatalf("negotiated %v, want 5.%d", v, minor)
	}
	extra := extras{"user_agent": "test/1.0"}
	for k, v := range hello {
		extra[k] = v
	}
	c.sendRequest(t, &proto.Hello{Extra: extra})
	c.recvSuccess(t)
	if r, ok := c.logon51(t, "alice").(*proto.Success); !ok {
		t.Fatalf("LOGON: %T, want SUCCESS", r)
	}
	return c
}

// ask runs q and returns its rows and the metadata of the end of its stream, or the
// FAILURE after a RESET. end ends the stream: PULL or DISCARD.
func (c *boltTestClient) ask(t *testing.T, q string, extra extras, end any) (rows [][]packstream.Value, meta extras, _ *proto.Failure) {
	t.Helper()
	c.sendRequest(t, &proto.Run{Query: q, Parameters: extras{}, Extra: extra})
	if f, refused := c.recvResponse(t).(*proto.Failure); refused {
		c.sendRequest(t, &proto.Reset{})
		c.recvSuccess(t)
		return nil, nil, f
	}
	for {
		c.sendRequest(t, end)
		for {
			switch m := c.recvResponse(t).(type) {
			case *proto.Record:
				rows = append(rows, m.Data)
				continue
			case *proto.Success:
				if more, _ := m.Metadata["has_more"].(bool); !more {
					return rows, m.Metadata, nil
				}
			case *proto.Failure:
				t.Fatalf("%s: %s: %s", q, m.Code, m.Message)
			default:
				t.Fatalf("%s: %T", q, m)
			}
			break
		}
	}
}

var pullAll4161 = &proto.Pull{N: -1, QID: -1}

// count returns the rows of MATCH pattern.
func (c *boltTestClient) count(t *testing.T, pattern string) int64 {
	t.Helper()
	rows, _, f := c.ask(t, "MATCH "+pattern+" RETURN count(*)", extras{}, pullAll4161)
	if f != nil || len(rows) != 1 {
		t.Fatalf("count: %v %v", rows, f)
	}
	return rows[0][0].(int64)
}

// TestRoutingAddress_4161: the routing table names an address that the client can reach. A
// server on every interface gives back the address that the client used, or the one of
// the connection; a server on one address names that address.
func TestRoutingAddress_4161(t *testing.T) {
	testfw.Begin(t)
	anywhere := func(network, listen string) string {
		srv, err := server.NewServer(newEngine(t), server.Options{Auth: server.NoAuthHandler{}, ConnTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen(network, listen)
		if err != nil {
			t.Skipf("no %s listener on %s here: %v", network, listen, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.Serve(ctx, ln) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Serve: %v", err)
			}
		})
		_, port, err := net.SplitHostPort(ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return net.JoinHostPort("127.0.0.1", port)
	}
	one := startTestServer(t, server.Options{})
	every, every4 := anywhere("tcp", ":0"), anywhere("tcp4", "0.0.0.0:0")
	address := func(a any) extras { return extras{"address": a} }
	const name = "db.example.com:7687"

	for _, tc := range []struct {
		what, server string
		hello, route extras
		want         string
	}{
		{"address of ROUTE", every, address("hello.example.com:1"), address(name), name},
		{"address of ROUTE, IPv4", every4, nil, address(name), name},
		{"IPv6 address", every, nil, address("[2001:db8::1]:7687"), "[2001:db8::1]:7687"},
		{"address of HELLO", every, address(name), extras{}, name},
		{"no address", every, nil, extras{}, every},
		{"no address, IPv4", every4, nil, nil, every4},
		{"unspecified address", every, address("0.0.0.0:7687"), address("[::]:7687"), every},
		{"no host", every, nil, address(":7687"), every},
		{"no port", every, nil, address("db.example.com"), every},
		{"port out of range", every, nil, address("db.example.com:70000"), every},
		{"not a string", every, address(int64(1)), address(int64(2)), every},
		{"too long", every, nil, address(strings.Repeat("a", 300) + ":7687"), every},
		{"the address of the host first", one, address(name), address(name), one},
	} {
		var hello extras
		if tc.hello != nil {
			hello = extras{"routing": tc.hello}
		}
		c := open4161(t, tc.server, 6, hello)
		c.sendRequest(t, &proto.Route{Routing: tc.route})
		rt := c.recvSuccess(t).Metadata["rt"].(extras)
		for _, s := range rt["servers"].([]packstream.Value) {
			entry := s.(extras)
			if got := entry["addresses"]; !reflect.DeepEqual(got, []packstream.Value{tc.want}) {
				t.Errorf("%s: %v has %v, want %s", tc.what, entry["role"], got, tc.want)
			}
		}
		c.close(t)
	}
}

// TestAccessModeOfRun_4161: an autocommit RUN in access mode "r" changes nothing and says
// so with Neo4j's code, and still reads all there is to read.
func TestAccessModeOfRun_4161(t *testing.T) {
	env := testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	minor := testfw.Pick(env.Rand(), []uint8{1, 2, 3, 4, 5, 6})
	c := open4161(t, addr, minor, nil)
	defer c.close(t)
	label := fmt.Sprintf("Am%d", env.Rand().Uint64())
	read := extras{"mode": "r"}
	const denied = "Neo.ClientError.Statement.AccessMode"
	schema := func() int {
		rows, _, f := c.ask(t, "SHOW INDEXES", read, pullAll4161)
		cons, _, g := c.ask(t, "SHOW CONSTRAINTS", read, pullAll4161)
		if f != nil || g != nil {
			t.Fatalf("SHOW in mode r: %v %v", f, g)
		}
		return len(rows) + len(cons)
	}
	if _, _, f := c.ask(t, "CREATE (:"+label+" {k: 0, set: 7})", extras{"mode": "w"}, pullAll4161); f != nil {
		t.Fatalf("a write in mode w: %s", f.Message)
	}
	before := schema()

	writes := []string{
		"CREATE (:%s {k: 1})", "MERGE (:%s {k: 2})", "MATCH (n:%s) SET n.k = 3", "MATCH (n:%s) REMOVE n.k",
		"MATCH (n:%s) DELETE n", "MATCH (n:%s) DETACH DELETE n",
		"UNWIND [1] AS x CALL { WITH x CREATE (:%s {k: x}) } IN TRANSACTIONS", "PROFILE CREATE (:%s)",
		"MATCH (n:%s) FOREACH (x IN [1] | SET n.k = x)", "CREATE INDEX FOR (n:%s) ON (n.k)",
		"CREATE CONSTRAINT FOR (n:%s) REQUIRE n.k IS UNIQUE", "// a comment\nCREATE INDEX FOR (n:%s) ON (n.k)",
	}
	for _, w := range writes {
		q := fmt.Sprintf(w, label)
		_, _, f := c.ask(t, q, read, pullAll4161)
		if f == nil {
			t.Errorf("%s was accepted in mode r", q)
		} else if f.Code != denied {
			t.Errorf("%s: %s: %s, want %s", q, f.Code, f.Message, denied)
		}
	}
	if n, m := c.count(t, "(n:"+label+")"), c.count(t, "(n:"+label+" {k: 0})"); n != 1 || m != 1 {
		t.Errorf("%d nodes, %d as created; want 1 and 1", n, m)
	}
	if n := schema(); n != before {
		t.Errorf("%d indexes and constraints, want %d", n, before)
	}

	for q, want := range map[string]int{
		"MATCH (n:%s) RETURN n.k": 1, "MATCH (n:%s) RETURN n.set AS set": 1, "MATCH (n:%s) RETURN 'CREATE'": 1,
		"EXPLAIN CREATE (:%s)": 0, "PROFILE MATCH (n:%s) RETURN n": 1, "MATCH (n:%s) CALL db.labels() YIELD label RETURN count(label)": 1,
		"UNWIND [1, 2] AS x CALL { WITH x MATCH (n:%s) RETURN n.k AS k } IN TRANSACTIONS RETURN x, k": 2,
	} {
		q = fmt.Sprintf(q, label)
		rows, _, f := c.ask(t, q, read, pullAll4161)
		if f != nil {
			t.Errorf("%s in mode r: %s: %s", q, f.Code, f.Message)
		} else if len(rows) != want {
			t.Errorf("%s in mode r: %d rows, want %d", q, len(rows), want)
		}
	}
	for _, bad := range []any{"R", "read", "", int64(1)} {
		if _, _, f := c.ask(t, "CREATE (:"+label+")", extras{"mode": bad}, pullAll4161); f == nil || f.Code != "Neo.ClientError.Request.Invalid" {
			t.Errorf("mode %#v: %v, want Neo.ClientError.Request.Invalid", bad, f)
		}
	}

	// The same in a transaction.
	for _, w := range []string{"CREATE (:%s)", "CREATE INDEX FOR (n:%s) ON (n.k)"} {
		c.beginRead(t)
		if _, _, f := c.ask(t, fmt.Sprintf(w, label), extras{}, pullAll4161); f == nil || f.Code != denied {
			t.Errorf("%s in BEGIN {mode: r}: %v, want %s", w, f, denied)
		}
	}
	if n := c.count(t, "(n:"+label+")"); n != 1 {
		t.Errorf("%d nodes at the end, want 1", n)
	}
}

// codes4161 returns the gql_status of each status, in order, and fails when one lacks a
// field the specification or a driver reads.
func codes4161(t *testing.T, meta extras) []string {
	t.Helper()
	list, _ := meta["statuses"].([]packstream.Value)
	out := make([]string, 0, len(list))
	for _, e := range list {
		m := e.(extras)
		code, _ := m["gql_status"].(string)
		description, _ := m["status_description"].(string)
		out = append(out, code)
		if description == "" {
			t.Errorf("%s has no status_description", code)
		}
		if strings.HasSuffix(code, "000") || code == "00001" {
			if len(m) != 2 {
				t.Errorf("the result status %v has fields of a notification", m)
			}
			continue
		}
		record, _ := m["diagnostic_record"].(extras)
		for _, v := range []any{m["neo4j_code"], m["title"], m["description"], record["_classification"], record["_severity"]} {
			if s, _ := v.(string); s == "" {
				t.Errorf("incomplete notification status: %v", m)
			}
		}
	}
	return out
}

// TestStatuses_4161: from Bolt 5.6 on the end of a stream carries `statuses`, with one for
// the result and one for each notification; before, `notifications` as ever.
func TestStatuses_4161(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := open4161(t, addr, 6, nil)
	defer c.close(t)
	if _, _, f := c.ask(t, "UNWIND range(1, 5) AS k CREATE (:Gs4161 {k: k})", extras{}, pullAll4161); f != nil {
		t.Fatal(f.Message)
	}
	const cross, crossWrite = "MATCH (a:Gs4161), (b:Gs4161)", "MATCH (a:Gs4161 {k: 1}), (b:Gs4161 {k: 2}) CREATE (a)-[:R]->(b)"
	for _, tc := range []struct {
		q    string
		end  any
		want []string
	}{
		{"RETURN 1", pullAll4161, []string{"00000"}},
		{"UNWIND range(1, 5) AS x RETURN x", &proto.Pull{N: 2, QID: -1}, []string{"00000"}},
		{"UNWIND range(1, 4) AS x RETURN x", &proto.Pull{N: 4, QID: -1}, []string{"00000"}},
		{"UNWIND range(1, 5) AS x RETURN x", &proto.Discard{N: -1, QID: -1}, []string{"00000"}},
		{"MATCH (n:Nope4161) RETURN n", pullAll4161, []string{"02000"}},
		{"MATCH (n:Nope4161) RETURN n", &proto.Discard{N: -1, QID: -1}, []string{"02000"}},
		{"CREATE (:Gs4161b)", pullAll4161, []string{"00001"}},
		{"EXPLAIN MATCH (n) RETURN n", pullAll4161, []string{"00001"}},
		{cross + " RETURN count(*)", pullAll4161, []string{"00000", "03N90"}},
		{cross + " RETURN count(*)", &proto.Discard{N: -1, QID: -1}, []string{"00000", "03N90"}},
		{cross + " WHERE a.k > 9 RETURN a", pullAll4161, []string{"02000", "03N90"}},
		{crossWrite, pullAll4161, []string{"00001", "03N90"}},
	} {
		for _, tx := range []bool{false, true} {
			if tx {
				c.begin(t)
			}
			_, meta, f := c.ask(t, tc.q, extras{}, tc.end)
			if f != nil {
				t.Fatalf("%s: %s", tc.q, f.Message)
			}
			if tx {
				c.rollback(t)
			}
			if got := codes4161(t, meta); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("%s (%T, tx %t): statuses %v, want %v", tc.q, tc.end, tx, got, tc.want)
			}
			if _, old := meta["notifications"]; old {
				t.Errorf("%s: `notifications` at Bolt 5.6", tc.q)
			}
		}
	}

	// Two streams of one transaction each keep their own result.
	c.begin(t)
	c.run(t, "UNWIND range(1, 5) AS x RETURN x", nil)
	c.sendRequest(t, &proto.Pull{N: 2, QID: 0})
	for range 2 {
		c.recvResponse(t)
	}
	c.recvSuccess(t)
	c.run(t, "MATCH (n:Nope4161) RETURN n", nil)
	c.sendRequest(t, &proto.Pull{N: -1, QID: 1})
	if got := codes4161(t, c.recvSuccess(t).Metadata); !reflect.DeepEqual(got, []string{"02000"}) {
		t.Errorf("the second stream: %v, want 02000", got)
	}
	c.sendRequest(t, &proto.Discard{N: -1, QID: 0})
	if got := codes4161(t, c.recvSuccess(t).Metadata); !reflect.DeepEqual(got, []string{"00000"}) {
		t.Errorf("the first stream: %v, want 00000", got)
	}
	c.rollback(t)

	old := open4161(t, addr, 5, nil)
	defer old.close(t)
	for _, tx := range []bool{false, true} {
		if tx {
			old.begin(t)
		}
		_, meta, _ := old.ask(t, cross+" RETURN count(*)", extras{}, pullAll4161)
		if list, _ := meta["notifications"].([]packstream.Value); len(list) != 1 || len(list[0].(extras)) != 5 {
			t.Errorf("Bolt 5.5 (tx %t): notifications %v, want the one of a cartesian product", tx, meta["notifications"])
		}
		if _, ok := meta["statuses"]; ok {
			t.Errorf("Bolt 5.5 (tx %t): `statuses`", tx)
		}
		_, meta, _ = old.ask(t, "RETURN 1", extras{}, pullAll4161)
		if _, ok := meta["notifications"]; ok {
			t.Errorf("Bolt 5.5 (tx %t): `notifications` of a statement that has none", tx)
		}
	}
	old.rollback(t)
}

// TestNotificationFilter_4161: a client gets only the notifications it asked for in HELLO,
// BEGIN or RUN.
func TestNotificationFilter_4161(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	list := func(v ...packstream.Value) []packstream.Value { return v }
	const severity, classes, legacy = "notifications_minimum_severity", "notifications_disabled_classifications", "notifications_disabled_categories"
	off, warning, info := extras{severity: "OFF"}, extras{severity: "WARNING"}, extras{severity: "INFORMATION"}
	performance, others, none := extras{classes: list("PERFORMANCE")}, extras{classes: list("HINT", "GENERIC", "FUTURE")}, extras{classes: list()}

	for i, tc := range []struct {
		minor           uint8
		hello, stmt     extras
		information, wr bool // whether the notification of that severity arrives
	}{
		{6, nil, nil, true, true},
		{6, off, nil, false, false},
		{6, warning, nil, false, true},
		{6, info, nil, true, true},
		{6, performance, nil, false, true},
		{6, others, nil, true, false},
		{6, nil, off, false, false},
		{6, nil, performance, false, true},
		{6, performance, none, true, true},
		{6, performance, info, false, true},
		{6, off, info, true, true},
		{6, warning, others, false, false},
		{4, extras{legacy: list("PERFORMANCE")}, nil, false, true},
		{2, nil, extras{legacy: list("performance", "hint")}, false, false},
		{1, off, off, true, true}, // Bolt 5.1 has no filter
	} {
		c := open4161(t, addr, tc.minor, tc.hello)
		has := func(q string, tx bool) bool {
			extra := extras{}
			for k, v := range tc.stmt {
				extra[k] = v
			}
			if tx {
				c.sendRequest(t, &proto.Begin{Extra: extra})
				c.recvSuccess(t)
				defer c.rollback(t)
				extra = extras{}
			}
			_, meta, f := c.ask(t, q, extra, pullAll4161)
			if f != nil {
				t.Fatalf("%s: %s", q, f.Message)
			}
			if tc.minor < 6 {
				return meta["notifications"] != nil
			}
			return len(codes4161(t, meta)) > 1
		}
		for _, tx := range []bool{false, true} {
			if got := has("MATCH (a:Nf4161), (b:Nf4161) RETURN count(*)", tx); got != tc.information {
				t.Errorf("case %d (tx %t): notification of severity INFORMATION %t, want %t", i, tx, got, tc.information)
			}
			if got := has("MATCH (n:Nf4161) USING INDEX n:Nf4161(k) WHERE n.k = 1 RETURN n", tx); got != tc.wr {
				t.Errorf("case %d (tx %t): notification of severity WARNING %t, want %t", i, tx, got, tc.wr)
			}
		}
		c.close(t)
	}

	c := open4161(t, addr, 6, nil)
	defer c.close(t)
	for _, bad := range []extras{{severity: "LOUD"}, {severity: int64(1)}, {classes: "HINT"}, {classes: list(int64(1))}} {
		if _, _, f := c.ask(t, "RETURN 1", bad, pullAll4161); f == nil || f.Code != "Neo.ClientError.Request.Invalid" {
			t.Errorf("RUN with %v: %v, want Neo.ClientError.Request.Invalid", bad, f)
		}
		c.sendRequest(t, &proto.Begin{Extra: bad})
		if f, _ := c.recvResponse(t).(*proto.Failure); f == nil {
			t.Fatalf("BEGIN with %v was accepted", bad)
		}
		c.sendRequest(t, &proto.Reset{})
		c.recvSuccess(t)
		h := newBoltTestClient(t, addr)
		h.negotiateVersion(t, 5, 6)
		h.sendRequest(t, &proto.Hello{Extra: bad})
		h.recvFailure(t)
		h.close(t)
	}
}

// TestShowDefaultDatabase_4161: the statement of Driver.verifyAuthentication of the Java
// driver, in the way it is sent, names the one database.
func TestShowDefaultDatabase_4161(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{DatabaseName: "shop"})
	c := open4161(t, addr, 6, nil)
	defer c.close(t)
	for _, q := range []string{"SHOW DEFAULT DATABASE", " show  default\ndatabase ; "} {
		rows, _, f := c.ask(t, q, extras{"mode": "r", "db": "system"}, pullAll4161)
		if f != nil {
			t.Fatalf("%q: %s: %s", q, f.Code, f.Message)
		}
		if len(rows) != 1 || rows[0][0] != "shop" || rows[0][4] != addr || rows[0][8] != "online" {
			t.Errorf("%q: %v", q, rows)
		}
	}
	for _, q := range []string{"SHOW DEFAULT DATABASE YIELD name", "SHOW DATABASES", "SHOW DEFAULT"} {
		if _, _, f := c.ask(t, q, extras{}, pullAll4161); f == nil || f.Code != "Neo.ClientError.Statement.SyntaxError" {
			t.Errorf("%q: %v, want a syntax error", q, f)
		}
	}
}

// TestRouteNamesTheDatabase_4161: the routing table names the database that the ROUTE asked for, as a map
// or as a string, and otherwise that of the server. The Python driver looks a table up by that name.
func TestRouteNamesTheDatabase_4161(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{DatabaseName: "shop"})
	c := open4161(t, addr, 6, nil)
	defer c.close(t)
	for _, tc := range []struct {
		db   packstream.Value
		want string
	}{
		{nil, "shop"},
		{map[string]packstream.Value{}, "shop"},
		{map[string]packstream.Value{"db": nil}, "shop"},
		{map[string]packstream.Value{"db": "neo4j"}, "neo4j"},
		{"neo4j", "neo4j"},
	} {
		c.sendRequest(t, &proto.Route{Routing: map[string]packstream.Value{"address": addr}, DB: tc.db})
		rt, _ := c.recvSuccess(t).Metadata["rt"].(map[string]packstream.Value)
		if rt["db"] != tc.want {
			t.Errorf("ROUTE for %v: db %v, want %s", tc.db, rt["db"], tc.want)
		}
	}
}
