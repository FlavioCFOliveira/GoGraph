package cyphergen

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// scope_run.go — compares an engine with the evaluator on one statement.

// ScopeRunner runs statements on an engine that holds one ScopeGraph and
// converts the answers to the evaluator's domain.
type ScopeRunner interface {
	// RunScope runs q. For a statement that writes, it returns the graph as it is
	// afterwards, and undoes the writes.
	RunScope(q *ScopeQuery) (cols []string, rows [][]any, state *ScopeGraph, err error)
}

// ScopeFailure is a disagreement with the evaluator. Kind is accepted, error, rows
// or graph.
type ScopeFailure struct{ Kind, Got, Want string }

// CompareScope runs q on r and compares the answer with the evaluator's over g.
// skipped reports a statement whose answer openCypher leaves open.
func CompareScope(q *ScopeQuery, g *ScopeGraph, r ScopeRunner) (fail *ScopeFailure, skipped bool) {
	if q.Undefined() {
		_, rows, _, err := r.RunScope(q)
		if err == nil {
			return &ScopeFailure{Kind: "accepted", Got: fmt.Sprintf("accepted, %d rows", len(rows)), Want: "an UndefinedVariable error"}, false
		}
		return nil, false
	}
	want, err := q.Eval(g)
	if errors.Is(err, errScopeFails) {
		if _, rows, _, gerr := r.RunScope(q); gerr == nil {
			if shapes, _, _ := q.check(); shapes["number-as-entity"] && len(rows) == 0 {
				return nil, true // the engine need not have reached the number
			}
			return &ScopeFailure{Kind: "accepted", Got: fmt.Sprintf("accepted, %d rows", len(rows)), Want: "an error: " + err.Error()}, false
		}
		return nil, false
	}
	if err != nil {
		return nil, true
	}
	cols, rows, state, err := r.RunScope(q)
	if err != nil && want.Unreached {
		return nil, true
	}
	if fail = want.Judge(cols, rows, state, err); fail != nil && err == nil && q.dependsOnOrder(g, want) {
		return nil, true
	}
	return fail, false
}

// Judge compares an engine's answer with w, and returns nil when they agree.
func (w *ScopeResult) Judge(cols []string, rows [][]any, state *ScopeGraph, err error) *ScopeFailure {
	if err != nil {
		return &ScopeFailure{Kind: "error", Got: err.Error(), Want: renderScopeRows(w.Rows.Data)}
	}
	if w.Star {
		cols, rows = sortColumns(cols, rows)
	}
	want := w.Rows
	var left, right []string
	if w.Final != nil && state != nil {
		names, content := nameEntities(w.Before, w.Final)
		want.Data, left = names.renameRows(want.Data), content
		names, content = nameEntities(w.Before, state)
		rows, right = names.renameRows(rows), content
	}
	if err := CompareRows(&want, cols, rows); err != nil {
		return &ScopeFailure{Kind: "rows", Got: renderScopeRows(rows), Want: renderScopeRows(want.Data)}
	}
	if !slices.Equal(left, right) {
		return &ScopeFailure{Kind: "graph", Got: strings.Join(difference(right, left), "; "), Want: strings.Join(difference(left, right), "; ")}
	}
	return nil
}

func sortColumns(cols []string, rows [][]any) (names []string, data [][]any) {
	perm := make([]int, len(cols))
	for i := range perm {
		perm[i] = i
	}
	slices.SortFunc(perm, func(a, b int) int { return strings.Compare(cols[a], cols[b]) })
	for _, p := range perm {
		names = append(names, cols[p])
	}
	for _, r := range rows {
		c := make([]any, len(r))
		for j, p := range perm {
			c[j] = r[p]
		}
		data = append(data, c)
	}
	return names, data
}

func renderScopeRows(rows [][]any) string {
	const show = 6
	parts := make([]string, 0, show+1)
	for i, r := range rows {
		if i == show {
			parts = append(parts, fmt.Sprintf("… %d rows", len(rows)))
			break
		}
		parts = append(parts, renderRow(r))
	}
	return "{" + strings.Join(parts, "; ") + "}"
}

// difference returns the elements of the sorted list a that the sorted list b does
// not hold.
func difference(a, b []string) []string {
	var out []string
	for _, x := range a {
		for len(b) > 0 && b[0] < x {
			b = b[1:]
		}
		if len(b) > 0 && b[0] == x {
			b = b[1:]
			continue
		}
		out = append(out, x)
	}
	return out
}
