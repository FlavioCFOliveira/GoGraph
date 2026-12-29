//go:build !race

package cypher

// heap_4123_calibration_test.go — what the aggregations charge for the values they keep,
// against the live heap (rmp #4123). See memtrack_3378_calibration_test.go for the build
// constraint.

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// settledHeap3378 is the lowest of three measurements of the live heap. One in 100 to 200
// single ones was some 580 KiB too high, 29 bytes for each of the 20,000 values below: it
// was gone at the next measurement of the same operators.
func settledHeap3378() int64 {
	return min(liveHeap3378(), liveHeap3378(), liveHeap3378())
}

func TestAggregationsAgainstHeap(t *testing.T) {
	testfw.Begin(t)
	if !InOwnProcess(t) {
		return
	}
	eng := mem3378Engine(t, &EngineOptions{}, `CREATE (:A {v: 1000})-[:R {w: 1000}]->(:B {v: 2000})`)
	values := map[string]string{
		"integer":    "x + 1000",
		"string":     "'abcdefgh-' + toString(x)",
		"date":       "date({year: 2000 + x % 7000})",
		"datetime":   "datetime({epochSeconds: x})",
		"offset":     "datetime({year: 1000 + x % 8000, timezone: '+01:00'})",
		"zone":       "datetime({year: 1000 + x % 8000, timezone: 'Europe/Lisbon'})",
		"duration":   "duration({days: x})",
		"point":      "point({x: x, y: x})",
		"list":       "[x + 1000]",
		"empty map":  "{}",
		"map":        "{a: x + 1000}",
		"map of 9":   "{a: x, b: x, c: x, d: x, e: x, f: x, g: x, h: x, i: x}",
		"deep map":   "{a: {a: {a: x + 1000}}}",
		"map string": "{a: 'abcdefgh-' + toString(x)}",
		"projection": "n {.v, x: x}",
	}
	for _, holder := range []struct{ name, before, after string }{
		{"collect", "WITH collect(", ") AS c RETURN c"},
		{"collect DISTINCT", "WITH collect(DISTINCT ", ") AS c RETURN c"},
		{"grouping", "WITH ", " AS k, count(*) AS c RETURN k, c"},
		{"DISTINCT", "WITH DISTINCT ", " AS k WITH count(k) AS c RETURN c"},
		{"ORDER BY", "WITH x, ", " AS k ORDER BY x RETURN k"},
	} {
		for kind, value := range values {
			if holder.name != "collect" && holder.name != "ORDER BY" && (kind == "empty map" || kind == "date" || kind == "offset" || kind == "zone") {
				continue // too few distinct values
			}
			q := "MATCH (n:A) UNWIND range(1, 20000) AS x " + holder.before + value + holder.after
			entry, auto, err := eng.parseAndAnalyse(q)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			// first returns the live heap of the operators once the first row is there.
			first := func(limit int64) (live int64, err error) {
				ctx, st, err := eng.memPool.Begin(t.Context(), 0, 0, limit)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				snap := eng.g.BeginRead()
				defer eng.g.EndRead(snap)
				op, _, err := eng.buildReadPhysical(ctx, entry, entry.plan, mergeAutoParams(map[string]expr.Value{}, auto), newNowAwareRegistry(eng.reg, time.Now()), nil, snap, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = op.Close() }()
				base := settledHeap3378()
				if err := op.Init(ctx); err != nil {
					return 0, err
				}
				var row exec.Row
				if ok, err := op.Next(&row); !ok || err != nil {
					return 0, err
				}
				live = settledHeap3378() - base
				runtime.KeepAlive(op)
				return live, nil
			}
			live, err := first(0)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			// A statement draws its memory in chunks, and what it needs exactly near its limit.
			if _, err := first(live * 8 / 10); !errors.Is(err, ErrStatementMemoryExceeded) {
				t.Errorf("%s of %s: %d B each, charged less than 0.8 of it: %v", holder.name, kind, live/20000, err)
			}
			if _, err := first(live * 15 / 10); err != nil {
				t.Errorf("%s of %s: %d B each, charged more than 1.5 of it: %v", holder.name, kind, live/20000, err)
			}
		}
	}
}

// TestValuesCountForTheStatement runs statements that would hold hundreds of MiB, each in
// another place, under a limit of 32: each ends with the error of the limit, with a live
// heap of at most 1.5 times the limit.
func TestValuesCountForTheStatement(t *testing.T) {
	testfw.Begin(t)
	if !InOwnProcess(t) {
		return
	}
	const limit = 32 << 20
	eng := mem3378Engine(t, &EngineOptions{MaxStatementMemory: limit},
		"UNWIND range(1, 1000) AS i CREATE (:N {v: i, s: 'a string of some length, which every read copies out of the page: ' + toString(i)})",
		"CREATE (:S {v: 0})",
		"UNWIND range(1, 8) AS l UNWIND range(1, 4) AS i CREATE (:Y {l: l, i: i})",
		"MATCH (a:S), (b:Y {l: 1}) CREATE (a)-[:R]->(b)",
		"MATCH (a:Y), (b:Y) WHERE b.l = a.l + 1 CREATE (a)-[:R]->(b)")
	rows := "UNWIND range(1, 2000) AS y UNWIND range(1, 2000) AS x "
	comprehension := func(e string) string {
		return "MATCH (n:S) RETURN size([y IN range(1, 2000) | [x IN range(1, 2000) | " + e + "]]) AS a"
	}
	for name, q := range map[string]string{
		"map literal":           comprehension("{a: x}"),
		"nested map literal":    comprehension("{a: {a: {a: {a: x}}}}"),
		"map projection":        comprehension("n {.v, x: x}"),
		"list literal":          comprehension("[x, x, x, x]"),
		"list slice":            comprehension("[1, 2, 3, 4, 5, 6, 7, 8][0..7]"),
		"split":                 comprehension("split('a,b,c,d,e,f,g,h', ',')"),
		"keys":                  comprehension("keys({a: 1, b: 2})"),
		"date":                  comprehension("date({year: 2000 + x})"),
		"datetime":              comprehension("datetime({epochSeconds: x})"),
		"datetime in a zone":    comprehension("datetime({year: x, timezone: 'Europe/Lisbon'})"),
		"duration":              comprehension("duration({days: x})"),
		"point":                 comprehension("point({x: x, y: x})"),
		"string in a map":       comprehension("{a: 'abcdefgh' + toString(x)}"),
		"filtered list":         "RETURN size([y IN range(1, 4000) | [x IN range(1, 2000) WHERE x > 800]]) AS a",
		"reduce":                "RETURN size(reduce(s = [], y IN range(1, 2000) | s + [[x IN range(1, 2000) | [x, x]]])) AS a",
		"pattern paths":         "MATCH (n:S) RETURN size([p = (n)-[*1..8]->(m) | p]) AS a",
		"pattern properties":    "MATCH (n:S) RETURN size([(n)-[*1..8]->(m) | properties(m)]) AS a",
		"pattern maps":          "MATCH (n:S) RETURN size([(n)-[*1..8]->(m) | {a: {a: 1}}]) AS a",
		"pattern in a list":     "MATCH (n:S) RETURN size([x IN range(1, 100) | [(n)-[*1..6]->(m) | {a: x}]]) AS a",
		"COLLECT":               "MATCH (n:S) RETURN size([x IN range(1, 100) | COLLECT { MATCH (b:N) RETURN {a: b, x: x} }]) AS a",
		"nodes kept by collect": "MATCH (a:N), (b:N) RETURN collect(a) AS a",
		"maps of nodes":         "MATCH (a:N), (b:N) RETURN collect({a: a, b: b}) AS a",
		"properties":            "MATCH (a:N), (b:N) RETURN collect(properties(a)) AS a",
		"paths":                 "MATCH p = (:S)-[*1..8]->() RETURN collect(p) AS a",
		"strings of nodes":      "MATCH (n:N) WITH collect(n) AS ns RETURN size([x IN range(1, 2000) | [n IN ns | n.s]]) AS a",
		"strings by subscript":  "MATCH (n:N) WITH collect(n) AS ns RETURN size([x IN range(1, 2000) | [n IN ns | [n['s']]]]) AS a",
		"projections of nodes":  "MATCH (n:N) WITH collect(n) AS ns RETURN size([x IN range(1, 2000) | [n IN ns | n {.s}]]) AS a",
		"properties of nodes":   "MATCH (n:N) WITH collect(n) AS ns RETURN size([x IN range(1, 2000) | [n IN ns | properties(n)]]) AS a",
		"collect of maps":       rows + "WITH collect({a: x}) AS a RETURN size(a) AS a",
		"DISTINCT over maps":    rows + "WITH DISTINCT {a: x, b: y} AS m RETURN count(m) AS a",
		"count DISTINCT":        rows + "RETURN count(DISTINCT {a: x, b: y}) AS a",
		"sorted maps":           rows + "WITH {a: x} AS m, x ORDER BY -x RETURN count(m) AS a",
		"sort key":              "UNWIND range(1, 100000) AS x WITH x ORDER BY {a: {a: {a: -x}}} RETURN count(x) AS a",
		"sorted nodes":          "MATCH (a:N), (b:N) RETURN a, b ORDER BY a.v + b.v",
		"rows":                  rows + "RETURN {a: x} AS a",
		"UNION":                 rows + "RETURN {a: x, b: y} AS a UNION RETURN {a: 1} AS a",
		"UNION in CALL":         "CALL { " + rows + "RETURN {a: x, b: y} AS v UNION RETURN {a: 1} AS v } RETURN count(v) AS a",
		"UNION of integers":     "CALL { " + rows + "RETURN x * 3000 + y AS v UNION RETURN 1 AS v } RETURN count(v) AS a",
		"UNION in COUNT":        "RETURN COUNT { " + rows + "RETURN x * 3000 + y AS v UNION RETURN 1 AS v } AS a",
		"UNION in COLLECT":      "RETURN size(COLLECT { " + rows + "RETURN x * 3000 + y AS v UNION RETURN 1 AS v }) AS a",
		"DISTINCT in COUNT":     "RETURN COUNT { " + rows + "WITH DISTINCT x * 3000 + y AS v RETURN v } AS a",
		"ORDER BY in COUNT":     "RETURN COUNT { " + rows + "WITH x * 3000 + y AS v ORDER BY -v RETURN v } AS a",
		"groups in a predicate": "MATCH (n:S) WHERE COUNT { " + rows + "WITH x * 3000 + y AS v, count(*) AS c RETURN v } > 0 RETURN 1 AS a",
		"start nodes":           "MATCH (:S)-[r]->() WITH collect(r) AS s RETURN size([x IN range(1, 200000) | [r IN s | startNode(r)]]) AS a",
	} {
		var peak atomic.Int64
		base := liveHeap3378()
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for last := int64(0); ; {
				// A collection counts what is allocated while it marks as live. That is
				// not in two measurements in a row, unlike what the statement holds.
				live := liveHeap3378() - base
				peak.Store(max(peak.Load(), min(last, live)))
				last = live
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
		_, err := mem3378Drain(eng.Run(context.Background(), q, nil))
		close(stop)
		<-stopped
		t.Logf("%-22s live heap at most %3d MiB", name, peak.Load()>>20)
		if !errors.Is(err, ErrStatementMemoryExceeded) {
			t.Errorf("%s: %v, want the error of the limit", name, err)
		}
		if peak.Load() > limit*3/2 {
			t.Errorf("%s: a live heap of %d MiB", name, peak.Load()>>20)
		}
	}
	if used := eng.memPool.Used(); used != 0 {
		t.Errorf("%d bytes did not come back", used)
	}
}
