package main

import (
	"fmt"
	"strings"
)

// The gg namespace is out of scope of every check this tool runs.
//
// CLAUDE.md ("Skills that own an operation" and "Knowledge Graph") assigns the
// nodes labelled GG* and the relationships typed GG_* in the project's rmp
// roadmap exclusively to the gg skill. They are a separate graph that shares
// the store, not part of the curated Knowledge Graph that knowledge-model.md
// documents and this tool audits. Counting them would report every gg label
// and relationship type as an undocumented curated-KG defect.
const (
	ggLabelPrefix   = "GG"
	ggRelTypePrefix = "GG_"
)

// ggLabelColumns are the reply columns that carry node label lists, and
// ggRelTypeColumn the column that carries a relationship type. Every query this
// tool issues projects its nodes' labels under one of these names, which is
// what lets excludeGGNamespace enforce the exclusion in one place.
var ggLabelColumns = [...]string{"labels", "src", "dst"}

const ggRelTypeColumn = "type"

// isGGLabel reports whether a node label belongs to the gg namespace.
func isGGLabel(l string) bool { return strings.HasPrefix(l, ggLabelPrefix) }

// isGGRelType reports whether a relationship type belongs to the gg namespace.
func isGGRelType(t string) bool { return strings.HasPrefix(t, ggRelTypePrefix) }

// excludeGGNamespace drops, in place, every reply row that describes the gg
// namespace: a row whose label columns name any GG* label (a node bearing a gg
// label is a gg node, whatever else it carries, and an edge touching one is a
// gg edge), or whose relationship-type column names a GG_* type.
//
// A reply with rows but neither a label column nor a relationship-type column
// is rejected: it means a query was added without projecting what identifies
// the gg namespace, and such a query would count gg entities silently. Failing
// loudly is the only safe direction.
func excludeGGNamespace(r *rows) error {
	labelIdx := make([]int, 0, len(ggLabelColumns))
	for _, c := range ggLabelColumns {
		if i := r.col(c); i >= 0 {
			labelIdx = append(labelIdx, i)
		}
	}
	typeIdx := r.col(ggRelTypeColumn)
	if len(labelIdx) == 0 && typeIdx < 0 {
		if len(r.Rows) == 0 {
			return nil
		}
		return fmt.Errorf("graph reply has neither a label column (one of %q) nor a %q column to exclude the gg namespace by; columns %q",
			ggLabelColumns, ggRelTypeColumn, r.Columns)
	}
	kept := r.Rows[:0]
	for _, row := range r.Rows {
		if !ggRow(r, row, labelIdx, typeIdx) {
			kept = append(kept, row)
		}
	}
	clear(r.Rows[len(kept):])
	r.Rows = kept
	return nil
}

func ggRow(r *rows, row []any, labelIdx []int, typeIdx int) bool {
	if t, ok := r.str(row, typeIdx); ok && isGGRelType(t) {
		return true
	}
	for _, i := range labelIdx {
		for _, l := range labelList(at(row, i)) {
			if isGGLabel(l) {
				return true
			}
		}
	}
	return false
}
