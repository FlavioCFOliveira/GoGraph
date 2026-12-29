package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/db"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// open4147 is a session behind the RUN of a write that returns rows rows and is committed.
func open4147(t *testing.T, ctx context.Context, query string) *Session { //nolint:revive // the test first, as everywhere
	t.Helper()
	s := newSession(newTestEngine(t), NoAuthHandler{}, "")
	t.Cleanup(s.Close)
	for _, m := range []any{helloMsg(), &proto.Run{Query: query}} {
		if resp, err := s.HandleMessage(ctx, m); err != nil || len(resp) != 1 {
			t.Fatalf("%T: %v, %v", m, resp, err)
		} else if f, bad := resp[0].(*proto.Failure); bad {
			t.Fatalf("%T: %+v", m, f)
		}
	}
	return s
}

// told4147 checks a failure behind the commit: no driver repeats it, and it says what is stored.
func told4147(t *testing.T, what string, f *proto.Failure) {
	t.Helper()
	if neo4j.IsRetryable(&db.Neo4jError{Code: f.Code, Msg: f.Message}) || strings.Contains(f.Code, "TransientError") {
		t.Errorf("%s: a driver repeats %s", what, f.Code)
	}
	if !strings.Contains(f.Message, "is committed, do not repeat it") {
		t.Errorf("%s: the message does not say that the write is stored: %q", what, f.Message)
	}
}

// TestStoredWriteIsServed_4147: the request for the result of a committed write is served when its
// context has ended, with every row and with the counters.
func TestStoredWriteIsServed_4147(t *testing.T) {
	testfw.Begin(t)
	const query = "UNWIND range(1, 5) AS i CREATE (n:S {i: i}) RETURN i"
	for _, m := range []any{&proto.Pull{N: -1, QID: -1}, &proto.Discard{N: -1, QID: -1}, &proto.Pull{N: 2, QID: -1}} {
		ctx, cancel := context.WithCancel(t.Context())
		s := open4147(t, ctx, query)
		cancel()
		rows := 0
		for more := true; more; {
			resp, err := s.HandleMessage(ctx, m)
			if err != nil {
				t.Fatal(err)
			}
			end, ok := resp[len(resp)-1].(*proto.Success)
			if !ok {
				t.Fatalf("%+v: %+v, want SUCCESS", m, resp[len(resp)-1])
			}
			rows += len(resp) - 1
			if more = end.Metadata["has_more"] == true; !more {
				stats, _ := end.Metadata["stats"].(map[string]packstream.Value)
				if stats["nodes-created"] != int64(5) || end.Metadata["bookmark"] == nil {
					t.Errorf("%+v: the metadata %v lack the counters or the bookmark", m, end.Metadata)
				}
			}
		}
		if _, pull := m.(*proto.Pull); pull && rows != 5 {
			t.Errorf("%+v: %d rows, want 5", m, rows)
		}
		// What comes behind it has not been done, and says so.
		resp, _ := s.HandleMessage(ctx, &proto.Run{Query: "CREATE (:Never)"})
		if f, ok := resp[0].(*proto.Failure); !ok || f.Code != codeRequestInterrupted {
			t.Errorf("a RUN after it: %+v", resp[0])
		}
		if n := countNodes4147(t, s.eng, "Never"); n != 0 {
			t.Errorf("%d nodes of a RUN that was refused", n)
		}
	}
	// A result that is read, and one of a transaction, end with their context as before.
	ctx, cancel := context.WithCancel(t.Context())
	s := open4147(t, ctx, "UNWIND range(1, 5) AS i RETURN i")
	cancel()
	resp, _ := s.HandleMessage(ctx, &proto.Pull{N: -1, QID: -1})
	if f, ok := resp[0].(*proto.Failure); !ok || f.Code != codeRequestInterrupted {
		t.Errorf("PULL of a read: %+v", resp[0])
	}
}

func countNodes4147(t *testing.T, e *cypher.Engine, label string) (n int) {
	t.Helper()
	res, err := e.Run(t.Context(), "MATCH (n:"+label+") RETURN n", nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
		n++
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestFailureBehindTheCommit_4147: every way in which a request can fail while the result of a
// committed write is open says that the write is stored, with a code that no driver repeats.
func TestFailureBehindTheCommit_4147(t *testing.T) {
	testfw.Begin(t)
	const query = "UNWIND range(1, 5) AS i CREATE (n:S {i: i}) RETURN i"
	send := func(m any) func(*Session) []any {
		return func(s *Session) []any {
			resp, err := s.HandleMessage(t.Context(), m)
			if err != nil {
				t.Error(err)
			}
			return resp
		}
	}
	for name, do := range map[string]func(s *Session) []any{
		"no memory for the request": func(s *Session) []any {
			return []any{s.refuse(&proto.Failure{Code: codeInboundMemory, Message: inboundMemoryMessage})}
		},
		"an unknown qid":     send(&proto.Pull{N: -1, QID: 7}),
		"RUN before its end": send(&proto.Run{Query: "RETURN 1"}),
		"LOGOFF":             send(&proto.Logoff{}),
		"LOGOFF before a RESET": func(s *Session) []any {
			s.interrupt.pending.Add(1)
			return send(&proto.Logoff{})(s)
		},
		"RESET while the rows are sent": func(s *Session) []any {
			ctx, cancel := context.WithCancel(t.Context())
			s.setRecordSink(func(*proto.Record) error {
				if s.interrupt.pending.CompareAndSwap(0, 1) {
					cancel()
				}
				return nil
			})
			resp, err := s.HandleMessage(ctx, &proto.Pull{N: -1, QID: -1})
			if err != nil {
				t.Error(err)
			}
			return resp
		},
		"a row that cannot be encoded": func(s *Session) []any {
			s.setRecordSink(func(r *proto.Record) error { return &encodeError{msg: r, err: packstream.ErrNestingTooDeep} })
			return send(&proto.Pull{N: -1, QID: -1})(s)
		},
		"counters that cannot be encoded": func(s *Session) []any {
			send(&proto.Pull{N: -1, QID: -1})(s)
			return []any{s.unencodable(errors.New("internal"))}
		},
		"a storage error behind it": func(s *Session) []any { return s.streamFailure(store.ErrStoreUnavailable) },
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			s := open4147(t, t.Context(), query)
			resp := do(s)
			f, ok := resp[len(resp)-1].(*proto.Failure)
			if !ok {
				t.Fatalf("%+v, want FAILURE", resp)
			}
			told4147(t, name, f)
			if n := countNodes4147(t, s.eng, "S"); n != 5 {
				t.Errorf("%d nodes, want 5", n)
			}
			// It holds for that statement alone.
			s.interrupt.pending.Store(0)
			if s.state == StateFailed {
				for _, m := range []any{&proto.Reset{}, &proto.Run{Query: "RETURN 1 AS x"}} {
					if _, err := s.HandleMessage(t.Context(), m); err != nil {
						t.Fatal(err)
					}
				}
				if resp := send(&proto.Pull{N: -1, QID: 7})(s); strings.Contains(resp[0].(*proto.Failure).Message, "committed") {
					t.Errorf("a read answers %+v", resp[0])
				}
			}
		})
	}
}

// TestFailureOfTheCommit_4147: the errors of the engine that leave writes behind, or may, have codes
// that no driver repeats and a text that says so, also while a RESET is pending.
func TestFailureOfTheCommit_4147(t *testing.T) {
	testfw.Begin(t)
	s := newSession(newTestEngine(t), NoAuthHandler{}, "")
	defer s.Close()
	for _, tc := range []struct {
		err  error
		says string
		code string
	}{
		{fmt.Errorf("cypher: %w: %w", cypher.ErrCommitted, cypher.ErrInternalPanic), "is committed; do not repeat it", codeStored},
		{fmt.Errorf("%w: %w", cypher.ErrCommitted, context.Canceled), "is committed; do not repeat it", codeStored},
		{fmt.Errorf("%w: %w", cypher.ErrCommitUnknown, store.ErrStoreUnavailable), "it is not known whether", "Neo.DatabaseError.Transaction.TransactionCommitFailed"},
		{&cypher.InTransactionsError{Batch: 3, CommittedBatches: 2, Err: context.Canceled}, "2 earlier batch(es) remain committed", codeStored},
		{&cypher.InTransactionsError{Batch: 3, CommittedBatches: 2, Err: mvcc.ErrSerializationConflict}, "2 earlier batch(es) remain committed", codeStored},
		{&cypher.InTransactionsError{Batch: 1, Err: fmt.Errorf("%w: %w", cypher.ErrCommitUnknown, store.ErrStoreUnavailable)}, "not known whether it is committed", codeStored},
	} {
		for _, pending := range []int32{0, 1} {
			s.interrupt.pending.Store(pending)
			f := s.errFailure(tc.err)
			if f.Code != tc.code || neo4j.IsRetryable(&db.Neo4jError{Code: f.Code}) || !strings.Contains(f.Message, tc.says) {
				t.Errorf("%v, %d RESET pending: %s %q, want %s and %q", tc.err, pending, f.Code, f.Message, tc.code, tc.says)
			}
			if clientCanCause(tc.err) && !errors.Is(tc.err, context.Canceled) && !errors.Is(tc.err, mvcc.ErrSerializationConflict) {
				t.Errorf("%v shares the limit of the log for client faults", tc.err)
			}
		}
	}
}
