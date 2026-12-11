package cypher

// pattern_verdict_memo.go — the per-statement memo of a pattern predicate's
// verdict per distinct start node (rmp #3344).
//
// Portal-base Q077 filters `MATCH (e:Entity)<-[:AWARDED_TO]-(c:Contract)` with
// `WHERE (e)<-[:AWARDED_BY]-(:Contract)`. The predicate reads only e, yet it was
// evaluated on every Expand row: 260,008 evaluations for 45,713 distinct e, each
// walking e's in-edge sources (69.8 M source visits, 4.375 s of 4.530 s). The
// verdict of such a pattern is a function of the start node alone, so on a
// statement that observes one state throughout it is computed once per distinct
// start node and reused.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// patternMemoBits sizes the direct-mapped verdict table of one pattern
// occurrence: 1<<patternMemoBits slots of 16 bytes, 16 KiB. It is the memo's
// whole bound — a key that collides evicts the slot's previous key, which is then
// recomputed on its next row, so the table never grows.
const patternMemoBits = 10

// patternMemoSlot is one cached verdict: state is 0 for an empty slot, else
// 1 + the verdict.
type patternMemoSlot struct {
	id    graph.NodeID
	state uint8
}

// patternMemo is the verdict memo of one pattern occurrence. last is the most
// recently stored verdict, which serves the common case — rows grouped by the
// start node, as an Expand produces them — without the table; the table is
// allocated only when a second distinct start node is stored, so a predicate
// evaluated for one node costs no table.
type patternMemo struct {
	keyVar string // the start node's variable, the memo key's only input
	last   patternMemoSlot
	table  *[1 << patternMemoBits]patternMemoSlot
}

// slot returns the table slot of id (Fibonacci hashing of the id).
func (m *patternMemo) slot(id graph.NodeID) *patternMemoSlot {
	return &m.table[(uint64(id)*0x9E3779B97F4A7C15)>>(64-patternMemoBits)]
}

// lookup returns the verdict stored for id, if any.
func (m *patternMemo) lookup(id graph.NodeID) (found, hit bool) {
	if m.last.state != 0 && m.last.id == id {
		return m.last.state == 2, true
	}
	if m.table != nil {
		if s := m.slot(id); s.state != 0 && s.id == id {
			return s.state == 2, true
		}
	}
	return false, false
}

// store records found as id's verdict.
func (m *patternMemo) store(id graph.NodeID, found bool) {
	st := patternMemoSlot{id: id, state: 1}
	if found {
		st.state = 2
	}
	if m.table == nil && m.last.state != 0 && m.last.id != id {
		m.table = new([1 << patternMemoBits]patternMemoSlot)
		*m.slot(m.last.id) = m.last
	}
	if m.table != nil {
		*m.slot(id) = st
	}
	m.last = st
}

// verdictMemoKey returns the memo of pp and the start node id that keys its
// verdict on row. ok is false when the verdict may not be memoised: the
// evaluator is not licensed to ([patternEvaluator.memoVerdicts]), pp reads more
// than its start node ([memoKeyVar]), or the start variable is unbound or does
// not hold a node, which the matcher answers itself.
func (pe *patternEvaluator) verdictMemoKey(pp *ast.PathPattern, row expr.RowContext) (m *patternMemo, id graph.NodeID, ok bool) {
	if !pe.memoVerdicts {
		return nil, 0, false
	}
	if pp == pe.lastMemoPP {
		m = pe.lastMemo
	} else {
		var seen bool
		if m, seen = pe.verdictMemos[pp]; !seen {
			if v, keyed := memoKeyVar(pp); keyed {
				m = &patternMemo{keyVar: v}
			}
			if pe.verdictMemos == nil {
				pe.verdictMemos = make(map[*ast.PathPattern]*patternMemo, 1)
			}
			pe.verdictMemos[pp] = m
		}
		pe.lastMemoPP, pe.lastMemo = pp, m
	}
	if m == nil {
		return nil, 0, false
	}
	v, bound := row.Get(m.keyVar)
	if !bound {
		return nil, 0, false
	}
	id, ok = nodeIDFromValue(v, pe.g.AdjList().Mapper())
	if !ok {
		return nil, 0, false
	}
	return m, id, true
}

// memoKeyVar returns the start node's variable when the verdict of pp, at one
// graph state and with one parameter map, is a function of the node that
// variable holds and of nothing else on the row:
//
//   - the start node is named (the key) and its property map is constant;
//   - no path variable and no shortest-path search;
//   - every later node and relationship is anonymous, so the pattern reads no
//     other variable of the row, and every property map on them is constant
//     (literals and parameters, [constantPropMap]);
//   - no variable-length hop, whose search charges the statement-wide traversal
//     budget ([patternEvaluator.chargeVarLen]): skipping a repeated search would
//     change when that budget is exhausted.
//
// ok is false for any other shape, which is evaluated per row as before.
func memoKeyVar(pp *ast.PathPattern) (string, bool) {
	if pp == nil || pp.Variable != nil || pp.Shortest != ast.ShortestNone || pp.Head == nil {
		return "", false
	}
	head := pp.Head.Node
	if head == nil || head.Variable == nil || !constantProps(head.Properties) {
		return "", false
	}
	hops := 0
	for el := pp.Head.Next; el != nil; el = el.Next {
		if r := el.Relationship; r != nil {
			if r.Variable != nil || r.Range != nil || !constantProps(r.Properties) {
				return "", false
			}
			hops++
		}
		if n := el.Node; n != nil && (n.Variable != nil || !constantProps(n.Properties)) {
			return "", false
		}
	}
	return *head.Variable, hops > 0
}

// constantProps reports whether a node or relationship property map evaluates
// to the same value on every row of one execution: absent, a parameter, or a
// map literal of literals and parameters.
func constantProps(e ast.Expression) bool {
	switch m := e.(type) {
	case nil:
		return true
	case *ast.Parameter:
		return true
	case *ast.MapLiteral:
		return constantPropMap(m)
	}
	return false
}
