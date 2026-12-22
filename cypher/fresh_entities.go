package cypher

import (
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// Fresh reads of entities nested in collections (rmp #3222).
//
// A node value held in a row is a snapshot of the node's labels and properties.
// The write operators refresh every top-level cell that denotes the node they
// wrote (exec refreshNodeCells, rmp #3215), but a node nested inside a list or
// a map cell — `[n]`, `{k: n}`, `collect(n)` — keeps the snapshot, so after
// `SET l[0].q = 1` a read of `l[0].q`, `m.k.q` or `[x IN l | x.q]` in the same
// statement answered the pre-write value. Refreshing those containers on each
// write would cost work proportional to their size per write.
//
// The read side is fixed instead, at a cost proportional to the reads: the
// writing adapter flags that the statement has written a node ([writtenNodes],
// one atomic store per write), and once it has, [evalRow] evaluates a copy of
// each expression in which every property access whose receiver may be a
// nested value — anything but a variable bound to a row column — goes through
// the internal function [freshEntityFunction], which reads a node value as the
// statement now sees it. A variable bound to a row column needs no wrapping:
// the write operators refresh those cells (rmp #3215). A statement that has
// written nothing evaluates the original expression with no extra work, so a
// read-only statement and every read before the first write pay nothing.

// freshEntityFunction names the internal function the rewrite wraps every
// property receiver in. It is resolved only through [freshRegistry]; the scope
// analyser rejects it in a query.
const freshEntityFunction = "__fresh_entity"

// writtenNodes records that a writing statement has written a node. Its zero
// value is ready to use and it is safe for concurrent use.
type writtenNodes struct {
	wrote atomic.Bool
}

// mark records a node write.
func (w *writtenNodes) mark() { w.wrote.Store(true) }

// empty reports whether no node has been written yet.
func (w *writtenNodes) empty() bool { return !w.wrote.Load() }

// writtenNodeSource is implemented by the two engine write adapters, which
// record the nodes a statement writes.
type writtenNodeSource interface {
	writtenNodeSet() *writtenNodes
}

// freshNodeReader serves the fresh reads of one writing statement.
type freshNodeReader struct {
	written *writtenNodes
	mut     exec.GraphMutator
	// view is what the statement reads through; nil for a caller-supplied label
	// resolver. The paths in a write expression are built from it (rmp #3833).
	view *lpg.ReadView[string, float64]
	// rewritten memoises the rewritten copy of each expression, keyed by the
	// original node: the plan's expressions are immutable and shared, so the
	// copy is built once per statement and site.
	rewritten sync.Map // ast.Expression → ast.Expression
	// registries memoises the wrapping registry per base registry.
	registries sync.Map // expr.FunctionRegistry → *freshRegistry
}

// newFreshNodeReader returns the reader for a statement writing through mut,
// or nil when mut records no written nodes.
func newFreshNodeReader(mut exec.GraphMutator) *freshNodeReader {
	src, ok := mut.(writtenNodeSource)
	if !ok {
		return nil
	}
	return &freshNodeReader{written: src.writtenNodeSet(), mut: mut}
}

// prepare returns the expression and registry an evaluation must use: e and
// reg unchanged while the statement has written nothing, else the rewritten
// copy of e and a registry that resolves [freshEntityFunction].
func (f *freshNodeReader) prepare(e ast.Expression, reg expr.FunctionRegistry) (ast.Expression, expr.FunctionRegistry) {
	if f == nil || e == nil || f.written.empty() {
		return e, reg
	}
	var re ast.Expression
	if v, ok := f.rewritten.Load(e); ok {
		re = v.(ast.Expression) //nolint:forcetypeassert // the map holds only ast.Expression values
	} else {
		re = wrapPropertyReceivers(e)
		f.rewritten.Store(e, re)
	}
	if re == e {
		return e, reg
	}
	if v, ok := f.registries.Load(reg); ok {
		return re, v.(*freshRegistry) //nolint:forcetypeassert // the map holds only *freshRegistry values
	}
	fr := &freshRegistry{base: reg, f: f}
	f.registries.Store(reg, fr)
	return re, fr
}

// fresh is [freshEntityFunction]: a node value, read as the statement now sees
// it; any other value unchanged.
func (f *freshNodeReader) fresh(args []expr.Value) (expr.Value, error) {
	if len(args) != 1 {
		return expr.Null, nil
	}
	nv, ok := args[0].(expr.NodeValue)
	if !ok || nv.Deleted {
		return args[0], nil
	}
	key, resolved := f.mut.ResolveNodeLabel(graph.NodeID(nv.ID))
	if !resolved {
		return args[0], nil
	}
	var (
		raw    map[string]lpg.PropertyValue
		labels []string
	)
	var view *lpg.ReadView[string, float64]
	if tv, isView := f.mut.(txReadViewer); isView {
		view = tv.txReadView()
	}
	if pagedOf(view) != nil {
		// A paged statement (task 3458): the view's lpg accessors read the
		// in-memory skeleton, which holds nothing; the paged mutator's own
		// accessors read the transaction's state, as buildRowCtxFromMutator does.
		view = nil
	}
	if view != nil {
		raw, labels = view.NodeProperties(key), view.NodeLabels(key)
	} else {
		raw, labels = f.mut.NodeProperties(key), f.mut.NodeLabels(key)
	}
	props := make(expr.MapValue, len(raw))
	for k, pv := range raw {
		props[k] = lpgPropToExpr(pv)
	}
	nv.Properties, nv.Labels = props, labels
	return nv, nil
}

// freshRegistry resolves [freshEntityFunction] and delegates every other name.
type freshRegistry struct {
	base expr.FunctionRegistry
	f    *freshNodeReader
}

// Resolve implements expr.FunctionRegistry.
func (r *freshRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	if name == freshEntityFunction {
		return r.f.fresh, true
	}
	if r.base == nil {
		return nil, false
	}
	return r.base.Resolve(name)
}

// freshLeafTypes are the expression nodes the rewrite does not enter: a
// subquery or a pattern is evaluated by its own evaluator with the engine's
// registry, which does not resolve [freshEntityFunction].
var freshLeafTypes = map[reflect.Type]bool{
	reflect.TypeFor[*ast.ExistsSubquery]():       true,
	reflect.TypeFor[*ast.CountSubquery]():        true,
	reflect.TypeFor[*ast.CollectSubquery]():      true,
	reflect.TypeFor[*ast.PatternComprehension](): true,
	reflect.TypeFor[*ast.PathPattern]():          true,
}

// wrapPropertyReceivers returns e unchanged when it holds no property access
// to wrap, else a copy of e in which the receiver R of each such access is
// replaced by `__fresh_entity(R)`. A property access is wrapped unless its
// receiver is a variable bound to a row column — any variable not bound by a
// list comprehension or a reduce inside e — and accesses inside a subquery or a
// pattern are left alone. e is not modified.
func wrapPropertyReceivers(e ast.Expression) ast.Expression {
	bound := map[string]bool{}
	collectLocalVars(reflect.ValueOf(e), bound)
	if !hasWrappableProperty(reflect.ValueOf(e), bound) {
		return e
	}
	out, ok := copyWrap(reflect.ValueOf(e), bound).Interface().(ast.Expression)
	if !ok {
		return e
	}
	return out
}

// wrapsReceiver reports whether a property access on receiver is wrapped.
func wrapsReceiver(receiver ast.Expression, bound map[string]bool) bool {
	if v, isVar := receiver.(*ast.Variable); isVar {
		return bound[v.Name]
	}
	return true
}

// walkAST calls visit on every pointer node of the AST value v, outside the
// leaf types, until visit returns false.
func walkAST(v reflect.Value, visit func(reflect.Value) bool) bool {
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			return walkAST(v.Elem(), visit)
		}
	case reflect.Pointer:
		if v.IsNil() || freshLeafTypes[v.Type()] || v.Elem().Kind() != reflect.Struct {
			return true
		}
		if !visit(v) {
			return false
		}
		s := v.Elem()
		for i := 0; i < s.NumField(); i++ {
			if !walkAST(s.Field(i), visit) {
				return false
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if !walkAST(v.Index(i), visit) {
				return false
			}
		}
	}
	return true
}

// collectLocalVars adds to bound the variables list comprehensions and reduce
// expressions inside v bind.
func collectLocalVars(v reflect.Value, bound map[string]bool) {
	walkAST(v, func(n reflect.Value) bool {
		switch x := n.Interface().(type) {
		case *ast.ListComprehension:
			bound[x.Variable] = true
		case *ast.ReduceExpr:
			bound[x.AccVar], bound[x.ElemVar] = true, true
		}
		return true
	})
}

// hasWrappableProperty reports whether v holds a property access to wrap.
func hasWrappableProperty(v reflect.Value, bound map[string]bool) bool {
	found := false
	walkAST(v, func(n reflect.Value) bool {
		if p, ok := n.Interface().(*ast.Property); ok && wrapsReceiver(p.Receiver, bound) {
			found = true
			return false
		}
		return true
	})
	return found
}

// copyWrap deep-copies the AST value v, wrapping each property receiver that
// [wrapsReceiver] selects.
func copyWrap(v reflect.Value, bound map[string]bool) reflect.Value {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(copyWrap(v.Elem(), bound))
		return out
	case reflect.Pointer:
		if v.IsNil() || freshLeafTypes[v.Type()] || v.Elem().Kind() != reflect.Struct {
			return v
		}
		var wrap bool
		if p, ok := v.Interface().(*ast.Property); ok {
			wrap = wrapsReceiver(p.Receiver, bound)
		}
		cp := reflect.New(v.Type().Elem())
		cp.Elem().Set(v.Elem())
		s := cp.Elem()
		for i := 0; i < s.NumField(); i++ {
			if f := s.Field(i); f.CanSet() {
				switch f.Kind() {
				case reflect.Interface, reflect.Pointer, reflect.Slice:
					f.Set(copyWrap(f, bound))
				}
			}
		}
		if p, ok := cp.Interface().(*ast.Property); ok && wrap {
			p.Receiver = &ast.FunctionInvocation{Name: freshEntityFunction, Args: []ast.Expression{p.Receiver}}
		}
		return cp
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		switch v.Type().Elem().Kind() {
		case reflect.Interface, reflect.Pointer, reflect.Slice:
		default:
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(copyWrap(v.Index(i), bound))
		}
		return out
	}
	return v
}
