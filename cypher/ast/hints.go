package ast

import "strings"

// Hint is a planner hint written after a MATCH or OPTIONAL MATCH pattern (rmp
// #2165): USING INDEX [SEEK] v:L(p), USING SCAN v:L or USING JOIN ON v, ….
// It is a closed interface; the implementations are [*IndexHint], [*ScanHint]
// and [*JoinHint]. A hint selects among result-identical plans and never
// changes a result.
type Hint interface {
	Node
	hintNode()
}

// IndexHint is USING INDEX [SEEK] Var:LabelOrType(Property). The entity of Var
// in the hinted pattern decides whether LabelOrType names a node label or a
// relationship type.
type IndexHint struct {
	Var         string
	LabelOrType string
	Property    string
	Pos         Position
	// Seek is true for USING INDEX SEEK, which refuses a scan-shaped use of the
	// index.
	Seek bool
}

func (*IndexHint) astNode()  {}
func (*IndexHint) hintNode() {}

// String returns the hint.
func (h *IndexHint) String() string {
	seek := ""
	if h.Seek {
		seek = "SEEK "
	}
	return "USING INDEX " + seek + quoteName(h.Var) + ":" + quoteName(h.LabelOrType) + "(" + quoteName(h.Property) + ")"
}

// ScanHint is USING SCAN Var:LabelOrType.
type ScanHint struct {
	Var         string
	LabelOrType string
	Pos         Position
}

func (*ScanHint) astNode()  {}
func (*ScanHint) hintNode() {}

// String returns the hint.
func (h *ScanHint) String() string {
	return "USING SCAN " + quoteName(h.Var) + ":" + quoteName(h.LabelOrType)
}

// JoinHint is USING JOIN ON Vars[0], Vars[1], ….
type JoinHint struct {
	Vars []string
	Pos  Position
}

func (*JoinHint) astNode()  {}
func (*JoinHint) hintNode() {}

// String returns the hint.
func (h *JoinHint) String() string {
	names := make([]string, len(h.Vars))
	for i, v := range h.Vars {
		names[i] = quoteName(v)
	}
	return "USING JOIN ON " + strings.Join(names, ", ")
}

// hintsString renders hints with a leading space each, or "".
func hintsString(hs []Hint) string {
	var b strings.Builder
	for _, h := range hs {
		b.WriteByte(' ')
		b.WriteString(h.String())
	}
	return b.String()
}
