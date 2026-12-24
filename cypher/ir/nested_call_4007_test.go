package ir

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestNestedCallsPlanWithinTheirParse pins the time to plan a CALL inside a CALL against
// the time to parse its levels one by one, which any load of the machine changes alike. The
// parser refuses so many levels in one text (rmp #4043), so the test puts the tree together. The names each body
// reads were collected again for every body around it, at every level: the work grew with
// the fourth power of the depth, and took a hundred times the parse at 120 levels.
func TestNestedCallsPlanWithinTheirParse(t *testing.T) {
	testfw.Begin(t)
	for name, c := range map[string][3]string{
		"read":  {"CALL { ", "RETURN 1 AS x", " } RETURN x"},
		"write": {"CALL { ", "CREATE (a) RETURN a", " } WITH a RETURN a"},
	} {
		const depth = 120
		parse, plan := time.Hour, time.Hour
		for range 3 {
			start := time.Now()
			q := nestedCalls(t, depth, c)
			parse = min(parse, time.Since(start))
			start = time.Now()
			if _, err := FromAST(q); err != nil {
				t.Fatal(err)
			}
			plan = min(plan, time.Since(start))
		}
		t.Logf("%s: parse %v, plan %v", name, parse, plan)
		if plan > 25*parse {
			t.Errorf("%s: %d levels take %v to plan and %v to parse", name, depth, plan, parse)
		}
	}
}

// nestedCalls returns the tree of c[1] in depth calls, each c[0] before and c[2] after it.
func nestedCalls(t *testing.T, depth int, c [3]string) ast.Query {
	t.Helper()
	var q ast.Query
	for range depth {
		outer, err := parser.Parse(c[0] + c[1] + c[2])
		if err != nil {
			t.Fatal(err)
		}
		if q != nil {
			for n := range ast.Walk(outer) {
				if call, ok := n.(*ast.CallSubquery); ok {
					call.Query = q
					break
				}
			}
		}
		q = outer
	}
	return q
}

// boundInByBody is [boundIn] before rmp #4007: it collects the names of each body on its
// own.
func boundInByBody(n ast.Node, bound func(string) bool) func(string) bool {
	other := make(map[string]struct{})
	for x := range ast.Walk(n) {
		if cs, ok := x.(*ast.CallSubquery); ok {
			for _, b := range ast.QueryBranches(cs.Query) {
				kept := namesThrough(b)
				for name := range mentionedNames(b) {
					if !slices.Contains(kept, name) {
						other[name] = struct{}{}
					}
				}
			}
		}
	}
	return func(name string) bool {
		_, isOther := other[name]
		return !isOther && bound(name)
	}
}

// TestBoundInAgreesWithItsDefinition compares the one walk of boundIn with a walk for
// each body, on random nestings of CALL.
func TestBoundInAgreesWithItsDefinition(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	names := []string{"a", "b", "c", "d"}
	var body func(depth int) string
	body = func(depth int) string {
		var s strings.Builder
		if r.IntN(3) > 0 {
			s.WriteString("WITH " + strings.Join(names[:1+r.IntN(len(names))], ", ") + " ")
		}
		for range r.IntN(3) {
			switch r.IntN(5) {
			case 0:
				s.WriteString("MATCH (" + testfw.Pick(r, names) + ")-[]->(" + testfw.Pick(r, names) + ") ")
			case 1:
				s.WriteString("WITH " + testfw.Pick(r, names) + " ")
			case 2:
				s.WriteString("WITH " + testfw.Pick(r, names) + " AS " + testfw.Pick(r, names) + " ")
			case 3:
				s.WriteString("UNWIND " + testfw.Pick(r, names) + " AS e ")
			default:
				if depth > 0 {
					s.WriteString("CALL { " + body(depth-1) + " } ")
				}
			}
		}
		s.WriteString("RETURN " + testfw.Pick(r, names) + " AS r")
		if depth > 0 && r.IntN(4) == 0 {
			s.WriteString(" UNION RETURN " + testfw.Pick(r, names) + " AS r")
		}
		return s.String()
	}
	differ, all := 0, func(string) bool { return true }
	for range testfw.AtLeast(r, 400) {
		text := "WITH 1 AS a, 2 AS b, 3 AS c, 4 AS d CALL { " + body(4) + " } RETURN 1"
		q, err := parser.Parse(text)
		if err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		got, want := boundIn(q, all), boundInByBody(q, all)
		for _, name := range append(names, "e", "r") {
			if got(name) != want(name) {
				t.Errorf("%s: %s bound %v, want %v", text, name, got(name), want(name))
			}
			if !want(name) {
				differ++
			}
		}
	}
	if differ == 0 {
		t.Error("every name keeps its meaning in every query: the comparison proves nothing")
	}
}
