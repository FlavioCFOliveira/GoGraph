package server

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestTransactionClockOverBolt_4274: the statements between BEGIN and COMMIT share the instant of the
// transaction, in a session that reads and in one that writes, and each has an instant of its own. A
// statement without BEGIN is its own transaction (rmp #4274).
func TestTransactionClockOverBolt_4274(t *testing.T) {
	testfw.Begin(t)
	ctx := context.Background()
	send := func(s *Session, m any) []any {
		t.Helper()
		out, err := s.HandleMessage(ctx, m)
		if err != nil {
			t.Fatalf("%T: %v", m, err)
		}
		return out
	}
	ask := func(s *Session) (tx, st string) {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		send(s, &proto.Run{Query: "RETURN toString(datetime.transaction()) AS tx, toString(datetime.statement()) AS st", Extra: map[string]any{}})
		for _, m := range send(s, &proto.Pull{N: -1, QID: -1}) {
			if r, ok := m.(*proto.Record); ok {
				tx, _ = r.Data[0].(string)
				st, _ = r.Data[1].(string)
			}
		}
		if tx == "" || st == "" {
			t.Fatal("no instants")
		}
		return tx, st
	}
	for _, mode := range []string{"r", "w"} {
		s := newReadySession(t)
		send(s, &proto.Begin{Extra: map[string]any{"mode": mode}})
		tx1, st1 := ask(s)
		tx2, st2 := ask(s)
		if tx1 != tx2 || st1 == st2 || tx1 == st1 {
			t.Errorf("mode %s: transaction %s and %s, statements %s and %s", mode, tx1, tx2, st1, st2)
		}
		send(s, &proto.Commit{})
		if tx, st := ask(s); tx != st || tx == tx1 {
			t.Errorf("mode %s: an autocommit statement has the transaction %s and the statement %s", mode, tx, st)
		}
	}
}
