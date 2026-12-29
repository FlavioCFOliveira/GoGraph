package cypher

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestParallelScanIsWhole_4136: an operator above a parallel scan gets every row, whatever the
// limits of the result are. The scan stopped at them, and the operator took the first rows for all
// of them: a count, a maximum or a sort was wrong without an error. A statement gives the rows of
// the serial plan, or the error of a limit when its own result is over it.
func TestParallelScanIsWhole_4136(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !InOwnProcess(t) { // it reads a counter of the process
		return
	}
	const nodes = 3000 // three morsels
	g := lpgtest.StringFloat64(t)
	runWrite(t, NewEngine(g), fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:M {i: i, s: 'x' + toString(i %% 7)})", nodes))
	open := func(o EngineOptions) *Engine { return NewEngineWithOptions(g, o) }
	params := map[string]expr.Value{"p": expr.StringValue(strings.Repeat("p", 200))}
	ask := func(e *Engine, query string, streamed bool) ([]string, error) {
		run := e.Run
		if streamed {
			run = e.RunStreamed
		}
		r, err := run(context.Background(), query, params)
		if err != nil {
			return nil, err
		}
		var rows []string
		for r.Next() {
			rec := r.Record()
			row := make([]string, 0, len(rec))
			for _, c := range r.Columns() {
				row = append(row, fmt.Sprint(rec[c]))
			}
			rows = append(rows, strings.Join(row, "|"))
		}
		err = errors.Join(r.Err(), r.Close())
		slices.Sort(rows)
		return rows, err
	}
	queries := make([]string, 0, 40)
	for _, tail := range []string{
		"RETURN count(k) AS a", "RETURN max(i) AS a, min(i) AS b", "RETURN sum(i) AS a, avg(i) AS b", "RETURN count(DISTINCT i) AS a",
		"RETURN size(collect(i)) AS a", "RETURN i % 5 AS g, count(*) AS a", "RETURN DISTINCT i % 5 AS a", "RETURN i AS a ORDER BY i DESC LIMIT 3",
		"SKIP 2990 RETURN count(*) AS a", "ORDER BY i SKIP 2995 RETURN i AS a", "RETURN i AS a SKIP 2999", "WITH i WHERE i > 2990 RETURN i AS a",
		"WITH i ORDER BY i DESC LIMIT 2 RETURN collect(i) AS a", "MATCH (m:M {i: i}) RETURN count(m) AS a", "UNWIND [1, 2] AS u RETURN count(u) AS a",
		"WITH collect(i) AS l RETURN size(l) AS a, l[2999] > 0 AS b", "CALL { WITH i RETURN i * 2 AS d } RETURN sum(d) AS a",
		"RETURN count(k) AS a UNION RETURN 1 AS a", "RETURN i AS a", "RETURN k AS a",
	} {
		queries = append(queries, "MATCH (n:M) WITH n.i AS i, n.s + $p AS k "+tail)
	}
	queries = append(queries,
		"MATCH (n:M) RETURN n.i AS a ORDER BY a DESC LIMIT 1", "MATCH (n) RETURN max(n.i) AS a", "MATCH (n:M) WHERE n.i > 10 RETURN count(n.s + $p) AS a",
		"RETURN COUNT { MATCH (n:M) WITH n.s + $p AS k RETURN k } AS a", "CALL { MATCH (n:M) WITH n.i AS i, n.s + $p AS k RETURN max(i) AS a } RETURN a",
		"UNWIND range(1, 9) AS u CALL { MATCH (n:M) RETURN n.i + 0 AS i LIMIT 3 } RETURN count(i) AS a",
		"UNWIND range(1, 3) AS u CALL { MATCH (n:M) WITH n.s + $p AS k RETURN count(k) AS c } RETURN sum(c) AS a",
		"UNWIND range(1, 3) AS u CALL { MATCH (n:M) WITH n.i AS i, n.s + $p AS k SKIP 2998 RETURN i } RETURN count(i) AS a",
		"MATCH (n:M) WITH n.i AS i, n.s + $p AS k RETURN i AS a UNION ALL MATCH (n:M) WITH n.i AS i, n.s + $p AS k RETURN count(k) AS a",
		"MATCH (n:M) WITH n.i AS i, n.s + $p AS k RETURN i % 3 AS a UNION MATCH (n:M) WITH n.s + $p AS k RETURN count(k) AS a",
		"MATCH (n:M) WITH n.i AS i, n.s + $p AS k MATCH (m:M) WHERE m.i = i RETURN count(*) AS a")
	builds := parallelScanProjectBuildCount.Load()
	for _, limit := range []EngineOptions{
		{MaxResultRows: 100}, {MaxResultBytes: 20_000}, {MaxResultRows: 100, MaxResultBytes: 20_000, MaxStatementMemory: 64 << 20}, {},
	} {
		serialOptions, parallelOptions := limit, limit
		serialOptions.DisableParallelScan = true
		parallelOptions.ParallelScanThreshold = 1
		serial, parallel := open(serialOptions), open(parallelOptions)
		whole := map[bool]int{}
		for _, query := range queries {
			for _, streamed := range []bool{false, true} {
				want, werr := ask(serial, query, streamed)
				got, err := ask(parallel, query, streamed)
				if (err == nil) != (werr == nil) || err != nil && err.Error() != werr.Error() {
					t.Errorf("limits %d rows, %d bytes, streamed %v, %s: error %v, the serial plan gives %v", limit.MaxResultRows, limit.MaxResultBytes, streamed, query, err, werr)
					continue
				}
				if err == nil && !slices.Equal(got, want) {
					t.Errorf("limits %d rows, %d bytes, streamed %v, %s: %d rows %.60v, the serial plan gives %d rows %.60v", limit.MaxResultRows, limit.MaxResultBytes, streamed, query, len(got), got, len(want), want)
				}
				whole[err == nil]++
			}
		}
		if whole[true] < len(queries) {
			t.Errorf("limits %d rows, %d bytes: only %d of %d statements ended without an error", limit.MaxResultRows, limit.MaxResultBytes, whole[true], 2*len(queries))
		}
	}
	if n := parallelScanProjectBuildCount.Load() - builds; n < 40 {
		t.Errorf("%d parallel scans were built, too few to test them", n)
	}
}
