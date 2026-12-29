package cypher

// collect_id_carry.go — carrying the nodes of a collected list as ids
// (rmp #3335).
//
// # What it saves
//
// `collect(c)` and a pattern comprehension `[(e)<--(c) | c]` built every node of
// the list whole — every property copied into a map, every label — although the
// statements that build them usually read the list only through `size(cs)` or
// unwind it to read one property of each element. On the Portal BASE catalogue
// that was 713 MiB on Q019, 687 MiB on Q060, 581 MiB on Q055, 553 MiB on Q059,
// 457 MiB on Q067 (collect) and 649 MiB on Q044 (a comprehension measured with
// size()), at N=1 (q-head-prof/n1/allocs).
//
// # When the ids are carried
//
// The list holds the raw cells of the collected column instead of the
// materialised nodes when the statement is a read at a pinned snapshot
// ([buildOpts.pinnedRead], the condition rmp #3326 carries a node by id under)
// and the list is read ONLY by:
//
//   - `size(list)`, which counts elements and reads none of them; and
//   - `UNWIND list AS x`, for a collect() list whose argument is a plain node
//     binding: the element column x is then a NODE column — it takes no scalar
//     fact — so every reader of x materialises the id exactly as it materialises
//     the id of a MATCH-bound node, at the same snapshot, and only for the rows
//     that read it. rmp #3326 rejected carrying ids into collect() lists because
//     the UNWIND element column is a scalar pass-through column, which would have
//     forwarded the id as an integer; that registration is what changes here.
//
// A comprehension's list is carried only when size() is its only reader.
//
// # The proof, and why it is conservative
//
// The analysis is the one rmp #3334 uses for unread relationship columns
// ([unreadRelExpands]): every string reachable from the cached plan is counted,
// and the list's name must occur only at its binding (the aggregate's output
// name, the comprehension's collect variable), as the argument of a size()
// call, as the list of an UNWIND, among the variables an Argument leaf
// injects, or as the item the aggregation's own WITH re-projects under the
// aggregate call (`cs = collect(c)`), which reads the column as it is. Any other
// occurrence — a projection that forwards the list by name, RETURN,
// reduce(), a list comprehension, an index, a subquery body, an unrelated equal
// string — keeps the list out of the id form (a collect() list of a plain node
// then holds detached lazy nodes instead, rmp #3339, lazy_node_list.go; any
// other list is built whole). AST nodes are visited at every occurrence, so a
// shared subtree is counted as often as it is read.
//
// Distinctness is unchanged: collect(DISTINCT c) compares ids where it compared
// nodes, and [expr.Equivalent] compares a node by its id, as count(DISTINCT c)
// already relies on (rmp #2732).

import (
	"reflect"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// idListMemo memoises, for one cached plan, the collected lists that may carry
// node ids. It is safe for concurrent use: the analysis runs once, inside once,
// and the result is read-only afterwards.
type idListMemo struct {
	once   sync.Once
	root   ir.LogicalPlan
	result idListResult
}

// idListResult is the answer of [analyseIDLists] for one plan.
type idListResult struct {
	// collects maps the output name of a collect(<variable>) aggregate whose
	// list may carry ids to whether an UNWIND reads the list.
	collects map[string]bool
	// rollups holds the inner projections of the pattern comprehensions whose
	// list may carry ids.
	rollups map[*ir.Projection]struct{}
}

// analysed returns the memo's result for root, or the zero result when root is
// not the plan the memo was first asked about.
func (m *idListMemo) analysed(root ir.LogicalPlan) idListResult {
	if m == nil || root == nil {
		return idListResult{}
	}
	m.once.Do(func() {
		m.root = root
		m.result = analyseIDLists(root)
	})
	if m.root != root {
		return idListResult{}
	}
	return m.result
}

// collectCarriesIDs reports whether the collect() aggregate named out may put
// the raw cells of its argument in its list, and whether an UNWIND reads it.
func (b *buildOpts) collectCarriesIDs(out string) (carried, unwound bool) {
	if b == nil || !b.pinnedRead || b.idListMemo == nil {
		return false, false
	}
	unwound, carried = b.idListMemo.analysed(b.idListRoot).collects[out]
	return carried, unwound
}

// rollUpCarriesIDs reports whether the inner projection p of a pattern
// comprehension may emit its node as an id.
func (b *buildOpts) rollUpCarriesIDs(p *ir.Projection) bool {
	if b == nil || !b.pinnedRead || b.idListMemo == nil {
		return false
	}
	_, ok := b.idListMemo.analysed(b.idListRoot).rollups[p]
	return ok
}

// markIDElementList records that the list named name holds node ids, so an
// UNWIND of it binds a node column. Called by the serial build of the collect()
// aggregate only, on the building goroutine.
func (b *buildOpts) markIDElementList(name string) {
	if b.idElementLists == nil {
		b.idElementLists = make(map[string]struct{})
	}
	b.idElementLists[name] = struct{}{}
}

// unwindsIDList reports whether u unwinds a list recorded by
// [buildOpts.markIDElementList].
func (b *buildOpts) unwindsIDList(u *ir.Unwind) bool {
	if b == nil || b.idElementLists == nil {
		return false
	}
	v, ok := u.ListExpr.(*ast.Variable)
	if !ok {
		return false
	}
	_, ok = b.idElementLists[v.Name]
	return ok
}

// collectIDArgs returns, per aggregate of p, whether its argument is evaluated
// as the raw cell (a node id) because its list carries ids; nil when none is.
// When an UNWIND reads such a list and the argument resolves to a plain node
// binding under the facts the build holds now, the list is recorded so the
// UNWIND binds a node column ([buildOpts.markIDElementList]). Only the serial
// build passes record: the parallel aggregate scan reuses the slice its build
// computed.
func collectIDArgs(p *ir.EagerAggregation, schemaSnap map[string]int, bopts *buildOpts, record bool) []bool {
	var out []bool
	for i := range p.Aggregates {
		a := &p.Aggregates[i]
		v, isVar := a.ArgumentExpr.(*ast.Variable)
		if !isVar || !strings.EqualFold(a.Function, "collect") {
			continue
		}
		carried, unwound := bopts.collectCarriesIDs(a.OutputName)
		if !carried {
			continue
		}
		if unwound {
			col, ok := schemaSnap[v.Name]
			if !ok {
				continue
			}
			bv, _ := resolveBoundVar(schemaBinding{name: v.Name, col: col}, bopts, nil)
			if bv.kind&(bindEntityKinds|bindScalarPassThrough) != 0 || bopts.aliasHasScalarFact(v.Name) {
				// Not a plain node: the list stays whole, so the UNWIND
				// element keeps its scalar fact and nothing changes.
				continue
			}
			if record {
				bopts.markIDElementList(a.OutputName)
			}
		}
		if out == nil {
			out = make([]bool, len(p.Aggregates))
		}
		out[i] = true
	}
	return out
}

// idListWalkLimit bounds the values the analysis visits. A plan beyond it is not
// analysed and every list stays whole.
const idListWalkLimit = 1 << 17

// analyseIDLists returns the lists of root that may carry ids, by the rules of
// the file comment.
func analyseIDLists(root ir.LogicalPlan) idListResult {
	w := &idListWalk{
		counts:  make(map[string]int),
		safe:    make(map[string]int),
		visited: make(map[unreadRelVisit]struct{}),
	}
	w.walk(reflect.ValueOf(root))
	if w.aborted || (len(w.collects) == 0 && len(w.rollups) == 0) {
		return idListResult{}
	}
	var res idListResult
	sole := func(name string) bool {
		return name != "" && w.binders[name] == 1 && w.counts[name] == w.safe[name]
	}
	for _, name := range w.collects {
		if !sole(name) {
			continue
		}
		if res.collects == nil {
			res.collects = make(map[string]bool)
		}
		res.collects[name] = w.unwound[name]
	}
	for _, r := range w.rollups {
		inner, ok := r.Inner.(*ir.Projection)
		if !ok || len(inner.Items) != 1 || !sole(r.CollectVar) || w.unwound[r.CollectVar] {
			continue
		}
		if _, isVar := inner.Items[0].Expr.(*ast.Variable); !isVar {
			continue
		}
		if res.rollups == nil {
			res.rollups = make(map[*ir.Projection]struct{})
		}
		res.rollups[inner] = struct{}{}
	}
	return res
}

// idListWalk is one run of [analyseIDLists].
type idListWalk struct {
	counts   map[string]int
	safe     map[string]int
	binders  map[string]int
	unwound  map[string]bool
	visited  map[unreadRelVisit]struct{}
	collects []string
	rollups  []*ir.RollUpApply
	steps    int
	aborted  bool
}

var (
	irAggregationType = reflect.TypeFor[*ir.EagerAggregation]()
	irRollUpApplyType = reflect.TypeFor[*ir.RollUpApply]()
	irUnwindType      = reflect.TypeFor[*ir.Unwind]()
	irArgumentType    = reflect.TypeFor[*ir.Argument]()
	irProjectionType  = reflect.TypeFor[*ir.Projection]()
	astFuncInvokeType = reflect.TypeFor[*ast.FunctionInvocation]()
	astNodeIfaceType  = reflect.TypeFor[ast.Node]()
	irPlanIfaceType   = reflect.TypeFor[ir.LogicalPlan]()
)

// bind records a binding occurrence of name: the one string of the list's own
// binder, which is safe by definition.
func (w *idListWalk) bind(name string) {
	if w.binders == nil {
		w.binders = make(map[string]int)
	}
	w.binders[name]++
	w.safe[name]++
}

// walk visits v and everything reachable from it, counting every string and
// every safe occurrence of a name.
func (w *idListWalk) walk(v reflect.Value) {
	if w.aborted || !v.IsValid() {
		return
	}
	w.steps++
	if w.steps > idListWalkLimit {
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
		// A plan node is visited once, however many parents share it; an AST
		// node at every occurrence, so a shared expression is counted — and its
		// safe occurrences credited — as often as it is evaluated.
		if !v.Type().Implements(astNodeIfaceType) || v.Type().Implements(irPlanIfaceType) {
			key := unreadRelVisit{ptr: v.Pointer(), typ: v.Type()}
			if _, seen := w.visited[key]; seen {
				return
			}
			w.visited[key] = struct{}{}
		}
		if !v.CanInterface() {
			// Reached through an unexported field: it cannot be classified, so
			// nothing it names may look safe.
			w.aborted = true
			return
		}
		w.note(v)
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

// note credits the safe occurrences the pointer v contributes and records the
// list binders, before its fields are counted.
func (w *idListWalk) note(v reflect.Value) {
	switch v.Type() {
	case irAggregationType:
		agg, _ := v.Interface().(*ir.EagerAggregation)
		for i := range agg.Aggregates {
			a := &agg.Aggregates[i]
			if _, isVar := a.ArgumentExpr.(*ast.Variable); isVar && strings.EqualFold(a.Function, "collect") && a.OutputName != "" {
				w.collects = append(w.collects, a.OutputName)
				w.bind(a.OutputName)
			}
		}
	case irRollUpApplyType:
		r, _ := v.Interface().(*ir.RollUpApply)
		if r.CollectVar != "" {
			w.rollups = append(w.rollups, r)
			w.bind(r.CollectVar)
		}
	case irUnwindType:
		u, _ := v.Interface().(*ir.Unwind)
		if lv, ok := u.ListExpr.(*ast.Variable); ok {
			w.safe[lv.Name]++
			if u.ListExpression == lv.Name {
				w.safe[lv.Name]++
			}
			if w.unwound == nil {
				w.unwound = make(map[string]bool)
			}
			w.unwound[lv.Name] = true
		}
	case irProjectionType:
		// The projection above an aggregation reads each aggregate from its column,
		// as it is, and gives it the same name.
		pj, _ := v.Interface().(*ir.Projection)
		if agg, ok := pj.Child.(*ir.EagerAggregation); ok {
			outputs := make(map[string]struct{}, len(agg.Aggregates))
			for i := range agg.Aggregates {
				outputs[agg.Aggregates[i].OutputName] = struct{}{}
			}
			for i := range pj.Items {
				it := &pj.Items[i]
				v, isVar := it.Expr.(*ast.Variable)
				if !isVar || v.Name != it.Name {
					continue
				}
				if _, ok := outputs[v.Name]; ok {
					w.safe[v.Name] += 2 // the alias and the reference
				}
			}
		}
	case irArgumentType:
		a, _ := v.Interface().(*ir.Argument)
		for _, name := range a.Variables {
			w.safe[name]++
		}
	case astFuncInvokeType:
		f, _ := v.Interface().(*ast.FunctionInvocation)
		if !f.Distinct && !f.CountStar && len(f.Args) == 1 && f.Builtin() == "size" {
			if av, ok := f.Args[0].(*ast.Variable); ok {
				w.safe[av.Name]++
			}
		}
	}
}
