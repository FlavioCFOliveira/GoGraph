package ast_test

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestLongLists_4131 prints every node that holds a list, with n parts: the text is the one written
// by hand here, and the memory follows n. Joined with +=, 4,000 parts took 40 to 160 MB.
func TestLongLists_4131(t *testing.T) {
	testfw.Begin(t)
	v := func(name string) ast.Expression { return &ast.Variable{Name: name} }
	a := "a"
	for _, n := range []int{0, 1, 2, 3, 4000} {
		names, vars := make([]string, n), make([]ast.Expression, n)
		items, keys := make([]*ast.ProjectionItem, n), make([]*ast.SortItem, n)
		alts, hops := make([]*ast.CaseAlternative, n), &ast.PathElement{Node: &ast.NodePattern{Variable: &a}}
		tail := hops
		for i := range n {
			names[i] = "x y" + strconv.Itoa(i) // a name that Print quotes
			vars[i] = v(names[i])
			items[i], keys[i] = &ast.ProjectionItem{Expr: vars[i]}, &ast.SortItem{Expr: vars[i], Descending: i%2 == 0}
			alts[i] = &ast.CaseAlternative{Condition: vars[i], Consequent: vars[i]}
			tail.Next = &ast.PathElement{Node: &ast.NodePattern{}, Relationship: &ast.RelationshipPattern{Types: names[i : i+1]}}
			tail = tail.Next
		}
		// list joins the names, each as part says, with sep between them.
		list := func(quote, sep string, part func(i int, name string) string) string {
			parts := make([]string, n)
			for i, name := range names {
				parts[i] = part(i, quote+name+quote)
			}
			return strings.Join(parts, sep)
		}
		plain := func(_ int, name string) string { return name }
		lead := func(before, text string) string { // before a list that is not empty
			if n == 0 {
				return ""
			}
			return before + text
		}
		order := func(i int, name string) string { return name + []string{" DESC", " ASC"}[i%2] }
		types := func(dir ast.RelDirection) *ast.RelationshipPattern {
			two := int64(2)
			return &ast.RelationshipPattern{Variable: &a, Types: names, Direction: dir, Properties: v("m"), Range: &ast.RangeQuantifier{Min: &two}}
		}
		path := func(r *ast.RelationshipPattern) *ast.PathPattern {
			return &ast.PathPattern{Head: &ast.PathElement{Node: &ast.NodePattern{Labels: names}, Next: &ast.PathElement{Relationship: r, Node: &ast.NodePattern{}}}}
		}
		for _, c := range []struct {
			name string
			node fmt.Stringer
			// print is a statement that holds node, nil when Print has no text of its own for it.
			print ast.Query
			// want is the text for a quote around each name; pre and post are around it in print.
			want      func(q string) string
			pre, post string
		}{
			{"outgoing types", path(types(ast.RelDirectionOutgoing)), match(path(types(ast.RelDirectionOutgoing))), func(q string) string {
				return "(" + lead(":", list(q, ":", plain)) + ")-[a" + lead(":", list(q, "|", plain)) + "*2.. m]->()"
			}, "MATCH ", ""},
			{"incoming types", path(types(ast.RelDirectionIncoming)), match(path(types(ast.RelDirectionIncoming))), func(q string) string {
				return "(" + lead(":", list(q, ":", plain)) + ")<-[a" + lead(":", list(q, "|", plain)) + "*2.. m]-()"
			}, "MATCH ", ""},
			{"undirected types", path(types(ast.RelDirectionNone)), match(path(types(ast.RelDirectionNone))), func(q string) string {
				return "(" + lead(":", list(q, ":", plain)) + ")-[a" + lead(":", list(q, "|", plain)) + "*2.. m]-()"
			}, "MATCH ", ""},
			{"hops", &ast.PathPattern{Variable: &a, Head: hops, Shortest: ast.ShortestAll}, match(&ast.PathPattern{Variable: &a, Head: hops, Shortest: ast.ShortestAll}), func(q string) string {
				return "a = allShortestPaths((a)" + list(q, "", func(_ int, name string) string { return "-[:" + name + "]-()" }) + ")"
			}, "MATCH ", ""},
			{"projection", &ast.Projection{Distinct: true, All: true, Items: items, OrderBy: keys, Skip: v("s"), Limit: v("l")},
				&ast.SingleQuery{Return: &ast.Return{Projection: &ast.Projection{Distinct: true, All: true, Items: items, OrderBy: keys, Skip: v("s"), Limit: v("l")}}}, func(q string) string {
					return "DISTINCT *" + lead(", ", list(q, ", ", plain)) + lead(" ORDER BY ", list(q, ", ", order)) + " SKIP s LIMIT l"
				}, "RETURN ", ""},
			{"set labels", &ast.SetItem{Target: v("a"), Labels: names, Operator: "=", Value: v("a")},
				update(&ast.Set{Items: []*ast.SetItem{{Target: v("a"), Labels: names, Operator: "=", Value: v("a")}}}), func(q string) string {
					return "a" + lead(":", list(q, ":", plain)) + map[bool]string{true: " = a"}[n == 0]
				}, "SET ", ""},
			{"remove labels", &ast.RemoveItem{Target: v("a"), Labels: names}, update(&ast.Remove{Items: []*ast.RemoveItem{{Target: v("a"), Labels: names}}}), func(q string) string {
				return "a" + lead(":", list(q, ":", plain))
			}, "REMOVE ", ""},
			{"label test", &ast.LabelPredicate{Receiver: v("a"), Labels: names}, returns(&ast.LabelPredicate{Receiver: v("a"), Labels: names}), func(q string) string {
				return "(a" + lead(":", list(q, ":", plain)) + ")"
			}, "RETURN ", ""},
			{"case", &ast.CaseExpression{Subject: v("a"), Alternatives: alts, ElseExpr: v("b")}, returns(&ast.CaseExpression{Subject: v("a"), Alternatives: alts, ElseExpr: v("b")}), func(q string) string {
				return "CASE a" + list(q, "", func(_ int, name string) string { return " WHEN " + name + " THEN " + name }) + " ELSE b END"
			}, "RETURN ", ""},
		} {
			if got, want := c.node.String(), c.want(""); got != want {
				t.Errorf("%s, %d parts: String gives %.200q, want %.200q", c.name, n, got, want)
			}
			if got, want := ast.Print(c.print), c.pre+c.want("`")+c.post; got != want {
				t.Errorf("%s, %d parts: Print gives %.200q, want %.200q", c.name, n, got, want)
			}
			if n < 1000 {
				continue
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			_, _ = c.node.String(), ast.Print(c.print)
			runtime.ReadMemStats(&after)
			if kb := (after.TotalAlloc - before.TotalAlloc) >> 10; kb > 8<<10 {
				t.Errorf("%s: %d parts take %d KB", c.name, n, kb)
			}
		}
	}
}

func match(p *ast.PathPattern) ast.Query {
	return &ast.SingleQuery{ReadingClauses: []ast.ReadingClause{&ast.Match{Pattern: &ast.Pattern{Paths: []*ast.PathPattern{p}}}}}
}

func update(c ast.UpdatingClause) ast.Query {
	return &ast.SingleQuery{UpdatingClauses: []ast.UpdatingClause{c}}
}

func returns(e ast.Expression) ast.Query {
	return &ast.SingleQuery{Return: &ast.Return{Projection: &ast.Projection{Items: []*ast.ProjectionItem{{Expr: e}}}}}
}
