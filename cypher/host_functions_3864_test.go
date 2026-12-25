package cypher_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// counterRegistry adds my.next, which returns 1, 2, 3, … and counts its calls.
type counterRegistry struct{ calls *int64 }

func (r counterRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	if name == "my.next" || name == "next" {
		return func([]expr.Value) (expr.Value, error) { *r.calls++; return expr.IntegerValue(*r.calls), nil }, true
	}
	return funcs.DefaultRegistry.Resolve(name)
}

// A call of a function that is not built in runs once for each row at the place the
// statement writes it (rmp #3864).
func TestHostFunctionRunsOncePerRow_3864(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct {
		query, want string // the rows, sorted as returned
		calls       int64
	}{
		{"WITH my.next() AS r WHERE r = 1 RETURN r", "1", 1},
		{"WITH next() AS r WHERE r = 1 RETURN r", "1", 1},
		{"WITH My.Next() AS r WHERE r = 1 RETURN r", "1", 1},
		{"WITH DISTINCT my.next() AS r WHERE r = 1 RETURN r", "1", 1},
		{"WITH my.next() AS r, 1 AS y WHERE r + y = 2 AND r < 5 RETURN r", "1", 1},
		{"WITH my.next() + 0 AS r WHERE r = 1 RETURN r", "1", 1},
		{"WITH abs(my.next()) AS r WHERE r = 1 RETURN r", "1", 1},
		{"WITH {a: my.next()} AS m WHERE m.a = 1 RETURN m.a", "1", 1},
		{"WITH [x IN [1] | my.next()] AS m WHERE m[0] = 1 RETURN m[0]", "1", 1},
		{"MATCH (a:A) WITH a, my.next() AS r WHERE a.k = r RETURN r", "1", 1},
		{"UNWIND [1, 2] AS i WITH my.next() AS r, count(*) AS c WHERE r = 1 RETURN r, c", "1|1", 2},
		{"WITH my.next() AS r WITH r AS s WHERE s = 1 RETURN s", "1", 1},
		{"CALL { WITH my.next() AS r WHERE r = 1 RETURN r } RETURN r", "1", 1},
		// The sort keys and the WHERE above a projection. A key, or a WHERE after a
		// collapse, that repeats a projected expression reads its column.
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r ORDER BY r DESC RETURN r", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r ORDER BY -r RETURN r", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r ORDER BY my.next() DESC RETURN r", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r ORDER BY -my.next() RETURN r", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN my.next() AS r ORDER BY my.next() % 2, r", "2,1,3", 3},
		{"UNWIND [1, 2, 3] AS i RETURN i ORDER BY my.next() DESC", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN i AS k ORDER BY i * my.next() DESC", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN i ORDER BY my.next() DESC SKIP 1 LIMIT 1", "2", 3},
		{"UNWIND [1, 2, 3] AS i RETURN i ORDER BY i * 0, my.next() DESC", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN DISTINCT my.next() AS r ORDER BY my.next() DESC", "3,2,1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN my.next() AS r, count(*) AS c ORDER BY r DESC", "3|1,2|1,1|1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN my.next() AS r, count(*) AS c ORDER BY my.next() DESC", "3|1,2|1,1|1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN i, sum(my.next()) AS s ORDER BY sum(my.next()) DESC", "3|3,2|2,1|1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN i, sum(my.next()) AS s ORDER BY s DESC, i", "3|3,2|2,1|1", 3},
		{"UNWIND [1, 2, 3] AS i RETURN sum(my.next()) + sum(my.next()) AS s", "21", 6},
		{"UNWIND [1, 2, 3] AS i RETURN count(i) + my.next() AS s", "4", 1},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r ORDER BY r DESC WHERE r > 1 RETURN r", "3,2", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r ORDER BY r LIMIT 2 WHERE r > 1 RETURN r", "2", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r, i WHERE r = i RETURN r", "1,2,3", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r WHERE r = i RETURN r", "1,2,3", 3},
		{"UNWIND [1, 2, 3] AS i WITH DISTINCT my.next() AS r WHERE my.next() > 1 RETURN r", "2,3", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r, count(*) AS c WHERE my.next() > 1 RETURN r", "2,3", 3},
		{"UNWIND [1, 2, 3] AS i WITH my.next() AS r, count(*) AS c ORDER BY r DESC WHERE r > 1 RETURN r, c", "3|1,2|1", 3},
		{"UNWIND [1, 2, 3] AS i WITH sum(my.next()) AS s WHERE s = 6 RETURN s", "6", 3},
		{"UNWIND [1, 2, 3] AS i WITH i WHERE my.next() = i RETURN i", "1,2,3", 3},
		{"UNWIND [1, 2, 3] AS i WITH i AS k WHERE my.next() = k RETURN k", "1,2,3", 3},
		{"WITH my.next() AS r WHERE r IN [x IN [1, 2] WHERE x = r] RETURN r", "1", 1},
		{"WITH my.next() AS r WHERE EXISTS { MATCH (n) WHERE n.k = r } RETURN r", "1", 1},
		// SKIP and LIMIT of one sort.
		{"UNWIND [1, 2, 3, 4] AS i RETURN i ORDER BY i SKIP my.next() LIMIT my.next()", "2,3", 2},
		// The values a MERGE searches are the values it creates.
		{"MERGE (n:N {k: my.next()})-[r:T {w: my.next()}]->(m:M {k: my.next()}) WITH [n.k, r.w, m.k] AS l UNWIND l AS x RETURN x ORDER BY x", "1,2,3", 3},
		// Right before the correction, and still.
		{"RETURN my.next() AS a, my.next() AS b", "1|2", 2},
		{"UNWIND [1, 2] AS i RETURN DISTINCT my.next() AS r ORDER BY r", "1,2", 2},
		{"UNWIND [1, 2, 3] AS i RETURN i, my.next() AS r ORDER BY r DESC LIMIT 1", "3|3", 3},
		{"UNWIND [1, 2] AS i RETURN sum(my.next()) AS s", "3", 2},
		{"MERGE (n:N {k: my.next()}) RETURN n.k", "1", 1},
		{"MATCH (a:A), (b:B) MERGE (a)-[r:T {w: my.next()}]->(b) RETURN r.w", "1", 1},
		{"WITH my.next() AS r WITH r AS s, r AS t RETURN s, t", "1|1", 1},
		{"MATCH (a:A) SET a.z = my.next() RETURN a.z", "1", 1},
	} {
		t.Run(c.query, func(t *testing.T) {
			var calls int64
			eng := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), counterRegistry{&calls})
			mustRun3040(t, eng, droppedGraph)
			// The second run takes the plan from the cache.
			for range 2 {
				calls = 0
				cols, rows, err := run3040(t, eng, c.query)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, row := range rows {
					var vals []string
					for _, col := range cols {
						vals = append(vals, row[col].String())
					}
					got = append(got, strings.Join(vals, "|"))
				}
				if s := strings.Join(got, ","); s != c.want || calls != c.calls {
					t.Errorf("got %s after %d calls, want %s after %d", s, calls, c.want, c.calls)
				}
				if strings.HasPrefix(c.query, "MERGE") {
					break // the second run finds what the first one created
				}
			}
		})
	}
}
