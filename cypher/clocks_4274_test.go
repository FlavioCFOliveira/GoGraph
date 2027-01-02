package cypher

// clocks_4274_test.go — what the clocks of a statement give: X() and X.statement() the instant of
// the statement, X.transaction() that of its transaction, X.realtime() the clock of the host (rmp
// #4274). The tests use nothing that the defect did not have, so they compile on the code before it.
//
// Layer: short.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// clocks4274 returns the calls that read the clock with the given suffix, without and with a zone.
func clocks4274(suffix string) []string {
	calls := make([]string, 0, 10)
	for _, base := range []string{"date", "time", "localtime", "localdatetime", "datetime"} {
		calls = append(calls, base+suffix+"()", base+suffix+"({timezone: 'Europe/Lisbon'})")
	}
	return calls
}

// row4274 returns the integers of the only row of a result.
func row4274(t *testing.T, q string, res *Result, err error) []int64 {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	var out []int64
	for res.Next() {
		for i := range res.Columns() {
			n, ok := res.ValueAt(i).(expr.IntegerValue)
			if !ok {
				t.Fatalf("%s: column %d is %v", q, i, res.ValueAt(i))
			}
			out = append(out, int64(n))
		}
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

// TestClocksStandStill_4274: every row of a statement sees one instant, in a read, in a parallel
// scan, in values that a write stores and in a cached plan that runs again, which sees a later one.
func TestClocksStandStill_4274(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{ParallelScanThreshold: 1})
	const rows = 4000
	if _, err := rows4171(t.Context(), e, fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:N {i: i})", rows)); err != nil {
		t.Fatal(err)
	}
	still := append(append(clocks4274(""), clocks4274(".statement")...), clocks4274(".transaction")...)
	still = append(still, "timestamp()")
	distinct, set := make([]string, 0, len(still)), make([]string, 0, len(still))
	for i, call := range still {
		distinct = append(distinct, fmt.Sprintf("count(DISTINCT %s) AS c%d", call, i))
		set = append(set, fmt.Sprintf("p%d: %s", i, call))
	}
	check := func(where string, got []int64) {
		t.Helper()
		if len(got) != len(still) {
			t.Fatalf("%s: %d counts, want %d", where, len(got), len(still))
		}
		for i, n := range got {
			if n != 1 {
				t.Errorf("%s: %s gave %d instants in one statement", where, still[i], n)
			}
		}
	}
	for where, from := range map[string]string{"rows": fmt.Sprintf("UNWIND range(1, %d) AS i ", rows), "scan": "MATCH (n:N) "} {
		q := from + "RETURN " + strings.Join(distinct, ", ")
		res, err := e.Run(t.Context(), q, nil)
		check(where, row4274(t, q, res, err))
	}
	for i, call := range still { // one scalar item over a scan is what the workers of a parallel scan take
		q := "MATCH (n:N) WITH toString(" + call + ") AS x RETURN count(DISTINCT x) AS n"
		res, err := e.Run(t.Context(), q, nil)
		if got := row4274(t, q, res, err); len(got) != 1 || got[0] != 1 {
			t.Errorf("scan, %s: %v instants", still[i], got)
		}
	}
	if _, err := rows4171(t.Context(), e, fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:W {%s})", rows/4, strings.Join(set, ", "))); err != nil {
		t.Fatal(err)
	}
	for i := range still {
		distinct[i] = fmt.Sprintf("count(DISTINCT w.p%d) AS c%d", i, i)
	}
	q := "MATCH (w:W) RETURN " + strings.Join(distinct, ", ")
	res, err := e.Run(t.Context(), q, nil)
	check("stored values", row4274(t, q, res, err))

	moving := clocks4274(".realtime")
	for _, call := range moving {
		if strings.HasPrefix(call, "date.") {
			continue // a day has one value
		}
		q := fmt.Sprintf("UNWIND range(1, %d) AS i RETURN count(DISTINCT %s) AS n", 10*rows, call)
		res, err := e.Run(t.Context(), q, nil)
		if got := row4274(t, q, res, err); got[0] < 2 {
			t.Errorf("%s gave one instant for %d rows", call, 10*rows)
		}
	}

	for _, call := range []string{"datetime()", "datetime.statement()", "datetime.transaction()"} {
		q := "RETURN toInteger(" + call + ".epochMillis) AS ms"
		var last int64
		for range 3 { // the second run takes the plan from the cache
			res, err := e.Run(t.Context(), q, nil)
			now := row4274(t, q, res, err)[0]
			if now <= last {
				t.Errorf("%s: a later execution sees %d after %d", call, now, last)
			}
			last = now
			time.Sleep(3 * time.Millisecond)
		}
	}
}

// TestTransactionClock_4274: the statements of an explicit transaction share the instant at which it
// began, and each has one of its own.
func TestTransactionClock_4274(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	for name, begin := range map[string]func() (*ExplicitTx, error){
		"writing": func() (*ExplicitTx, error) { return e.BeginTx(t.Context()) },
		"reading": func() (*ExplicitTx, error) { return e.BeginReadTx(t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			before := time.Now()
			tx, err := begin()
			if err != nil {
				t.Fatal(err)
			}
			after := time.Now()
			const q = "RETURN toInteger(datetime.transaction().epochMillis) AS tx, toInteger(datetime.statement().epochMillis) AS st, toInteger(datetime().epochMillis) AS bare"
			rows := make([][]int64, 0, 3)
			for _, prefix := range []string{"", "", "PROFILE "} {
				time.Sleep(3 * time.Millisecond)
				res, err := tx.Exec(prefix+q, nil)
				rows = append(rows, row4274(t, q, res, err))
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			for i, r := range rows {
				if r[0] < before.UnixMilli() || r[0] > after.UnixMilli() {
					t.Errorf("statement %d: the transaction began at %d, want between %d and %d", i, r[0], before.UnixMilli(), after.UnixMilli())
				}
				if r[1] != r[2] || r[1] <= r[0] || i > 0 && r[1] <= rows[i-1][1] {
					t.Errorf("statement %d: instants %v after %v", i, r, rows[:i])
				}
			}
		})
	}
}

// TestBatchClock_4274: each batch of CALL { … } IN TRANSACTIONS is a transaction with an instant of its
// own, in one statement.
func TestBatchClock_4274(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	const create = "UNWIND range(1, 40) AS i CALL { WITH i CREATE (:B {tx: datetime.transaction(), st: datetime.statement(), bare: datetime()}) } IN TRANSACTIONS OF 10 ROWS"
	if _, err := rows4171(t.Context(), e, create); err != nil {
		t.Fatal(err)
	}
	const q = "MATCH (b:B) RETURN count(DISTINCT b.tx) AS tx, count(DISTINCT b.st) AS st, count(DISTINCT b.bare) AS bare, sum(CASE WHEN b.tx >= b.st AND b.st = b.bare THEN 1 ELSE 0 END) AS inOrder"
	res, err := e.Run(t.Context(), q, nil)
	if got := fmt.Sprint(row4274(t, q, res, err)); got != "[4 1 1 40]" {
		t.Errorf("instants of the transactions, the statement and the bare name, and rows in order: %s, want [4 1 1 40]", got)
	}
}
