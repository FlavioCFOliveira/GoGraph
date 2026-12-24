package server_test

import (
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestDriver_ProfileReadsItsTransaction_4047: a driver that profiles a read inside its
// transaction gets the rows of the transaction, with the profile in the summary.
func TestDriver_ProfileReadsItsTransaction_4047(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	sess := newNamedDriverForTest(t, "neo4j").NewSession(ctx, neo4j.SessionConfig{})
	defer func() { _ = sess.Close(ctx) }()
	tx, err := sess.BeginTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Run(ctx, "CREATE (:P {name: 'new'})", nil); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "PROFILE "} {
		res, err := tx.Run(ctx, prefix+"MATCH (n:P {name: 'new'}) RETURN n.name AS a", nil)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := res.Collect(ctx)
		if err != nil || len(rows) != 1 {
			t.Errorf("%qMATCH in the transaction: %d rows, %v, want the node it created", prefix, len(rows), err)
		}
		sum, err := res.Consume(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if (sum.Profile() != nil) != (prefix != "") {
			t.Errorf("%q: profile in the summary = %v", prefix, sum.Profile() != nil)
		}
	}
}
