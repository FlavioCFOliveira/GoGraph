package cypher_test

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// updates3893 are updating clauses over the nodes v and u and the relationship r.
var updates3893 = []string{
	"SET v.w = 7", "SET u.w = 8", "SET v.k = v.k + 1", "SET u.w = v.w", "SET u.z = coalesce(v.w, 0) + v.k", "SET v += {w: 1}",
	"SET u = {k: 5}", "SET u['w'] = 9", "SET v:Z", "REMOVE u:Z", "REMOVE u.w", "SET r.w = 7", "SET r.w = u.w",
	"DELETE r", "DETACH DELETE u", "DETACH DELETE v",
	"CREATE (v)-[:T {k: 1}]->(u)", "CREATE (:Q {k: u.w})", "CREATE (:Q {k: size([(u)-->() | 1])})",
	"MERGE (q:Q {k: u.k})", "MERGE (v)-[:T]->(u)", "MERGE (q:Q) ON CREATE SET u.w = 1 ON MATCH SET u.w = 2",
	"FOREACH (x IN [u] | SET x.w = 8)", "FOREACH (x IN [1, 2] | SET v.k = v.k + x)",
	"CALL { WITH v SET v.w = 7 }", "CALL { WITH u SET u.w = 8 }",
}

// An updating clause has run for every row before the next one starts (CIP2015-10-27;
// rmp #3893). So two adjacent ones leave the graph that they leave with a sort of the
// rows between them.
func TestAdjacentUpdates_3893(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// Every pair runs in the soak layer. The short one takes a random third, in which
	// every update still stands first and second after every source.
	every := 3
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	shift := env.Rand().IntN(every)
	// run returns the graph the statement leaves, or "error".
	run := func(t *testing.T, eng *cypher.Engine, q string) string {
		t.Helper()
		mustRun3040(t, eng, "MATCH (n) DETACH DELETE n")
		mustRun3040(t, eng, "CREATE (a:A {k: 1})-[:R]->(b:B:Z {k: 2, w: 3}), (b)-[:S {w: 4}]->(a), (b)-[:R]->(:B {k: 3})")
		if _, _, err := run3040(t, eng, q); err != nil {
			return "error"
		}
		_, rows, err := run3040(t, eng, "MATCH (n) OPTIONAL MATCH (n)-[r]->(m) RETURN [labels(n), properties(n), type(r), properties(r), properties(m)] AS x")
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = wholeValue(row["x"])
		}
		slices.Sort(out)
		return strings.Join(out, "\n")
	}
	// A sort holds every row before it gives the first; the one of the source gives the
	// rows of both statements one order, which some clauses depend on.
	const order, barrier = " WITH v, r, u ORDER BY v.k, u.k, type(r) ", " WITH v, r, u ORDER BY 1 "
	var accepted atomic.Int64
	t.Cleanup(func() { // after the parallel subtests
		if n := accepted.Load(); n < int64(900/every) {
			t.Errorf("%d statements were accepted", n)
		}
	})
	for k, source := range []string{
		"MATCH (v)-[r]->(u)", "MATCH (v)-[r]->() MATCH (u)",
		// Every name held something else before (rmp #3903).
		"MATCH (r)-[v]->()-->(u), (r)-[u2]->(w) WITH w AS v, v AS r, r AS u",
	} {
		for i, first := range updates3893 {
			t.Run(source+" "+first, func(t *testing.T) {
				t.Parallel()
				eng := newEngine3040(t)
				for j, second := range updates3893 {
					if (i+j+k+shift)%every != 0 {
						continue
					}
					second = strings.ReplaceAll(second, "(q:", "(p:") // q may be bound
					if strings.HasPrefix(second, "CALL") {
						second = "WITH v, r, u " + second // the grammar wants a WITH after a write
					}
					want := run(t, eng, source+order+first+barrier+second)
					if got := run(t, eng, source+order+first+" "+second); got != want {
						t.Errorf("%s\n%s\n%s\n got %s\nwant %s", source, first, second, strings.ReplaceAll(got, "expr.", ""), strings.ReplaceAll(want, "expr.", ""))
					}
					if want != "error" {
						accepted.Add(1)
					}
				}
			})
		}
	}
}

func TestLaterUpdateWins_3893(t *testing.T) {
	testfw.Begin(t).Parallel()
	const read = " WITH count(*) AS o MATCH (n) WITH n ORDER BY n.k RETURN collect(n.w)"
	checkScopeCases(t, []scopeCase{
		{query: "MATCH (v)-->(u) SET v.w = 7 SET u.w = 8" + read, want: "[8, 8]"},
		{query: "MATCH (v)-[]-(u) SET v.w = 7 SET u.w = 8" + read, want: "[8, 8]"},
		{query: "MATCH (v)-->(u) SET v.w = 7 SET v.z = 1 SET u.w = 8" + read, want: "[8, 8]"},
		{query: "MATCH (v)-->(u) SET v.w = v.k SET u.w = v.w + u.w" + read, want: "[4, 3]"},
		{query: "MATCH (v)-->(u) SET v.w = 7 WITH id(u) AS i MATCH (x) WHERE id(x) = i SET x.w = 8" + read, want: "[8, 8]"},
		{query: "CALL { MATCH (v)-->(u) SET v.w = 7 SET u.w = 8 }" + read, want: "[8, 8]"},
		// The body of a FOREACH runs for one element after the other.
		{query: "MATCH (a:A) FOREACH (x IN [1, 2] | SET a.w = x SET a.w = a.w * 10)" + read, want: "[20]"},
		{query: "MATCH (a:A), (b:B) FOREACH (x IN [a, b] | SET x.w = 7 SET a.w = 8)" + read, want: "[8, 7]"},
	})
}

// A SET reads what the clause before it wrote on every row, however many there are.
func TestAdjacentUpdatesManyRows_3893(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE (h:H {k: 0}) WITH h UNWIND range(1, 500) AS i CREATE (h)-[:R]->(:P {k: i})")
	mustRun3040(t, eng, "MATCH (h:H)-->(p) SET h.k = h.k + p.k SET p.total = h.k")
	if got := singleValue3040(t, eng, "MATCH (p:P) RETURN collect(DISTINCT p.total) AS x", "x"); got.String() != fmt.Sprint([]int{500 * 501 / 2}) {
		t.Errorf("got %s, want one total", got)
	}
}
