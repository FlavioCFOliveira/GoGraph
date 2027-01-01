package server_test

// tx_streams_3716_test.go — several result streams in one explicit transaction
// (rmp #3716, ruling rmp #3709 DECISION 6625 and FINDING 6633).
//
//   - bolt/server-state.adoc §TX_STREAMING: RUN goes "to TX_STREAMING", with
//     SUCCESS {"qid": id}; bolt/message.adoc §"Explicit Transaction" shows two
//     streams open at once, pulled by qid.
//   - Neo4j (TransactionImpl#run): qids 0, 1, 2 … per transaction; PULL or
//     DISCARD with qid -1 names the latest statement; a qid naming no open
//     statement draws FAILURE and FAILED; an autocommit RUN SUCCESS has no qid.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// runQID3716 sends RUN and returns the qid of its SUCCESS, failing the test
// when the SUCCESS carries none.
func runQID3716(t *testing.T, c *boltTestClient, query string) int64 {
	t.Helper()
	s := c.run(t, query, nil)
	qid, ok := s.Metadata["qid"].(int64)
	if !ok {
		t.Fatalf("RUN %q: SUCCESS %v has no integer qid", query, s.Metadata)
	}
	return qid
}

// fetch3716 sends PULL or DISCARD {n, qid} and returns the first column of the
// records and the terminal SUCCESS metadata, failing on any other summary.
func fetch3716(t *testing.T, c *boltTestClient, msg any) ([]int64, map[string]packstream.Value) {
	t.Helper()
	c.sendRequest(t, msg)
	var rows []int64
	for {
		switch m := c.recvResponse(t).(type) {
		case *proto.Record:
			rows = append(rows, m.Data[0].(int64))
		case *proto.Success:
			return rows, m.Metadata
		case *proto.Failure:
			t.Fatalf("%T %+v: FAILURE %s %s", msg, msg, m.Code, m.Message)
		default:
			t.Fatalf("%T %+v: unexpected %T", msg, msg, m)
		}
	}
}

// expectRows asserts the rows and has_more of one PULL or DISCARD.
func expectRows(t *testing.T, step string, rows []int64, meta map[string]packstream.Value, want []int64, hasMore bool) {
	t.Helper()
	if len(rows) != len(want) {
		t.Fatalf("%s: rows %v, want %v", step, rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Fatalf("%s: rows %v, want %v", step, rows, want)
		}
	}
	if meta["has_more"] != hasMore {
		t.Fatalf("%s: has_more %v, want %v", step, meta["has_more"], hasMore)
	}
}

const (
	queryA3716 = "UNWIND [1, 2, 3] AS x RETURN x"
	queryB3716 = "UNWIND [10, 20, 30] AS x RETURN x"
	queryC3716 = "UNWIND [100] AS x RETURN x"
)

// TestTxStreams_QIDsPerTransaction checks the qid numbering: absent in an
// autocommit RUN SUCCESS, 0, 1, 2 for the RUNs of one transaction — the second
// and third sent in TX_STREAMING — and back to 0 in the next transaction.
func TestTxStreams_QIDsPerTransaction(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)

	if s := c.run(t, queryA3716, nil); s.Metadata["qid"] != nil {
		t.Fatalf("autocommit RUN SUCCESS %v carries a qid; want none", s.Metadata)
	}
	c.pullAll(t)

	c.begin(t)
	for want, q := range []string{queryA3716, queryB3716, queryC3716} {
		if got := runQID3716(t, c, q); got != int64(want) {
			t.Fatalf("RUN %d of the transaction: qid %d, want %d", want, got, want)
		}
	}
	for qid := int64(2); qid >= 0; qid-- {
		fetch3716(t, c, &proto.Pull{N: -1, QID: qid})
	}
	c.commit(t)

	c.begin(t)
	if got := runQID3716(t, c, queryA3716); got != 0 {
		t.Fatalf("first RUN of the next transaction: qid %d, want 0", got)
	}
	fetch3716(t, c, &proto.Pull{N: -1, QID: -1})
	c.rollback(t)
}

// TestTxStreams_PullLatestAndByQID checks that qid -1 names the latest stream
// and an explicit qid the stream it was assigned to.
func TestTxStreams_PullLatestAndByQID(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.begin(t)
	runQID3716(t, c, queryA3716)
	runQID3716(t, c, queryB3716)
	rows, meta := fetch3716(t, c, &proto.Pull{N: -1, QID: -1})
	expectRows(t, "PULL qid -1", rows, meta, []int64{10, 20, 30}, false)
	rows, meta = fetch3716(t, c, &proto.Pull{N: -1, QID: 0})
	expectRows(t, "PULL qid 0", rows, meta, []int64{1, 2, 3}, false)
	c.commit(t)
}

// TestTxStreams_InterleavedPulls alternates partial PULLs and a DISCARD
// between two open streams: each stream resumes where it stopped, its
// read-ahead row included.
func TestTxStreams_InterleavedPulls(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.begin(t)
	runQID3716(t, c, queryA3716)
	runQID3716(t, c, queryB3716)
	for _, st := range []struct {
		step    string
		msg     any
		want    []int64
		hasMore bool
	}{
		{"PULL {1, qid 0}", &proto.Pull{N: 1, QID: 0}, []int64{1}, true},
		{"PULL {1, qid 1}", &proto.Pull{N: 1, QID: 1}, []int64{10}, true},
		{"PULL {1, qid 0}", &proto.Pull{N: 1, QID: 0}, []int64{2}, true},
		{"DISCARD {1, qid 1}", &proto.Discard{N: 1, QID: 1}, nil, true},
		{"PULL {all, qid -1}", &proto.Pull{N: -1, QID: -1}, []int64{30}, false},
		{"PULL {all, qid 0}", &proto.Pull{N: -1, QID: 0}, []int64{3}, false},
	} {
		rows, meta := fetch3716(t, c, st.msg)
		expectRows(t, st.step, rows, meta, st.want, st.hasMore)
	}
	c.commit(t)
}

// TestTxStreams_UnknownQIDFails names a qid that was never assigned, and qids
// whose stream is finished (explicitly and as -1): each answers FAILURE
// Neo.ClientError.Request.Invalid and FAILED — a RUN is IGNORED, the
// connection stays open — and RESET recovers it.
func TestTxStreams_UnknownQIDFails(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, tc := range []struct {
		name    string
		finish  bool // pull stream 1 to the end first
		pullQID int64
	}{
		{"never assigned", false, 7},
		{"finished stream", true, 1},
		{"latest finished, qid -1", true, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openReady(t, addr, 5, 4)
			defer c.close(t)
			c.begin(t)
			runQID3716(t, c, queryA3716)
			runQID3716(t, c, queryB3716)
			if tc.finish {
				fetch3716(t, c, &proto.Pull{N: -1, QID: 1})
			}
			c.sendRequest(t, &proto.Pull{N: -1, QID: tc.pullQID})
			if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
				t.Fatalf("PULL qid %d: FAILURE code %q, want Neo.ClientError.Request.Invalid", tc.pullQID, f.Code)
			}
			c.sendRequest(t, run3717("RETURN 1", nil))
			if r, ok := c.recvResponse(t).(*proto.Ignored); !ok {
				t.Fatalf("RUN after the unknown qid: %T, want IGNORED (FAILED)", r)
			}
			c.sendRequest(t, &proto.Reset{})
			c.recvSuccess(t)
			assertReady(t, c)
		})
	}
}

// TestTxStreams_TxReadyOnlyWhenAllFinished finishes one of two streams: the
// connection stays in TX_STREAMING, so COMMIT is a protocol error.
func TestTxStreams_TxReadyOnlyWhenAllFinished(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.begin(t)
	runQID3716(t, c, queryA3716)
	runQID3716(t, c, queryB3716)
	fetch3716(t, c, &proto.Pull{N: -1, QID: 1})
	c.sendRequest(t, &proto.Commit{})
	if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
		t.Fatalf("COMMIT with stream 0 open: FAILURE code %q, want Neo.ClientError.Request.Invalid", f.Code)
	}
	assertClosed(t, c)
}

// TestTxStreams_CommitAppliesEveryStream writes in two streams of one
// transaction and commits once both are pulled: both writes are durable.
func TestTxStreams_CommitAppliesEveryStream(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.begin(t)
	runQID3716(t, c, "CREATE (:S3716) RETURN 1")
	runQID3716(t, c, "CREATE (:S3716) RETURN 2")
	fetch3716(t, c, &proto.Pull{N: -1, QID: 0})
	fetch3716(t, c, &proto.Pull{N: -1, QID: 1})
	c.commit(t)
	c.run(t, "MATCH (n:S3716) RETURN count(n) AS c", nil)
	if records, _ := c.pullAll(t); len(records) != 1 || records[0][0] != int64(2) {
		t.Fatalf("committed :S3716 nodes: %v, want [[2]]", records)
	}
}

// TestTxStreams_CursorCapApplies opens streams up to MaxInFlightPerConnection:
// the next RUN answers FAILURE Neo.ClientError.General.LimitExceeded.
func TestTxStreams_CursorCapApplies(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{MaxInFlightPerConnection: 2})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.begin(t)
	runQID3716(t, c, queryA3716)
	runQID3716(t, c, queryB3716)
	c.sendRequest(t, run3717(queryC3716, nil))
	if f := c.recvFailure(t); f.Code != "Neo.ClientError.General.LimitExceeded" {
		t.Fatalf("third RUN over a cap of 2: FAILURE code %q, want Neo.ClientError.General.LimitExceeded", f.Code)
	}
	c.sendRequest(t, &proto.Reset{})
	c.recvSuccess(t)
	assertReady(t, c)
}
