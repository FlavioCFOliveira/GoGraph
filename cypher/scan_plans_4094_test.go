package cypher

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// scanPlans4094 has the engines that must answer alike: the first with every option that can
// be off, the others with a parallel plan for two rows or more and one option off each.
func scanPlans4094() map[string]EngineOptions {
	plain := EngineOptions{
		DisableHashJoin: true, DisableRangeIndexSeek: true, DisableIndexSeek: true, DisableRelationshipIndexSeek: true,
		DisablePrefixIndexSeek: true, DisableBitmapIntersection: true, DisableMinLabelScan: true, DisableExpandLabelPush: true,
		DisableExpandIntoSeek: true, DisableJoinReorder: true, DisableAnchorSwap: true, DisableVarLengthPruning: true,
		DisableParallelScan: true, DisableAdjacencyCountRewrites: true,
	}
	out := map[string]EngineOptions{"plain": plain, "default": {}, "parallel": {ParallelScanThreshold: 1}}
	off := func(name string, set func(o *EngineOptions)) {
		o := EngineOptions{ParallelScanThreshold: 1}
		set(&o)
		out["parallel, "+name] = o
	}
	off("no hash join", func(o *EngineOptions) { o.DisableHashJoin = true })
	off("no range seek", func(o *EngineOptions) { o.DisableRangeIndexSeek = true })
	off("no index seek", func(o *EngineOptions) { o.DisableIndexSeek = true })
	off("no index", func(o *EngineOptions) {
		o.DisableIndexSeek, o.DisableRangeIndexSeek, o.DisablePrefixIndexSeek, o.DisableRelationshipIndexSeek = true, true, true, true
	})
	off("no relationship index", func(o *EngineOptions) { o.DisableRelationshipIndexSeek = true })
	off("no prefix seek", func(o *EngineOptions) { o.DisablePrefixIndexSeek = true })
	off("no intersection", func(o *EngineOptions) { o.DisableBitmapIntersection = true })
	off("no smallest label", func(o *EngineOptions) { o.DisableMinLabelScan = true })
	off("no label in the expand", func(o *EngineOptions) { o.DisableExpandLabelPush = true })
	off("no expand into", func(o *EngineOptions) { o.DisableExpandIntoSeek = true })
	off("no reorder", func(o *EngineOptions) { o.DisableJoinReorder = true })
	off("no anchor swap", func(o *EngineOptions) { o.DisableAnchorSwap = true })
	off("no count rewrites", func(o *EngineOptions) { o.DisableAdjacencyCountRewrites = true })
	off("cyclic intersection", func(o *EngineOptions) { o.EnableCyclicIntersect = true })
	return out
}

// statement4094 returns a random read of nodes with several labels and conditions.
func statement4094(r *rand.Rand) string {
	one := func(of ...string) string { return of[r.IntN(len(of))] }
	label := func() string { return fmt.Sprintf("L%d", min(r.IntN(12), r.IntN(12))) }
	labels := func() (s string) {
		n := r.IntN(4)
		if r.IntN(5) == 0 {
			n = 1 + r.IntN(12)
		}
		for range n {
			s += ":" + label()
		}
		return s
	}
	node := func(v string) string {
		return "(" + v + labels() + one("", "", "", " {k: $k}", " {k: 3}", " {s: $s}", " {k: $k, s: $s}") + ")"
	}
	condition := func(v string) string { // # is the variable
		return strings.ReplaceAll(one(
			"#:"+label(), "#:"+label()+":"+label(), "NOT #:"+label(), "(#:"+label()+" OR #:"+label()+")", "#.k = $k", "$k = #.k", "#.k = $m.k",
			"#.k = $ks[0]", "#.k IN $ks", "#.k IN [1, 2, null]", "(#.k = 1 OR #.k = $k)", "#.k > $k", "#.k >= 3 AND #.k < $k", "#.k <> $k",
			"#.s = $s", "#.s STARTS WITH 's1'", "#.s STARTS WITH $s", "#.s >= $s", "#.s IS NULL", "#.k IS NOT NULL", "#.k = #.i", "#.f = $k", "#.f > 2",
			"(#)-[:T]->()", "(#)<-[:T]-(:"+label()+")", "EXISTS { MATCH (#)-[:U]->(y) WHERE y.k = #.k }", "#.k = 2 AND #.s = $s", "id(#) >= 0",
		), "#", v)
	}
	where := func(before string, vars ...string) string {
		n := r.IntN(4)
		if n == 0 {
			return ""
		}
		cs := make([]string, n)
		for i := range cs {
			cs[i] = condition(one(vars...))
		}
		return before + strings.Join(cs, one(" AND ", " AND ", " AND ", " OR "))
	}
	v, q := "n", ""
	computed := one("#.i + 1 AS i", "#.i AS i, 1 AS one", "#.i AS i, #:"+label()+" AS l", "toString(#.i) + #.s AS i")
	if r.IntN(4) == 0 { // nothing but labels, the condition a scan is moved for
		q = "MATCH (n"
		for range 1 + r.IntN(2)*r.IntN(12) + r.IntN(3) {
			q += ":" + label()
		}
		q += ")"
		if r.IntN(6) == 0 {
			q += " USING SCAN n:" + strings.Split(strings.Trim(q, ")"), ":")[1]
		}
		q += one("", "", " WHERE n:"+label(), " WHERE n:"+label()+":"+label())
		return q + strings.ReplaceAll(one(" RETURN "+computed, " WITH "+computed+" RETURN count(*)", " RETURN #.i AS i ORDER BY i LIMIT 4", " RETURN max(#.i)"), "#", v)
	}
	switch r.IntN(10) {
	case 0, 1, 2, 3, 4:
		q = "MATCH " + node("n") + where(" WHERE ", "n")
	case 5:
		q = "MATCH " + node("n") + one("-[r:T]->", "<-[r:T]-", "-[r:T {w: $k}]->", "-[r]-", "-[r:U|T]->") + node("m") + where(" WHERE ", "n", "m")
		v = one("n", "m")
	case 6:
		q = "MATCH " + node("n") + ", " + node("m") + " WHERE n.k = m.k AND m.i < 40" + where(" AND ", "n", "m")
	case 7:
		q = "UNWIND $ks AS x MATCH " + strings.Replace(node("n"), ")", "", 1) + ") WHERE n.k = x" + where(" AND ", "n")
	case 8:
		q = "MATCH " + node("m") + " WHERE m.i < 30 OPTIONAL MATCH " + node("n") + " WHERE n.k = m.k AND n.i < 100" + where(" AND ", "n")
	case 9:
		q = "MATCH " + node("m") + " WHERE m.i < 30 MATCH (m)-[:T]->" + node("n") + where(" WHERE ", "n")
	}
	return q + strings.ReplaceAll(one(
		" RETURN #.i AS i", " RETURN #.i AS i, #.k AS k, #.s AS s", " RETURN #.i AS i, #:"+label()+" AS l", " RETURN #.i AS i ORDER BY i LIMIT 4",
		" RETURN DISTINCT #.k AS k", " RETURN count(*)", " RETURN count(#)", " RETURN count(#.k)", " RETURN sum(#.i), min(#.k), max(#.i)", " RETURN sum(#.k), avg(#.k)", " RETURN max(#.i), count(*)",
		" RETURN #.k AS k, count(*), max(#.i)", " WITH "+computed+" RETURN count(*)",
		" WITH #.i + 1 AS i ORDER BY i DESC LIMIT 3 RETURN i", " WITH # WHERE #:"+label()+" RETURN #.i AS i", " RETURN "+computed,
	), "#", v)
}

// TestScanPlansKeepTheConditions_4094 compares the engines of scanPlans4094 over one graph
// with random statements: whatever scan, seek, join or parallel plan replaces the scan of the
// first label, the rows are the same. Each statement runs with two sets of parameters, the
// second on a plan of the cache. The parallel scan of the smallest label did not test the
// first one.
func TestScanPlansKeepTheConditions_4094(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// It reads the build counters, and needs several workers.
	if !InOwnProcess(t, "GOMAXPROCS=4") {
		return
	}
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	engines := map[string]*Engine{}
	setup := NewEngine(g)
	for _, q := range []string{
		"UNWIND range(0, 239) AS i CREATE (:N {i: i, k: i % 7, s: 's' + toString(i % 13), f: CASE i % 4 WHEN 0 THEN i % 5 WHEN 1 THEN toFloat(i % 5) WHEN 2 THEN 'x' ELSE null END})",
		"MATCH (n:N) WHERE n.i % 11 = 0 REMOVE n.k", "MATCH (n:N) WHERE n.i % 9 = 0 REMOVE n.s",
		"MATCH (n:N), (m:N) WHERE m.i = (n.i * 7 + 3) % 240 CREATE (n)-[:T {w: n.i % 7}]->(m)",
		"MATCH (n:N), (m:N) WHERE m.i = (n.i * 5 + 1) % 240 AND n.i % 3 = 0 CREATE (n)-[:U]->(m)",
		"CREATE INDEX FOR (n:L1) ON (n.k)", "CREATE INDEX FOR (n:L2) ON (n.k) OPTIONS {indexType: 'btree'}",
		"CREATE INDEX FOR (n:L3) ON (n.s) OPTIONS {indexType: 'btree'}", "CREATE INDEX FOR (n:L0) ON (n.s)", "CREATE INDEX FOR ()-[r:T]-() ON (r.w)",
		"CREATE INDEX FOR (n:L4) ON (n.k) OPTIONS {indexType: 'bsi'}",
	} {
		if _, err := mem3378Drain(setup.RunAny(t.Context(), q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Each label is on a part of the nodes of its own, none on nearly all: a condition that a
	// plan loses shows. Every 24th node has them all, so long patterns still find some.
	for i := range 12 {
		q := fmt.Sprintf("MATCH (n:N) WHERE n.i %% 24 = 0 OR (n.i * %d + %d) %% 97 < %d SET n:L%d", 7+6*i, r.IntN(97), 10+r.IntN(65), i)
		if r.IntN(2) == 0 { // an entry of an index whose node has lost the label
			q += fmt.Sprintf(" WITH n WHERE n.i %% 17 = %d REMOVE n:L%d", i, i)
		}
		if _, err := mem3378Drain(setup.RunAny(t.Context(), q, nil)); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for name, o := range scanPlans4094() {
		engines[name] = NewEngineWithOptions(g, o)
	}
	params := make([]map[string]expr.Value, 2)
	for i, m := range []map[string]any{
		{"k": int64(3), "s": "s1", "ks": []any{int64(2), int64(5), int64(2)}, "m": map[string]any{"k": int64(4)}},
		{"k": 5.0, "s": "s12", "ks": []any{int64(1), nil}, "m": map[string]any{"k": nil}},
	} {
		var err error
		if params[i], err = BindParams(m); err != nil {
			t.Fatal(err)
		}
	}
	before := []uint64{parallelScanProjectBuildCount.Load(), labelIntersectBuildCount.Load(), parallelAggregateScanBuildCount.Load()}
	found, empty, failed := 0, 0, 0
	statements := []string{ // the shapes of the report, and one for each plan that must be built
		"MATCH (n:L1:L2) RETURN n.i AS i, 1 AS one", "MATCH (n:L1) WHERE n:L2 WITH n.i AS i, n:L1 AS u RETURN count(*)",
		"MATCH (n:L1:L2:L3:L4:L5:L6:L7:L8:L9) RETURN n.i AS i ORDER BY i LIMIT 4", "MATCH (n:L3) RETURN max(n.i), count(n.k)",
		"MATCH (n) RETURN n.i + 1 AS i", "MATCH (n:L4) WHERE n.k >= 2 RETURN sum(n.k), avg(n.k)",
	}
	for range testfw.AtLeast(r, 200) {
		statements = append(statements, statement4094(r))
	}
	for _, q := range statements {
		for i := range params {
			want := rows4094(t, engines["plain"], q, params[i])
			switch want {
			case "error":
				failed++
			case "", "0 \n":
				empty++
			default:
				found++
			}
			for name, e := range engines {
				// A parallel leaf over fewer rows than one worker takes runs the serial plan it
				// stands for, except under PROFILE.
				run := q
				if r.IntN(2) == 0 {
					run = "PROFILE " + q
				}
				if got := rows4094(t, e, run, params[i]); got != want {
					t.Fatalf("%s, parameters %d: %s\ngives %.1500s\nwant %.1500s", name, i, run, got, want)
				}
			}
		}
	}
	t.Logf("%d answers with rows, %d without, %d errors", found, empty, failed)
	for i, now := range []uint64{parallelScanProjectBuildCount.Load(), labelIntersectBuildCount.Load(), parallelAggregateScanBuildCount.Load()} {
		if now == before[i] {
			t.Errorf("plan %d of parallel scan, intersection and parallel aggregate was never built", i)
		}
	}
	if found < 40 || failed > found/2 {
		t.Errorf("only %d answers had rows, and %d were errors", found, failed)
	}
}

// rows4094 returns the rows of q in the order of their text, or "error".
func rows4094(t *testing.T, e *Engine, q string, params map[string]expr.Value) string {
	t.Helper()
	res, err := e.Run(t.Context(), q, params)
	if err != nil {
		if strings.Contains(err.Error(), "parse error") {
			t.Fatalf("%s: %v", q, err)
		}
		return "error"
	}
	var rows []string
	for res.Next() {
		row := ""
		rec := res.Record()
		for _, c := range res.Columns() {
			row += fmt.Sprint(rec[c], " ")
		}
		rows = append(rows, row+"\n")
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return "error"
	}
	slices.Sort(rows)
	return strings.Join(rows, "")
}
