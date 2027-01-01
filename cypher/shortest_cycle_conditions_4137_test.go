package cypher

// shortest_cycle_conditions_4137_test.go — a shortest path from a node back to itself with a
// condition on its elements lists no trails (rmp #4137), and slices of other values raise an
// error (rmp #4138). The search is compared with a filter over all trails in
// internal/testfw/algo/cypherpaths.

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestShortestCycleConditions4137(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, "UNWIND range(1, 30) AS i CREATE (:N {i: i, k: 1})")
	runWrite(t, e, "MATCH (a:N), (b:N) WHERE a.i < b.i CREATE (a)-[:R {w: 1}]->(b)")
	runWrite(t, e, "MATCH (a:N {i: 1}) CREATE (a)-[:S {w: 1}]->(c:C {k: 1})-[:S {w: 1}]->(:C {k: 1})-[:S {w: 1}]->(a), (c)-[:S {w: 0}]->(a)")
	const one = "MATCH (a:N {i: 1}) MATCH p = "
	for _, c := range []struct{ query, want string }{
		{one + "shortestPath((a)-[:R*1..]->(a)) WHERE all(x IN nodes(p) WHERE x.k > 0) RETURN length(p)", ""},
		{one + "allShortestPaths((a)-[:R*1..]->(a)) WHERE all(x IN nodes(p) WHERE x.k > 0) RETURN length(p)", ""},
		{one + "shortestPath((a)-[:R*1..]->(a)) WHERE none(r IN relationships(p) WHERE r.w = 0) RETURN length(p)", ""},
		{one + "allShortestPaths((a)<-[r:R*]-(a)) WHERE none(x IN r WHERE x.w = 0) RETURN length(p)", ""},
		{"MATCH (a:N {i: 1}) OPTIONAL MATCH p = shortestPath((a)-[:R*]->(a)) WHERE all(x IN nodes(p) WHERE x.k > 0) RETURN length(p)", "null"},
		// Many pairs, one of them a node with itself.
		{"MATCH (a:N {i: 1}), (b:N) MATCH p = shortestPath((a)-[:R*1..]->(b)) WHERE all(x IN nodes(p) WHERE x.k > 0) RETURN length(p), count(*)", "1 | 29"},
		// A cycle that the conditions admit, and a shorter one that they refuse.
		{one + "shortestPath((a)-[*1..]->(a)) WHERE all(x IN nodes(p) WHERE x.k > 0) RETURN length(p)", "2"},
		{one + "shortestPath((a)-[*1..]->(a)) WHERE all(r IN relationships(p) WHERE r.w > 0) RETURN length(p)", "3"},
		{one + "allShortestPaths((a)-[:S*1..]-(a)) WHERE all(r IN relationships(p) WHERE r.w > 0) RETURN length(p)", "3;3"},
		{one + "allShortestPaths((a)-[:S*1..]-(a)) WHERE all(x IN nodes(p) WHERE x.k > 0) RETURN length(p)", "2;2"},
		{one + "shortestPath((a)-[:S*1..2]->(a)) WHERE all(r IN relationships(p) WHERE r.w > 0) RETURN length(p)", ""},
		{one + "shortestPath((a)-[:S*0..]->(a)) WHERE all(x IN nodes(p) WHERE x.k > 0) RETURN length(p)", "0"},
		{one + "shortestPath((a)-[:S*0..]->(a)) WHERE all(x IN nodes(p) WHERE x.k > 1) RETURN length(p)", ""},
		// A condition on the whole path beside one on its elements.
		{one + "shortestPath((a)-[:S*1..]->(a)) WHERE all(x IN nodes(p) WHERE x.k > 0) AND length(p) > 2 RETURN length(p)", "3"},
		{one + "shortestPath((a)-[:S*1..]->(a)) WHERE any(r IN relationships(p) WHERE r.w = 0) RETURN length(p)", "2"},
	} {
		if got, _ := pmRun(t, e, c.query); strings.Join(got, ";") != c.want {
			t.Errorf("%s\n got %v\nwant %s", c.query, got, c.want)
		}
	}
}

func TestSliceTypes4138(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, "CREATE (:A {s: 'abc', f: 0.5, i: 1, l: [1, 2]})")
	for _, q := range []string{
		"RETURN 'abc'[0..1]", "RETURN [1, 2]['a'..2]", "MATCH (a:A) RETURN a[0..1]", // refused at once
		"MATCH (a:A) RETURN a.s[0..1]", "MATCH (a:A) RETURN a.l[a.f..]", "MATCH (a:A) RETURN a.l[..a.s]",
		"MATCH (a:A) WHERE a.i[0..1] IS NULL RETURN a", "RETURN properties({a: 1})[0..1]",
	} {
		res, err := e.Run(context.Background(), q, nil)
		if err == nil {
			for res.Next() { // drain
			}
			err = res.Err()
			_ = res.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
			t.Errorf("%s: error %v, want InvalidArgumentType", q, err)
		}
	}
	if got, _ := pmRun(t, e, "MATCH (a:A) RETURN size(a.l[0..a.i]), a.none[0..1], a.l[a.none..], a.l[..a.none]"); !slices.Equal(got, []string{"1 | null | null | null"}) {
		t.Errorf("slices of the right types and of null: %v", got)
	}
}
