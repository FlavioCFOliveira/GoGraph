package cyphergen

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
)

// The evaluator's value domain. A Cypher value is one of: nil (null), bool,
// int64, float64, string, []any (a list), map[string]any (a map), NodeRef,
// RelRef. A result cell may also be an Approx (a float computed in an order
// the specification leaves open) or an Alt (one of several equivalent
// representations, any of which a correct engine may return).

// NodeRef is a node value: the identity of a node of the evaluated graph.
type NodeRef struct{ ID uint64 }

// RelRef is a relationship value: the identity of a relationship.
type RelRef struct{ ID uint64 }

// Approx is a float result whose last bits depend on the order an
// implementation accumulates its inputs in (sum and avg over floats): any
// value within Tol of V is correct.
type Approx struct {
	V   float64
	Tol float64
}

// Alt is a result cell for which a correct engine may return any one of the
// listed values: equivalent values with different representations (1 and 1.0)
// that grouping, DISTINCT, min or max may keep either of.
type Alt []any

// Errors of Evaluate.
var (
	// ErrUnsupported reports a statement outside the evaluator's subset (the
	// Fragment profile), or one whose outcome openCypher leaves to the
	// implementation (a type error a planner may or may not reach, a list
	// comparison involving NaN): no engine answer could be judged.
	ErrUnsupported = errors.New("cyphergen: statement outside the evaluator's subset")
	// ErrOrderDependent reports a statement whose writes leave a state that
	// depends on the order its rows are processed in (two rows writing
	// different values to one property), which openCypher does not fix.
	ErrOrderDependent = errors.New("cyphergen: statement writes depend on row order")
)

// EvalError is a Cypher runtime error the statement raises under the
// openCypher semantics (a type error, an arithmetic overflow, a deleted node
// with relationships): a correct engine fails the statement too.
type EvalError struct{ Msg string }

// Error implements error.
func (e *EvalError) Error() string { return "cyphergen: evaluation error: " + e.Msg }

func evalErrorf(format string, args ...any) error {
	return &EvalError{Msg: fmt.Sprintf(format, args...)}
}

// Rows is the result of a statement: its columns and rows, in result order
// when Ordered.
type Rows struct {
	// Columns are the result column names.
	Columns []string
	// Data holds one slice of cells per row.
	Data [][]any
	// Ordered reports a statement whose last projection has an ORDER BY: rows
	// are in order, Ties groups them.
	Ordered bool
	// Ties holds, when Ordered, the tie group of each row: a non-decreasing
	// sequence where rows whose sort keys orderability does not separate
	// share a group, and may come in any order among themselves.
	Ties []int
	// Keys are the leading sort keys that are result columns. The engine's
	// rows must be in order by the engine's own values of them, which a tie
	// group alone does not say when the tie comes from an Approx.
	Keys []SortKey
	// Head and Tail hold, when SKIP or LIMIT cut the first or last tie group,
	// every row of that group before the cut: the engine may keep any of them.
	Head, Tail [][]any
	// UnorderedList reports, per column, a list built by collect(), whose
	// element order openCypher leaves unspecified.
	UnorderedList []bool
}

// SortKey is a sort key of an ordered result that is one of its columns.
type SortKey struct {
	Col  int
	Desc bool
}

// NodeState is one node of an Outcome: its identity, labels (ascending) and
// properties.
type NodeState struct {
	ID     uint64
	Labels []string
	Props  map[string]value.PropertyValue
}

// RelState is one relationship of an Outcome.
type RelState struct {
	ID       uint64
	Src, Dst uint64
	Type     string
	Props    map[string]value.PropertyValue
}

// Outcome is the full result of EvaluateOpts: the rows and the entities the
// statement created and did not delete, in creation order.
type Outcome struct {
	Rows     Rows
	NewNodes []NodeState
	NewRels  []RelState
}

// EvalOptions configures EvaluateOpts.
type EvalOptions[N comparable] struct {
	// NewNodeID and NewRelID return the identity of the next node or
	// relationship the statement creates. nil allocates, from the model's
	// newest version, one above the largest live id, increasing.
	NewNodeID, NewRelID func() uint64
	// NodeKey returns the user key of a created node, and false for an
	// unkeyed node; nil creates unkeyed nodes.
	NodeKey func(id uint64) (N, bool)
	// DryRun evaluates the statement without committing its writes to the
	// model.
	DryRun bool
}

// Evaluate evaluates q, a statement of the Fragment profile, against the
// newest version of m with the openCypher semantics and returns its rows; a
// statement that writes commits its writes to m as one new version, with
// identities one above the largest live id. Its errors are ErrUnsupported,
// ErrOrderDependent, an *EvalError (the statement fails) or a model error.
//
// The rules and the TCK scenarios that fix them are documented in the package
// documentation, section "Reference evaluator".
func Evaluate[N comparable, W any](m *model.Graph[N, W], q ast.Query, params map[string]any) (Rows, error) {
	out, err := EvaluateOpts(m, q, params, EvalOptions[N]{})
	if err != nil {
		return Rows{}, err
	}
	return out.Rows, nil
}

// EvaluateOpts is Evaluate with options; it also returns the entities the
// statement created. m must have no open transaction.
func EvaluateOpts[N comparable, W any](m *model.Graph[N, W], q ast.Query, params map[string]any, o EvalOptions[N]) (*Outcome, error) {
	v, _ := m.At(m.Version())
	g, err := newWGraph(v)
	if err != nil {
		return nil, err
	}
	ev := &evaluator{g: g, params: params, newNode: o.NewNodeID, newRel: o.NewRelID}
	if ev.newNode == nil {
		next := maxID(v.NodeIDs()) + 1
		ev.newNode = func() uint64 { next++; return next - 1 }
	}
	if ev.newRel == nil {
		next := maxID(v.RelIDs()) + 1
		ev.newRel = func() uint64 { next++; return next - 1 }
	}
	sq, ok := q.(*ast.SingleQuery)
	if !ok || sq == nil {
		return nil, fmt.Errorf("%w: %T", ErrUnsupported, q)
	}
	rows, err := ev.singleQuery(sq)
	if err != nil {
		return nil, err
	}
	if err := ev.checkDeletes(); err != nil {
		return nil, err
	}
	out := &Outcome{Rows: rows}
	for _, id := range g.createdNodes {
		n := g.nodes[id]
		if n.deleted {
			continue
		}
		props, err := toProps(n.props)
		if err != nil {
			return nil, err
		}
		out.NewNodes = append(out.NewNodes, NodeState{ID: id, Labels: slices.Clone(n.labels), Props: props})
	}
	for _, id := range g.createdRels {
		r := g.rels[id]
		if r.deleted {
			continue
		}
		props, err := toProps(r.props)
		if err != nil {
			return nil, err
		}
		out.NewRels = append(out.NewRels, RelState{ID: id, Src: r.src, Dst: r.dst, Type: r.typ, Props: props})
	}
	if o.DryRun || !g.dirty {
		return out, nil
	}
	if err := commit(m, v, g, o.NodeKey); err != nil {
		return nil, err
	}
	return out, nil
}

func maxID(ids []uint64) uint64 {
	if len(ids) == 0 {
		return 0
	}
	return slices.Max(ids)
}

// ─── the working graph ──────────────────────────────────────────────────────

type wnode struct {
	props   map[string]any
	labels  []string // ascending
	created bool
	deleted bool
}

type wrel struct {
	props    map[string]any
	typ      string
	src, dst uint64
	created  bool
	deleted  bool
}

// wgraph is the evaluator's private, mutable copy of one model version.
type wgraph struct {
	nodes        map[uint64]*wnode
	rels         map[uint64]*wrel
	createdNodes []uint64
	createdRels  []uint64
	dirty        bool
}

func newWGraph[N comparable, W any](v *model.View[N, W]) (*wgraph, error) {
	g := &wgraph{nodes: map[uint64]*wnode{}, rels: map[uint64]*wrel{}}
	for _, id := range v.NodeIDs() {
		n, _ := v.Node(id)
		props, err := fromProps(n.Props)
		if err != nil {
			return nil, err
		}
		g.nodes[id] = &wnode{labels: slices.Clone(n.Labels), props: props}
	}
	for _, id := range v.RelIDs() {
		r, _ := v.Rel(id)
		props, err := fromProps(r.Props)
		if err != nil {
			return nil, err
		}
		g.rels[id] = &wrel{src: r.Src, dst: r.Dst, typ: r.Type, props: props}
	}
	return g, nil
}

func (g *wgraph) liveNodeIDs() []uint64 {
	ids := make([]uint64, 0, len(g.nodes))
	for id, n := range g.nodes {
		if !n.deleted {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// incident returns the live relationships of node id, ascending.
func (g *wgraph) incident(id uint64) []uint64 {
	var out []uint64
	for rid, r := range g.rels {
		if !r.deleted && (r.src == id || r.dst == id) {
			out = append(out, rid)
		}
	}
	slices.Sort(out)
	return out
}

// ─── value conversion ───────────────────────────────────────────────────────

// unsupportedValue stands for a stored value of a kind outside the evaluator's
// domain (bytes, times, temporals, points); reading it is ErrUnsupported.
type unsupportedValue struct{ kind value.PropertyKind }

func fromProps(props map[string]value.PropertyValue) (map[string]any, error) {
	out := make(map[string]any, len(props))
	for k, pv := range props {
		out[k] = fromProp(pv)
	}
	return out, nil
}

func fromProp(pv value.PropertyValue) any {
	switch pv.Kind() {
	case value.PropString:
		s, _ := pv.String()
		return s
	case value.PropInt64:
		i, _ := pv.Int64()
		return i
	case value.PropFloat64:
		f, _ := pv.Float64()
		return f
	case value.PropBool:
		b, _ := pv.Bool()
		return b
	case value.PropList:
		elems, _ := pv.List()
		out := make([]any, len(elems))
		for i, e := range elems {
			out[i] = fromProp(e)
		}
		return out
	}
	return unsupportedValue{kind: pv.Kind()}
}

// toProp converts a value to the stored form a property write produces.
func toProp(v any) (value.PropertyValue, error) {
	switch x := v.(type) {
	case string:
		return value.StringValue(x), nil
	case int64:
		return value.Int64Value(x), nil
	case float64:
		return value.Float64Value(x), nil
	case bool:
		return value.BoolValue(x), nil
	case []any:
		elems := make([]value.PropertyValue, len(x))
		for i, e := range x {
			switch e.(type) {
			case string, int64, float64, bool:
			default:
				return value.PropertyValue{}, fmt.Errorf("%w: list property element %T", ErrUnsupported, e)
			}
			pe, err := toProp(e)
			if err != nil {
				return value.PropertyValue{}, err
			}
			elems[i] = pe
		}
		return value.ListValue(elems), nil
	case unsupportedValue:
		return value.PropertyValue{}, fmt.Errorf("%w: stored value of kind %v", ErrUnsupported, x.kind)
	}
	return value.PropertyValue{}, evalErrorf("TypeError: %T is not a valid property value", v)
}

func toProps(props map[string]any) (map[string]value.PropertyValue, error) {
	out := make(map[string]value.PropertyValue, len(props))
	for k, v := range props {
		pv, err := toProp(v)
		if err != nil {
			return nil, err
		}
		out[k] = pv
	}
	return out, nil
}

// normParam converts a parameter value to the evaluator's domain.
func normParam(v any) (any, error) {
	switch x := v.(type) {
	case nil, bool, int64, float64, string:
		return x, nil
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case float32:
		return float64(x), nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			ne, err := normParam(e)
			if err != nil {
				return nil, err
			}
			out[i] = ne
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			ne, err := normParam(e)
			if err != nil {
				return nil, err
			}
			out[k] = ne
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: parameter of type %T", ErrUnsupported, v)
}

// ─── commit ─────────────────────────────────────────────────────────────────

// commit writes the net difference between version v and the working graph g
// to m as one transaction: relationship and node deletions, node and
// relationship creations, then label and property changes.
func commit[N comparable, W any](m *model.Graph[N, W], v *model.View[N, W], g *wgraph, key func(uint64) (N, bool)) error {
	tx := m.Begin()
	fail := func(err error) error {
		tx.Rollback()
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(g.rels)) {
		r := g.rels[id]
		if r.deleted && !r.created {
			if _, live := v.Rel(id); live {
				if err := tx.DeleteRel(id); err != nil {
					return fail(err)
				}
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(g.nodes)) {
		n := g.nodes[id]
		if n.deleted && !n.created {
			if err := tx.DetachDeleteNode(id); err != nil {
				return fail(err)
			}
		}
	}
	for _, id := range g.createdNodes {
		n := g.nodes[id]
		if n.deleted {
			continue
		}
		props, err := propList(n.props)
		if err != nil {
			return fail(err)
		}
		if key != nil {
			if k, ok := key(id); ok {
				if _, _, err := tx.CreateKeyedNode(id, k, n.labels, props); err != nil {
					return fail(err)
				}
				continue
			}
		}
		if err := tx.CreateNode(id, n.labels, props); err != nil {
			return fail(err)
		}
	}
	var zero W
	for _, id := range g.createdRels {
		r := g.rels[id]
		if r.deleted {
			continue
		}
		props, err := propList(r.props)
		if err != nil {
			return fail(err)
		}
		if err := tx.CreateRel(id, r.src, r.dst, r.typ, zero, props); err != nil {
			return fail(err)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(g.nodes)) {
		n := g.nodes[id]
		if n.deleted || n.created {
			continue
		}
		old, _ := v.Node(id)
		for _, l := range n.labels {
			if !slices.Contains(old.Labels, l) {
				if _, err := tx.AddLabel(id, l); err != nil {
					return fail(err)
				}
			}
		}
		for _, l := range old.Labels {
			if !slices.Contains(n.labels, l) {
				if _, err := tx.RemoveLabel(id, l); err != nil {
					return fail(err)
				}
			}
		}
		if err := diffProps(old.Props, n.props,
			func(k string, pv value.PropertyValue) error { return tx.SetNodeProperty(id, k, pv) },
			func(k string) error { _, err := tx.RemoveNodeProperty(id, k); return err }); err != nil {
			return fail(err)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(g.rels)) {
		r := g.rels[id]
		if r.deleted || r.created {
			continue
		}
		old, _ := v.Rel(id)
		if err := diffProps(old.Props, r.props,
			func(k string, pv value.PropertyValue) error { return tx.SetRelProperty(id, k, pv) },
			func(k string) error { _, err := tx.RemoveRelProperty(id, k); return err }); err != nil {
			return fail(err)
		}
	}
	tx.Commit()
	return nil
}

func propList(props map[string]any) ([]paged.Property, error) {
	out := make([]paged.Property, 0, len(props))
	for _, k := range slices.Sorted(maps.Keys(props)) {
		pv, err := toProp(props[k])
		if err != nil {
			return nil, err
		}
		out = append(out, paged.Property{Key: k, Value: pv})
	}
	return out, nil
}

// diffProps calls set for every key of cur whose value differs from old (or is
// new), and remove for every key of old absent from cur.
func diffProps(old map[string]value.PropertyValue, cur map[string]any, set func(string, value.PropertyValue) error, remove func(string) error) error {
	for _, k := range slices.Sorted(maps.Keys(cur)) {
		pv, err := toProp(cur[k])
		if err != nil {
			return err
		}
		if o, ok := old[k]; ok && sameProp(o, pv) {
			continue
		}
		if err := set(k, pv); err != nil {
			return err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(old)) {
		if _, ok := cur[k]; !ok {
			if err := remove(k); err != nil {
				return err
			}
		}
	}
	return nil
}

// sameProp reports whether a and b are the same stored value: same kind, and
// equal render (floats by exact value).
func sameProp(a, b value.PropertyValue) bool {
	return a.Kind() == b.Kind() && Render(fromProp(a)) == Render(fromProp(b))
}
