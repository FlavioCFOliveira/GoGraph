package cypher_test

// intx_leading_call_test.go — a leading CALL { … } IN TRANSACTIONS that returns nothing
// leaves the next clause a row without columns (rmp #4032).
//
// Layer: short.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestClauseAfterALeadingCallInTransactions(t *testing.T) {
	testfw.Begin(t).Parallel()
	const call = "CALL { CREATE (:X {i: 4}) } IN TRANSACTIONS "
	for _, tc := range []struct{ query, want string }{
		{call + "UNWIND [7, 8] AS x RETURN x", "7, 8"},
		{call + "UNWIND [7] AS x MATCH (n:X) RETURN x, n.i, labels(n) AS l", "7 4 [X]"},
		{call + "MATCH (n:X) RETURN n.i, labels(n) AS l", "4 [X]"},
		{call + "MATCH (n:X) RETURN count(n) AS c", "1"},
		{call + "OPTIONAL MATCH (n:None) RETURN n", "null"},
		{call + "CALL { MATCH (n:X) RETURN count(n) AS c } RETURN c", "1"},
		{call + "CALL db.labels() YIELD label RETURN label", "X"},
		{call + "WITH 5 AS y UNWIND [7] AS x RETURN y, x", "5 7"},
		{call + "RETURN 5 AS y", "5"},
		{call + "RETURN count(*) AS c", "1"},
		{call + "RETURN COUNT { (n:X) } AS s", "1"},
		{"CALL { UNWIND [1, 2, 3] AS i CREATE (:X {i: i}) } IN TRANSACTIONS OF 2 ROWS MATCH (n:X) RETURN n.i", "1, 2, 3"},
		{"CALL { CREATE (n:X) RETURN 4 AS q } IN TRANSACTIONS UNWIND [7] AS x RETURN q, x", "4 7"},
		{"UNWIND [1, 2] AS i CALL { WITH i CREATE (:X {i: i}) } IN TRANSACTIONS UNWIND [7] AS x RETURN i, x", "1 7, 2 7"},
		{"MATCH () CALL { CREATE (:X {i: 4}) } IN TRANSACTIONS UNWIND [7] AS x RETURN x", "7"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			e := cypher.NewEngine(lpgtest.StringFloat64(t))
			if strings.HasPrefix(tc.query, "MATCH ()") {
				if err := finishShape(e.RunInTx(t.Context(), "CREATE ()", nil)); err != nil {
					t.Fatal(err)
				}
			}
			got, err := yieldRows(e.RunInTx(t.Context(), tc.query, nil))
			if rows := strings.Join(got, ", "); err != nil || rows != tc.want {
				t.Errorf("%s, %v, want %s", rows, err, tc.want)
			}
		})
	}
}
