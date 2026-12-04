package server_test

// e2e_in_transactions_test.go — CALL { … } IN TRANSACTIONS over Bolt (rmp #3201):
// an autocommit RUN commits its batches, a RUN inside BEGIN is refused with
// Neo.ClientError.Transaction.ForbiddenDueToTransactionType, and a failed batch
// is reported as Neo.DatabaseError.Statement.ExecutionFailed — never as a
// transient error a driver would retry — with the earlier batches committed.

import (
	"context"
	"errors"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

func TestE2E_InTransactions(t *testing.T) {
	ctx := context.Background()
	driver, _ := newDriverForTest(t)
	session := driver.NewSession(ctx, neo4j.SessionConfig{})
	defer session.Close(ctx)

	// Autocommit: five rows in batches of two.
	res, err := session.Run(ctx,
		"UNWIND range(1, 5) AS i CALL { WITH i CREATE (:ITx {i: i}) } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c", nil)
	if err != nil {
		t.Fatalf("autocommit RUN: %v", err)
	}
	rows := collectRows(ctx, t, res)
	if len(rows) != 1 || rows[0]["c"] != int64(5) {
		t.Fatalf("autocommit rows = %v, want c = 5", rows)
	}
	if got := runRead(ctx, t, session, "MATCH (n:ITx) RETURN count(n) AS c", nil); got[0]["c"] != int64(5) {
		t.Fatalf("committed :ITx nodes = %v, want 5", got)
	}

	// Concluding with the CALL: no row, the batches committed.
	res, err = session.Run(ctx, "UNWIND range(1, 3) AS i CALL { WITH i CREATE (:ITxEnd) } IN TRANSACTIONS OF 2 ROWS", nil)
	if err != nil {
		t.Fatalf("concluding RUN: %v", err)
	}
	if rows := collectRows(ctx, t, res); len(rows) != 0 {
		t.Fatalf("concluding statement returned %v, want no row", rows)
	}
	if got := runRead(ctx, t, session, "MATCH (n:ITxEnd) RETURN count(n) AS c", nil); got[0]["c"] != int64(3) {
		t.Fatalf("committed :ITxEnd nodes = %v, want 3", got)
	}

	// Inside BEGIN: refused.
	tx, err := session.BeginTransaction(ctx)
	if err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	_, err = tx.Run(ctx, "UNWIND [1] AS i CALL { WITH i CREATE (:ITxNo) } IN TRANSACTIONS RETURN count(*) AS c", nil)
	if err == nil {
		res, cerr := tx.Run(ctx, "RETURN 1", nil)
		if cerr == nil {
			_, err = res.Consume(ctx)
		} else {
			err = cerr
		}
	}
	assertNeo4jCode(t, err, "Neo.ClientError.Transaction.ForbiddenDueToTransactionType")
	_ = tx.Close(ctx)

	// A failed batch: rows 3 and 4 form batch 2, and row 3 divides by zero.
	res, err = session.Run(ctx,
		"UNWIND range(1, 6) AS i CALL { WITH i CREATE (:ITxF) WITH i RETURN 1 / (i - 3) AS x } IN TRANSACTIONS OF 2 ROWS RETURN count(*) AS c", nil)
	if err == nil {
		_, err = res.Consume(ctx)
	}
	assertNeo4jCode(t, err, "Neo.DatabaseError.Statement.ExecutionFailed")
	if got := runRead(ctx, t, session, "MATCH (n:ITxF) RETURN count(n) AS c", nil); got[0]["c"] != int64(2) {
		t.Fatalf("committed :ITxF nodes = %v, want the 2 of batch 1", got)
	}
}

// assertNeo4jCode fails unless err is a Neo4jError carrying code.
func assertNeo4jCode(t *testing.T, err error, code string) {
	t.Helper()
	var ne *neo4j.Neo4jError
	if !errors.As(err, &ne) {
		t.Fatalf("err = %v, want a Neo4jError with code %s", err, code)
	}
	if ne.Code != code {
		t.Fatalf("code = %s (%s), want %s", ne.Code, ne.Msg, code)
	}
}
