package server_test

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The tests of this file are of the hand-over of a connection between its message loop and its
// reader goroutine (rmp #4189): that a request needs none, and that what the reader is there
// for still works on a connection whose loop reads for itself.

// goroutineID returns the number of the calling goroutine.
func goroutineID() int64 {
	var b [64]byte
	id, _ := strconv.ParseInt(strings.Fields(string(b[:runtime.Stack(b[:], false)]))[1], 10, 64)
	return id
}

func init() {
	funcs.DefaultRegistry.Register("goroutine4189", func([]expr.Value) (expr.Value, error) {
		return expr.IntegerValue(goroutineID()), nil
	})
}

// quiet runs enough statements that the loop reads the connection for itself.
func quiet(t *testing.T, c *boltTestClient) {
	t.Helper()
	for i := range 5 {
		c.run(t, "RETURN $i AS i", map[string]any{"i": int64(i)})
		if records, _ := c.pullAll(t); len(records) != 1 || records[0][0] != packstream.Value(int64(i)) {
			t.Fatalf("statement %d: %v", i, records)
		}
	}
}

// together sends msgs in one write.
func (c *boltTestClient) together(t *testing.T, msgs ...any) {
	t.Helper()
	c.cw.SetAutoFlush(false)
	defer c.cw.SetAutoFlush(true)
	for _, m := range msgs {
		c.sendRequest(t, m)
	}
	if err := c.cw.Flush(); err != nil {
		t.Fatal(err)
	}
}

// TestHandover_NoneForARequest: the goroutine that runs a statement has read its messages. In a
// transaction it has not, because it must hear more than the client then. Not parallel: the
// hook is of the process.
//
// A message that lasts for watchAfter may pass the turn to the reader, and on a busy machine any
// message can: its goroutine waits for a processor (rmp #4213). The client waits for the whole of
// each message, so it sees every such request take that long. The reader may read then, for as
// many messages as readTurn says, and at no other time.
func TestHandover_NoneForARequest(t *testing.T) {
	testfw.Begin(t)
	var mu sync.Mutex
	var readers []int64
	// Cleared after the server of the test has ended, since its reader looks at the hook.
	t.Cleanup(server.SetReaderPanicHookForTest(func() {
		mu.Lock()
		defer mu.Unlock()
		readers = append(readers, goroutineID())
	}))
	c := openReady(t, startTestServer(t, server.Options{}), 5, 4)
	defer c.close(t)
	// run returns how many of the reads since the last call the goroutine of the statement made,
	// how many another one, and whether a message of the request can have lost the turn. The read
	// of the next RUN can begin before the count is taken, and is then in the next one.
	run := func() (own, others int, slow bool) {
		start := time.Now()
		c.together(t, run3717("RETURN goroutine4189() AS g", nil), &proto.Pull{N: -1, QID: -1})
		c.recvSuccess(t)
		records, _ := c.recvRecords(t)
		slow = time.Since(start) >= server.WatchAfterForTest
		mu.Lock()
		defer mu.Unlock()
		for _, id := range readers {
			if records[0][0] == packstream.Value(id) {
				own++
			} else {
				others++
			}
		}
		readers = readers[:0]
		return own, others, slow
	}
	// A request is two messages. The reader hands the turn over with the first message of the
	// request after those it has to deliver.
	const afterSlow, afterLogin = server.LongMessagesForTest/2 + 1, server.CalmMessagesForTest/2 + 1
	const requests = 40
	mayRead := afterLogin // for how many more requests the reader may read
	for _, after := range []string{"the login", "a statement that the reader took over"} {
		for served, sent := 0, 1; served < requests; sent++ {
			own, others, slow := run()
			if others > 0 && mayRead == 0 && !slow {
				t.Fatalf("after %s: the reader made %d reads of request %d, and no message was slow", after, others, sent)
			}
			mayRead = max(mayRead-1, 0)
			if slow {
				mayRead = afterSlow
			}
			if own > 0 {
				served++
			}
			// The loop reads again after each time the reader did, unless the message that comes
			// with the turn is slow as well. So it reads far more often than this.
			if sent == 100*afterSlow {
				t.Fatalf("after %s: the loop read messages of %d requests of %d", after, served, sent)
			}
		}
		c.run(t, "UNWIND range(1, 5) AS i RETURN max(boltslow3718(i)) AS slow", nil)
		c.pullAll(t)
		mayRead = afterSlow
	}
	c.begin(t)
	run()
	own, _, _ := run()
	more, _, _ := run()
	if own += more; own != 0 {
		t.Errorf("in a transaction the loop read %d messages itself, and heard nobody else", own)
	}
	c.rollback(t)
}

// TestHandover_ResetInterrupts: a RESET stops a statement that the loop has read itself.
func TestHandover_ResetInterrupts(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{ConnTimeout: 30 * time.Second})
	for range 3 {
		c := openReady(t, addr, 5, 4) // the loop reads after a few quiet messages of a new one
		quiet(t, c)
		startSlow3718(t, c)
		c.sendRequest(t, &proto.Reset{})
		expectInterrupted(t, c)
		c.recvSuccess(t)
		expectStopped(t, c)
		c.close(t)
	}
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	// In one write with what is in front of it: nothing of that runs, and what is behind it does.
	quiet(t, c)
	resetSlowCount.Store(0)
	slow, pull := run3717(slowCreate3718, nil), &proto.Pull{N: -1, QID: -1}
	c.together(t, slow, pull, &proto.Reset{}, slow, &proto.Reset{}, run3717("RETURN 9 AS n", nil), pull)
	for i, ignored := range []bool{true, true, false, true, false} {
		if _, ok := c.recvResponse(t).(*proto.Ignored); ok != ignored {
			t.Fatalf("reply %d: IGNORED is %t, want %t", i, ok, ignored)
		}
	}
	c.recvSuccess(t)
	if records, _ := c.recvRecords(t); len(records) != 1 || records[0][0] != packstream.Value(int64(9)) {
		t.Fatalf("the statement behind the RESETs: %v", records)
	}
	if n := resetSlowCount.Load(); n != 0 {
		t.Fatalf("a statement in front of a RESET that came with it ran: %d calls", n)
	}
	assertReady(t, c)
}

// TestHandover_ClosedClient: a client that goes away ends its statement, and one that is idle
// its connection.
func TestHandover_ClosedClient(t *testing.T) {
	testfw.Begin(t)
	w := startWatchedServer(t, nil, 4)
	idle := openReady(t, w.addr, 5, 4)
	quiet(t, idle)
	_ = idle.conn.Close()
	busy := openReady(t, w.addr, 5, 4)
	quiet(t, busy)
	startSlow3718(t, busy)
	_ = busy.conn.Close()
	w.awaitClosed(t, "client", 2)
	n := resetSlowCount.Load()
	time.Sleep(50 * time.Millisecond)
	if d := resetSlowCount.Load() - n; d > 2 {
		t.Fatalf("the statement of the closed client made %d more calls", d)
	}
}

// TestHandover_Shutdown: the end of the server ends a loop that waits for its client, also in
// the middle of a message, and with and without a bound on idleness.
func TestHandover_Shutdown(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for _, idle := range []time.Duration{0, time.Hour} {
		ctx, cancel := context.WithCancel(t.Context())
		srv, err := server.NewServer(newEngine(t), server.Options{
			Auth: server.NoAuthHandler{}, ConnTimeout: idle, Logger: slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		go func() { served <- srv.Serve(ctx, ln) }()
		clients := make([]*boltTestClient, 6)
		for i := range clients {
			clients[i] = openReady(t, ln.Addr().String(), 5, 4)
			quiet(t, clients[i])
			if i%2 == 1 { // a header, and a part of what it announces
				if _, err := clients[i].conn.Write([]byte{0, 9, 0xB3, proto.TagRun}[:1+r.IntN(4)]); err != nil {
					t.Fatal(err)
				}
			}
		}
		time.Sleep(time.Duration(r.IntN(5)) * time.Millisecond)
		start := time.Now()
		cancel()
		select {
		case err := <-served:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("idle bound %v: the server did not end", idle)
		}
		for _, c := range clients {
			assertClosed(t, c)
			_ = c.conn.Close()
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("idle bound %v: the end took %v", idle, d)
		}
	}
}

// TestHandover_TransactionBounds: with a transaction open the loop hears its timer and the
// operator, also while the client sends a message byte by byte.
func TestHandover_TransactionBounds(t *testing.T) {
	testfw.Begin(t)
	for name, opts := range map[string]server.Options{
		"timeout":  {DefaultTxTimeout: 150 * time.Millisecond, ConnTimeout: 30 * time.Second},
		"operator": {ConnTimeout: 30 * time.Second},
	} {
		srv, addr := startTestServerHandle(t, opts)
		c := openReady(t, addr, 5, 4)
		quiet(t, c)
		c.begin(t)
		open := waitForTransactions(t, srv, 1)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := c.conn.Write([]byte{0x10, 0}); err != nil {
				return
			}
			for {
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
					if _, err := c.conn.Write([]byte{0xB3}); err != nil {
						return
					}
				}
			}
		})
		if name == "operator" {
			if err := srv.TerminateTransaction(open[0].ID); err != nil {
				t.Error(err)
			}
		}
		waitForTransactions(t, srv, 0)
		close(stop)
		wg.Wait()
		_ = c.conn.Close()
	}
}

// TestHandover_AnyMixture sends random runs of messages, some in one write, some slow enough for
// the reader to take over, inside and outside transactions, on several connections: the replies
// come in order, each with the value of its own request.
func TestHandover_AnyMixture(t *testing.T) {
	env := testfw.Begin(t)
	addr := startTestServer(t, server.Options{ConnTimeout: 30 * time.Second})
	seeds := make([]uint64, 4)
	for i := range seeds {
		seeds[i] = env.Rand().Uint64()
	}
	t.Run("clients", func(t *testing.T) {
		for i, seed := range seeds {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a test
				v := testfw.Pick(r, proto.SupportedVersions)
				c := openReady(t, addr, v.Major, v.Minor)
				defer c.close(t)
				_ = c.conn.SetDeadline(time.Now().Add(60 * time.Second))
				tx := false
				for range 150 {
					mixture(t, c, r, &tx)
				}
			})
		}
	})
}

// mixture sends one to four units of work, and checks their replies.
func mixture(t *testing.T, c *boltTestClient, r *rand.Rand, tx *bool) {
	t.Helper()
	var msgs []any
	var checks []func()
	success := func() { c.recvSuccess(t) }
	for range 1 + r.IntN(4) {
		switch k := r.IntN(12); {
		case k == 0 && !*tx:
			msgs, checks, *tx = append(msgs, &proto.Begin{Extra: map[string]packstream.Value{}}), append(checks, success), true
		case k <= 2 && *tx:
			end := any(&proto.Commit{})
			if k == 1 {
				end = &proto.Rollback{}
			}
			msgs, checks, *tx = append(msgs, end), append(checks, success), false
		default:
			v := r.Int64()
			q := "RETURN $v AS v"
			if k == 3 {
				q = "UNWIND range(1, 3) AS i WITH max(boltslow3718(i)) AS slow RETURN $v AS v"
			}
			msgs = append(msgs, &proto.Run{Query: q, Parameters: map[string]packstream.Value{"v": v}, Extra: map[string]packstream.Value{}}, &proto.Pull{N: -1, QID: -1})
			checks = append(checks, success, func() {
				if records, _ := c.recvRecords(t); len(records) != 1 || records[0][0] != packstream.Value(v) {
					t.Fatalf("%q: %v, want %d", q, records, v)
				}
			})
		}
	}
	if r.IntN(3) == 0 {
		for _, m := range msgs {
			c.sendRequest(t, m)
		}
	} else {
		c.together(t, msgs...)
	}
	for _, check := range checks {
		check()
	}
}

// recvRecords reads RECORDs up to the SUCCESS that ends them.
func (c *boltTestClient) recvRecords(t *testing.T) (records [][]packstream.Value, end *proto.Success) {
	t.Helper()
	for {
		switch m := c.recvResponse(t).(type) {
		case *proto.Record:
			records = append(records, m.Data)
		case *proto.Success:
			return records, m
		default:
			t.Fatalf("%T among the records: %+v", m, m)
		}
	}
}

// TestResetBehindLogoffWaitsForTheLogin_4189: a client that changes its user and resets sends
// LOGOFF, LOGON and RESET together. The RESET does not jump ahead of the LOGOFF, which would
// refuse it and end the connection.
func TestResetBehindLogoffWaitsForTheLogin_4189(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for range 5 {
		c := open51(t, addr)
		quiet(t, c)
		c.together(t, &proto.Logoff{}, &proto.Logon{Auth: map[string]packstream.Value{
			"scheme": "none", "principal": "bob", "credentials": "",
		}}, &proto.Reset{})
		for _, what := range []string{"LOGOFF", "LOGON", "RESET"} {
			if r, ok := c.recvResponse(t).(*proto.Success); !ok {
				t.Fatalf("%s: %+v, want SUCCESS", what, r)
			}
		}
		quiet(t, c)
		_ = c.conn.Close()
	}
}
