package cypher_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPatternsStayOffWorkers_4117: an expression that reads a pattern gives the serial answer
// with the parallel scan on, whatever stands around it. In a map projection it ran in workers
// that shared one evaluator: concurrent map writes, or a wrong value. So it did as the key or the
// argument of a parallel aggregate.
func TestPatternsStayOffWorkers_4117(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	g := lpgtest.StringFloat64(t)
	serial := cypher.NewEngineWithOptions(g, cypher.EngineOptions{DisableParallelScan: true})
	parallel := cypher.NewEngineWithOptions(g, cypher.EngineOptions{ParallelScanThreshold: 1})
	if msg, _ := evalErrorOf(t, serial, "UNWIND range(1, 3000) AS i CREATE (:A {v: i})-[:R]->(:B {v: i})"); msg != "" {
		t.Fatal(msg)
	}
	reads := []string{ // each a list of the one neighbour's v
		"[(n)-->(m) | m.v]",
		"COLLECT { MATCH (n)-->(m) RETURN m.v }",
		"[COUNT { (n)-->() }]",
		"[EXISTS { (n)-->(:B) }]",
	}
	wraps := []string{
		"#", "n {.v, l: #}", "{l: #}", "[#, 1]", "#[0]", "#[0..1]", "size(#)", "head(#) = 1", "NOT (# = [])", "# IS NULL",
		"CASE WHEN n.v > 0 THEN # END", "CASE # WHEN [1] THEN 1 ELSE 2 END", "[x IN # | x]", "reduce(s = 0, x IN # | s + 1)",
		"any(x IN # WHERE x = 1)", "[n, 1][size(#)]", "[n][size(#) - 1]:A", "{l: #}.l", "n {.v, l: #}.l",
	}
	first := env.Rand().IntN(len(reads))
	for i, wrap := range wraps { // each with one of the reads, another one for each seed
		e := strings.ReplaceAll(wrap, "#", reads[(first+i)%len(reads)])
		for _, stmt := range []string{
			"MATCH (n:A) RETURN [n.v, " + e + "] AS x",
			"MATCH (n:A) WHERE [" + e + "] <> [7] RETURN n.v AS x",
			"MATCH (n:A) WITH " + e + " AS k, count(*) AS c RETURN [k, c] AS x",
			"MATCH (n:A) WITH n.v % 3 AS k, max(size([" + e + "])) AS a, count(" + e + ") AS c RETURN [k, a, c] AS x",
		} {
			wantMsg, want := evalErrorOf(t, serial, stmt)
			gotMsg, got := evalErrorOf(t, parallel, stmt)
			slices.Sort(want)
			slices.Sort(got)
			if gotMsg != wantMsg || !slices.Equal(got, want) {
				t.Errorf("%s: %d rows, error %q; serial %d rows, error %q", stmt, len(got), gotMsg, len(want), wantMsg)
			}
			if wantMsg != "" {
				t.Errorf("%s: %s", stmt, wantMsg)
			}
		}
	}
}
