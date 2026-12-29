package cypher_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestProfileReadsItsTransaction_4047: a PROFILE of a reading statement ran on a snapshot of
// its own, so inside a transaction it returned the committed rows and not those the
// transaction had written. Every statement must give the same rows with and without the
// prefix, in a transaction that created, changed and deleted, and EXPLAIN none.
func TestProfileReadsItsTransaction_4047(t *testing.T) {
	testfw.Begin(t).Parallel()
	ctx := t.Context()
	reads := []string{
		"MATCH (n:P {name: 'new'}) RETURN n.name AS a",
		"MATCH (n:P) RETURN n.age AS a",
		"MATCH (n:P) WHERE n.age >= 290 RETURN n.age AS a",
		"MATCH (n:P) RETURN count(n) AS a",
		"MATCH (n:P {age: 5}) RETURN n.name AS a",
		"MATCH (n:Q) RETURN n.age AS a",
		"MATCH (n:P)-[r:R]->(m) RETURN n.age AS a, m.age AS b, r.w AS c",
		"MATCH ()-[r:R]->() RETURN count(r) AS a",
		"MATCH (n) RETURN labels(n) AS a, count(*) AS b",
		"MATCH (n:P) WHERE EXISTS { (n)-[:R]->(:P {name: 'new'}) } RETURN n.age AS a",
		"MATCH (n:P) RETURN max(n.age) AS a, min(n.age) AS b, sum(n.age) AS c",
		"MATCH (n:P) RETURN n.age AS a ORDER BY a DESC LIMIT 3",
		"MATCH p = (:P {name: 'new'})-[:R*1..2]->(m) RETURN length(p) AS a, m.age AS b",
		"CALL { MATCH (n:P) RETURN n.age AS x } RETURN sum(x) AS a",
		"OPTIONAL MATCH (n:P {name: 'gone'}) RETURN n.age AS a",
	}
	for _, indexed := range []bool{false, true} {
		eng := cypher.NewEngine(lpgtest.StringFloat64(t))
		run := func(q string) {
			t.Helper()
			res, err := eng.RunInTx(ctx, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := res.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if indexed {
			run("CREATE INDEX FOR (n:P) ON (n.name)")
			run("CREATE INDEX FOR (n:P) ON (n.age) OPTIONS {indexType: 'btree'}")
		}
		run("UNWIND range(0, 299) AS i CREATE (:P {age: i, name: 'n' + i})")
		run("MATCH (a:P), (b:P) WHERE b.age = a.age + 1 AND a.age < 50 CREATE (a)-[:R {w: a.age}]->(b)")
		run("CREATE (:P {name: 'gone', age: 1000})")

		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rows := func(q string) []string {
			t.Helper()
			res, err := tx.Exec(q, nil)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			defer func() { _ = res.Close() }()
			var out []string
			for res.Next() {
				out = append(out, fmt.Sprint(res.Record()))
			}
			if err := res.Err(); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			slices.Sort(out)
			return out
		}
		before := make([][]string, len(reads))
		for i, q := range reads {
			before[i] = rows(q)
		}
		for _, w := range []string{
			"CREATE (:P {name: 'new', age: 301})-[:R {w: -1}]->(:Q {age: 7})",
			"MATCH (n:P {age: 10}), (m:P {name: 'new'}) CREATE (n)-[:R {w: -2}]->(m)",
			"MATCH (n:P {name: 'gone'}) DETACH DELETE n",
			"MATCH (n:P {age: 5}) SET n.name = 'changed', n.age = 295",
			"MATCH (n:P {age: 20}) REMOVE n:P SET n:Q",
			"MATCH (:P {age: 30})-[r:R]->() DELETE r",
		} {
			rows(w)
		}
		seen := 0
		for i, q := range reads {
			want := rows(q)
			if !slices.Equal(want, before[i]) {
				seen++
			}
			if got := rows("PROFILE " + q); !slices.Equal(got, want) {
				t.Errorf("index %v: PROFILE %s: %d rows, %d without the prefix\n%.300v\n%.300v", indexed, q, len(got), len(want), got, want)
			}
			if got := rows("EXPLAIN " + q); len(got) != 0 {
				t.Errorf("index %v: EXPLAIN %s returns %d rows", indexed, q, len(got))
			}
		}
		if seen < len(reads)-1 {
			t.Errorf("only %d of %d statements see a write of the transaction: the test proves too little", seen, len(reads))
		}
		res, err := tx.Exec("PROFILE MATCH (n:P) RETURN n.age", nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Profile() == nil || res.Plan() != nil {
			t.Error("a PROFILE in a transaction must carry a profile and no plan")
		}
		_ = res.Close()
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}
