package cyphergen

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// scope_run.go — compares an engine with the evaluator on one statement.

// ScopeRunner runs statements on an engine that holds one ScopeGraph and
// converts the answers to the evaluator's domain.
type ScopeRunner interface {
	// RunScope runs q. For a statement that writes, it returns the property w of
	// every node and relationship that has one afterwards, and undoes the writes.
	RunScope(q *ScopeQuery) (cols []string, rows [][]any, written map[any]int64, err error)
}

// ScopeFailure is a disagreement with the evaluator. Kind is accepted, error, rows
// or writes.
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
	if err != nil {
		return nil, true
	}
	cols, rows, written, err := r.RunScope(q)
	return want.Judge(cols, rows, written, err), false
}

// Judge compares an engine's answer with w, and returns nil when they agree.
func (w *ScopeResult) Judge(cols []string, rows [][]any, written map[any]int64, err error) *ScopeFailure {
	if err != nil {
		return &ScopeFailure{Kind: "error", Got: err.Error(), Want: renderScopeRows(w.Rows.Data)}
	}
	if w.Star {
		cols, rows = sortColumns(cols, rows)
	}
	if err := CompareRows(&w.Rows, cols, rows); err != nil {
		return &ScopeFailure{Kind: "rows", Got: renderScopeRows(rows), Want: renderScopeRows(w.Rows.Data)}
	}
	if !maps.Equal(written, w.Written) {
		return &ScopeFailure{Kind: "writes", Got: fmt.Sprint("w = ", written), Want: fmt.Sprint("w = ", w.Written)}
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
