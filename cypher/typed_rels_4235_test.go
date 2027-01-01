package cypher

// typed_rels_4235_test.go — a comparison of a property of a relationship with constants, which is
// decided on the stored bytes, gives the rows that the boxed evaluation gives (rmp #4235).
//
// Layer: short.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestTypedRelsAgree_4235 runs random filters over relationships twice: as they are, and with each
// property inside a coalesce, which only the boxed evaluation takes.
func TestTypedRelsAgree_4235(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	pick := func(from ...string) string { return from[r.IntN(len(from))] }
	long := "'" + strings.Repeat("long ", 2000) + "'" // stored outside the relationship
	const nodes, rels, props = 12, 80, 4
	for i := range nodes {
		if _, err := rows4171(t.Context(), e, fmt.Sprintf("CREATE (:V {i: %d})", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range rels {
		var m strings.Builder
		fmt.Fprintf(&m, "id: %d", i)
		for p := range props {
			if r.IntN(3) != 0 {
				fmt.Fprintf(&m, ", p%d: %s", p, pick("0", "1", "2", "1.0", "2.5", "'a'", "'ab'", "true", "[1, 2]", "date('2020-01-01')", "0.0 / 0.0", long))
			}
		}
		q := fmt.Sprintf("MATCH (a:V {i: %d}), (b:V {i: %d}) CREATE (a)-[:%s {%s}]->(b)", r.IntN(nodes), r.IntN(nodes), pick("R", "S"), m.String())
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var leaf func(depth int) string
	leaf = func(depth int) string {
		p := fmt.Sprintf("<r.%s>", pick("p0", "p1", "p2", "p3", "id", "nosuchkey"))
		c := pick("0", "1", "2.5", "'a'", "'b'", "true", "$one", "$text")
		if depth < 2 && r.IntN(3) == 0 {
			return "(" + leaf(depth+1) + pick(" AND ", " OR ") + leaf(depth+1) + ")"
		}
		switch r.IntN(6) {
		case 0:
			return p + " IN [0, 'a', 2.5]"
		case 1:
			return p + " STARTS WITH 'a'"
		case 2:
			return c + pick(" < ", " = ", " >= ") + p
		case 3:
			return pick("n", "m") + ".i > 4"
		}
		return p + " " + pick("=", "<>", "<", "<=", ">", ">=") + " " + c
	}
	params := map[string]any{"one": 1, "text": "ab"}
	total := 0
	for range testfw.AtLeast(r, 150) {
		q := pick("MATCH (n:V)-[r:R]->(m)", "MATCH (n:V)-[r]-(m)", "MATCH (n:V) OPTIONAL MATCH (n)-[r:S]->(m)",
			"MATCH (n:V)-[r]->(m) WITH n, r, m", "MATCH (n:V)-[r]->(m) WITH r, n, m ORDER BY r.id SKIP 3",
			"MATCH (n:V)-[r]->(m) WHERE r.id < 60 SET r.p0 = r.id % 3 WITH n, r, m",
			"MATCH (n:V)-[r]->(m) WHERE r.id < 5 DELETE r WITH n, r, m")
		q += pick(" WHERE ", " WITH n, r, m WHERE ") + leaf(0)
		if strings.Contains(q, "DELETE") {
			q += " RETURN n.i AS i, count(*) AS c"
		} else {
			q += " RETURN r.id AS id, n.i AS i, m.i AS j"
		}
		var got [2][]string
		var failed [2]error
		for arm, text := range []string{
			plain4235(q),
			boxed4235(q),
		} {
			tx, err := e.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			got[arm], failed[arm] = drain4171(tx.ExecAny(text, params))
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
		if (failed[0] != nil) != (failed[1] != nil) || !slices.Equal(got[0], got[1]) {
			t.Fatalf("%s:\n typed %v (%v)\n boxed %v (%v)", plain4235(q), got[0], failed[0], got[1], failed[1])
		}
		total += len(got[0])
	}
	if total < 200 {
		t.Errorf("%d rows: the test shows little", total)
	}
}

// plain4235 and boxed4235 write each property <r.k> of q as r.k and as coalesce(r.k).
func plain4235(q string) string { return write4235(q, "", "") }
func boxed4235(q string) string { return write4235(q, "coalesce(", ")") }

func write4235(q, before, after string) string {
	var b strings.Builder
	for {
		at := strings.Index(q, "<r.")
		if at < 0 {
			return b.String() + q
		}
		end := at + strings.IndexByte(q[at:], '>')
		b.WriteString(q[:at] + before + q[at+1:end] + after)
		q = q[end+1:]
	}
}
