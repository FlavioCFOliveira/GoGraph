package cypher

// expand_unread_rel.go — proving that nothing reads a hop's relationship column,
// so the Expand need not box the edge id on every row (rmp #3334).
//
// # What it saves
//
// Expand emits (src, edge, dst) per row and boxed all three into expr.Value on
// every row: 1.27 GiB allocated at N=1 on the Portal BASE profile. The source is
// now boxed once per input row ([exec.Expand]); the edge id is not boxed at all
// when this file proves the column unread, and the cell carries expr.Null.
//
// # The proof, and why it is deliberately conservative
//
// A relationship column is read by NAME (an expression, a cyphermorphism
// sibling list, a write, a projection) or by POSITION (a path builder that maps
// a pattern's chain onto the emitted triplets). The analysis therefore admits an
// Expand only when every one of these holds over the WHOLE cached plan:
//
//   - the plan holds no path-building node (NamedPath, ShortestPath,
//     ProjectEndpoints) and the Expand carries no path variable — the
//     positional readers are excluded outright;
//   - the Expand names its relationship (RelVar non-empty), takes part in no
//     cyphermorphism group (no SiblingRelVars of its own), and that name occurs
//     EXACTLY ONCE among every string reachable from the plan — the binding
//     itself. Any other occurrence, in any field of any node or expression,
//     keeps the box: an expression, another hop's sibling list, a subquery
//     body, a projection item, even an unrelated string that happens to be
//     equal.
//
// A hop that is a cyphermorphism sibling keeps the box even when it is the last
// of its group and nothing names it: a plan rewrite may rebuild the group in the
// opposite order (rmp #2165's hinted join does), and then the hop's column is
// read by a sibling the cached plan does not show.
//
// The memo is consulted only on an ordinary read build of the cached plan
// itself, with no USING hint and no reorder or anchor swap — the rewrites that
// build hops the cached plan does not contain ([buildReadPhysicalNotes]).

import (
	"reflect"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// unreadRelMemo memoises, for one cached plan, the Expand nodes whose
// relationship column nothing reads. It is safe for concurrent use: the
// analysis runs once, inside once, and the set is read-only afterwards.
type unreadRelMemo struct {
	once sync.Once
	root ir.LogicalPlan
	set  map[*ir.Expand]struct{}
}

// unread reports whether exp, a node of root, has a relationship column nothing
// reads. A root other than the one the memo was first asked about answers false.
func (m *unreadRelMemo) unread(root ir.LogicalPlan, exp *ir.Expand) bool {
	if m == nil || root == nil || exp == nil {
		return false
	}
	m.once.Do(func() {
		m.root = root
		m.set = unreadRelExpands(root)
	})
	if m.root != root {
		return false
	}
	_, ok := m.set[exp]
	return ok
}

// unreadRelWalkLimit bounds the values the analysis visits. A plan beyond it is
// not analysed and every hop keeps its box.
const unreadRelWalkLimit = 1 << 17

// unreadRelExpands returns the Expand nodes of root whose relationship column
// nothing reads, by the rules of the file comment, or nil.
func unreadRelExpands(root ir.LogicalPlan) map[*ir.Expand]struct{} {
	w := &unreadRelWalk{
		counts:  make(map[string]int),
		visited: make(map[unreadRelVisit]struct{}),
	}
	w.walk(reflect.ValueOf(root))
	if w.aborted || w.pathNode || len(w.expands) == 0 {
		return nil
	}
	var out map[*ir.Expand]struct{}
	for _, e := range w.expands {
		if e.RelVar == "" || e.PathVar != "" || len(e.SiblingRelVars) != 0 || w.counts[e.RelVar] != 1 {
			continue
		}
		if out == nil {
			out = make(map[*ir.Expand]struct{})
		}
		out[e] = struct{}{}
	}
	return out
}

// callsHostKey is the key of the answer of [planCacheEntry.callsHost] in the memo of the entry.
type callsHostKey struct{}

// callsHost reports whether the plan of entry, a subquery body included, calls a procedure or a
// function that the host supplies. The plan is walked once; one too large to walk calls them.
func (entry *planCacheEntry) callsHost() bool {
	v, ok := entry.scalarUse.refs.Load(callsHostKey{})
	if !ok {
		w := &unreadRelWalk{counts: map[string]int{}, visited: map[unreadRelVisit]struct{}{}}
		w.walk(reflect.ValueOf(entry.plan))
		v, _ = entry.scalarUse.refs.LoadOrStore(callsHostKey{}, w.host || w.aborted)
	}
	calls, _ := v.(bool)
	return calls
}

// unreadRelVisit identifies a visited pointer by address and type, so a pointer
// to a struct and a pointer to its first field are not confused.
type unreadRelVisit struct {
	ptr uintptr
	typ reflect.Type
}

// unreadRelWalk is one run of the analysis.
type unreadRelWalk struct {
	counts   map[string]int
	visited  map[unreadRelVisit]struct{}
	expands  []*ir.Expand
	steps    int
	pathNode bool
	host     bool // the plan calls a procedure or a function of the host
	aborted  bool
}

var (
	irExpandType           = reflect.TypeFor[*ir.Expand]()
	irNamedPathType        = reflect.TypeFor[*ir.NamedPath]()
	irShortestPathType     = reflect.TypeFor[*ir.ShortestPath]()
	irProjectEndpointsType = reflect.TypeFor[*ir.ProjectEndpoints]()
	irProcedureCallType    = reflect.TypeFor[*ir.ProcedureCall]()
	astCallType            = reflect.TypeFor[*ast.Call]()
	astFunctionType        = reflect.TypeFor[*ast.FunctionInvocation]()
)

// walk visits v and everything reachable from it, counting every string.
func (w *unreadRelWalk) walk(v reflect.Value) {
	if w.aborted || !v.IsValid() {
		return
	}
	w.steps++
	if w.steps > unreadRelWalkLimit {
		w.aborted = true
		return
	}
	switch v.Kind() {
	case reflect.String:
		w.counts[v.String()]++
	case reflect.Interface:
		if !v.IsNil() {
			w.walk(v.Elem())
		}
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		key := unreadRelVisit{ptr: v.Pointer(), typ: v.Type()}
		if _, seen := w.visited[key]; seen {
			return
		}
		w.visited[key] = struct{}{}
		switch v.Type() {
		case irExpandType:
			var exp *ir.Expand
			ok := false
			if v.CanInterface() {
				exp, ok = v.Interface().(*ir.Expand)
			}
			if ok {
				w.expands = append(w.expands, exp)
			} else {
				// Reached through an unexported field: it cannot be named, so it
				// cannot be admitted, and its name must not look unread.
				w.aborted = true
				return
			}
		case irNamedPathType, irShortestPathType, irProjectEndpointsType:
			w.pathNode = true
		case irProcedureCallType, astCallType:
			w.host = true
		case astFunctionType:
			w.host = w.host || v.Elem().FieldByName("Host").Bool()
		}
		w.walk(v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			w.walk(v.Field(i))
		}
	case reflect.Slice, reflect.Array:
		if !walksElems(v.Type().Elem().Kind()) {
			return
		}
		for i := 0; i < v.Len(); i++ {
			w.walk(v.Index(i))
		}
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			w.walk(it.Key())
			w.walk(it.Value())
		}
	}
}

// walksElems reports whether a slice or array of elements of kind k can hold a
// string, so a numeric array is skipped in O(1).
func walksElems(k reflect.Kind) bool {
	switch k {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128,
		reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return false
	}
	return true
}
