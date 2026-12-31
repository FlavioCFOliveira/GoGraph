package cypher

// node_in_list_4233_test.go — `n IN list` compares nodes by their ids and builds no node for it
// (rmp #4233).
//
// Layer: short.

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestInUsesIDsOnly_4233 pins what the analysis says of the operands of IN.
func TestInUsesIDsOnly_4233(t *testing.T) {
	testfw.Begin(t)
	type use struct{ whole, idOnly, identity bool }
	id := use{idOnly: true, identity: true}
	for src, want := range map[string]map[string]use{
		"a IN [b, c]":                        {"a": id, "b": id, "c": id},
		"a IN b":                             {"a": id, "b": {whole: true}},
		"a IN [b, 1, null, {x: c}]":          {"a": id, "b": id, "c": {whole: true}},
		"a IN tail([b, c])":                  {"a": id, "b": {whole: true}, "c": {whole: true}},
		"[a] IN [[b]]":                       {"a": {whole: true}, "b": {whole: true}},
		"a IN [b] AND properties(a) = {}":    {"a": {whole: true, idOnly: true}, "b": id},
		"NOT a IN [b] OR a.v = 1 AND c <> b": {"a": {idOnly: true}, "b": id, "c": id},
	} {
		uses, bail := analyseNodeScalarUse(whereExpr(t, src))
		if bail || len(uses) != len(want) {
			t.Errorf("%s: %d variables, bail %v", src, len(uses), bail)
			continue
		}
		for name, w := range want {
			if u := uses[name]; u == nil || (use{u.needsWholeNode, u.needsIDOnly, u.identityOnly()}) != w {
				t.Errorf("%s: %s is %+v, want %+v", src, name, u, w)
			}
		}
	}
}

// TestInComparesNodes_4233 checks the answers of IN for what a list can hold beside nodes.
func TestInComparesNodes_4233(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	const yes, no, null = "[[expr.BoolValue:true]]", "[[expr.BoolValue:false]]", "[[expr.nullValue:null]]"
	const two = "MATCH (n:L {a: 1}), (o:L {a: 2}) "
	for _, tc := range []struct{ q, want string }{
		{two + "RETURN n IN [o, n] AS v", yes},
		{two + "RETURN n IN [o] AS v", no},
		{two + "RETURN n IN [o, null] AS v", null},
		{two + "RETURN n IN [n, null] AS v", yes},
		{two + "RETURN n IN [null] AS v", null},
		{two + "RETURN n IN [] AS v", no},
		{two + "RETURN null IN [n] AS v", null},
		{two + "RETURN n IN [{a: 1}, 'x', id(n), id(n) + 0.0, [n]] AS v", no},
		{two + "RETURN n IN [n.a, properties(n)] AS v", no},
		{two + "WITH n, collect(o) AS l RETURN n IN l AS v", no},
		{two + "WITH n, collect(o) + [n] AS l RETURN n IN l AS v", yes},
		{two + "WITH n, id(n) AS o RETURN n IN [o] AS v", no},
		{two + "WITH id(n) AS n, o RETURN n IN [o] AS v", no},
		{two + "WITH id(n) AS n, id(n) AS m RETURN n IN [m] AS v", yes},
		{two + "RETURN [n] IN [[n]] AS v", yes},
		{two + "OPTIONAL MATCH (n)-[:NONE]->(m) RETURN m IN [n] AS v", null},
		{two + "OPTIONAL MATCH (n)-[:NONE]->(m) RETURN n IN [m] AS v", null},
		{"MATCH (n:L {a: 1})-[r:R]->(:M {a: 1}), (n)-[s:R]->(:M {a: 2}) RETURN r IN [s, r] AS v", yes},
		{"MATCH (n:L {a: 1})-[r:R]->(:M {a: 1}), (n)-[s:R]->(:M {a: 2}) RETURN r IN [s, n, id(r)] AS v", no},
		{"MATCH p = (:L {a: 1})-[:R]->(:M {a: 1}) RETURN p IN [p] AS v", yes},
		// As conditions, which bind their nodes another way.
		{two + "WITH n, o WHERE n IN [o, n] RETURN n.a = 1 AS v", yes},
		{two + "WITH n, o WHERE n IN [o, null] RETURN n.a AS v", "[]"},
		{two + "WITH n, o WHERE NOT n IN [o, {a: 1}, id(n)] RETURN n.a = 1 AS v", yes},
		{two + "WITH n, o, id(n) AS i WHERE n IN [i] RETURN n.a AS v", "[]"},
		{two + "WITH o, id(n) AS i, n AS m WHERE i IN [m, o] RETURN i AS v", "[]"},
		// A deleted node keeps its identity.
		{"CREATE (n:Gone), (o:Gone) DELETE n, o RETURN n IN [o, n] AS v", yes},
		{"CREATE (n:Gone), (o:Gone) DELETE n, o RETURN n IN [o] AS v", no},
		{"CREATE (n:Gone), (o:Gone) DELETE n, o WITH n, o, 1 AS x WHERE n IN [o, n] RETURN x = 1 AS v", yes},
	} {
		got, err := rows4171(t.Context(), e, tc.q)
		if err != nil || fmt.Sprint(got) != tc.want {
			t.Errorf("%s:\n got  %v (%v)\n want %s", tc.q, got, err, tc.want)
		}
	}
}

// TestInBuildsNoNode_4233: a filter `n IN list` reads no node beside the scan, and its
// allocations do not follow the number of rows. A list that the filter itself writes is a new value
// for each row: its elements and its header, and nothing else.
func TestInBuildsNoNode_4233(t *testing.T) {
	testfw.Begin(t)
	const few, many = 200, 1800
	queries := map[string]float64{ // with the objects for each row
		"MATCH (h:Hub) WITH collect(h) AS l MATCH (n:S) WHERE n IN l RETURN count(n) AS v": 0,
		"MATCH (h:Hub) MATCH (n:S) WHERE n IN [h, null] RETURN count(n) AS v":              2,
	}
	allocs := map[string][]float64{}
	for _, n := range []int{few, many} {
		e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
		seed4218(t, e, n)
		c := countNodeReads(t, e)
		for q := range queries {
			c.reset()
			run := func() {
				if rows, err := rows4171(t.Context(), e, q); err != nil || fmt.Sprint(rows) != "[[expr.IntegerValue:0]]" {
					t.Fatalf("%s: %v (%v)", q, rows, err)
				}
			}
			run()
			// The property maps of nodes are made from whole reads that no scan has handed on.
			if read := c.whole.Load() - c.handed.Load(); read > 1 {
				t.Errorf("%s: %d nodes read for their ids", q, read)
			}
			if !raceOn { // the race detector drops what a pool is given
				allocs[q] = append(allocs[q], testing.AllocsPerRun(20, run))
			}
		}
	}
	for q, a := range allocs {
		if perRow := (a[1] - a[0]) / (many - few); perRow > queries[q]+0.1 {
			t.Errorf("%s: %.2f objects for each row, want %v (%v)", q, perRow, queries[q], a)
		}
	}
}
