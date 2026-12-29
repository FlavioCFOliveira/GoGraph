package cypher

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestShortBatchesLoseNoRow_4123: a batch of a columnar plan ends when its strings are large,
// before it has all its rows. No consumer takes such a batch for the end of the rows: every
// statement gives the rows, in their order, that the same strings give out of a function, which
// no columnar plan reads.
func TestShortBatchesLoseNoRow_4123(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	g := lpgtest.StringFloat64(t)
	seed := NewEngine(g)
	const nodes = 3000                          // of 1.5 KiB each on average, some five fills of a batch
	for from := 0; from < nodes; from += 1000 { // strings of 0 to 3 KiB, 4 MiB in all, and some null
		runWrite(t, seed, fmt.Sprintf(
			"UNWIND range(%d, %d) AS i CREATE (n:T {i: i, k: i %% 3}) SET n.s = CASE WHEN i %% %d = 0 THEN null ELSE toString(i) + left(reduce(p = 'ab', z IN range(1, 11) | p + p), (i * %d) %% 3000) END",
			from, from+999, 5+rnd.IntN(50), 1+rnd.IntN(1000)))
	}
	const pinned = "MATCH (n:T) "
	engines := map[string]*Engine{
		"default": NewEngine(g), "serial": NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true}),
		"parallel": NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: 1}),
		"capped":   NewEngineWithOptions(g, EngineOptions{MaxStatementMemory: 256 << 20, ParallelScanThreshold: 1}),
	}
	for _, tail := range []string{
		"RETURN @ AS s", "RETURN n.i AS i, @ AS s", "RETURN @ AS s, n.i AS i LIMIT %d", "RETURN n.i AS i, @ AS s SKIP %d", "WHERE n.i > %d RETURN @ AS s, n.i AS i",
		"WITH @ AS s, n.i AS i RETURN i, s", "WITH @ AS s, n.i AS i RETURN i, s LIMIT %d", "RETURN count(@) AS c", "RETURN max(@) AS a, min(@) AS b, count(*) AS c",
		"RETURN n.k AS k, max(@) AS a, count(@) AS c", "RETURN n.k AS k, collect(size(@))[0..50] AS l", "WITH @ AS s RETURN count(*) AS c", "WHERE @ > '5' RETURN count(@) AS c, sum(n.i) AS t",
		"WITH n.k AS k, @ AS s RETURN k, count(s) AS c", "RETURN DISTINCT n.k AS k, count(DISTINCT @) AS c",
	} {
		if strings.Contains(tail, "%d") {
			tail = fmt.Sprintf(tail, rnd.IntN(nodes))
		}
		ask := func(e *Engine, stream bool, value string) []string {
			run := e.Run
			if stream {
				run = e.RunStreamed
			}
			r, err := run(context.Background(), pinned+strings.ReplaceAll(tail, "@", value), nil)
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for r.Next() {
				row := ""
				for i := range r.Columns() {
					row += fmt.Sprintf("%v|", r.ValueAt(i))
				}
				rows = append(rows, row)
			}
			if err := r.Err(); err != nil {
				t.Fatal(err)
			}
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			return rows
		}
		want := ask(engines["serial"], false, "coalesce(n.s, null)")
		for name, e := range engines {
			for _, stream := range []bool{false, true} {
				if got := ask(e, stream, "n.s"); !slices.Equal(got, want) {
					t.Errorf("%s, streamed %v, %s: %d rows, want %d", name, stream, tail, len(got), len(want))
				}
			}
		}
	}
}
