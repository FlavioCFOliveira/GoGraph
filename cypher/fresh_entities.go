package cypher

import (
	"context"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// Fresh reads of the entities values hold (rmp #3222, #3878).
//
// A node, a relationship or a path in a row is a copy: it holds the labels and the
// properties the entity had when the value was built. In openCypher it is the entity
// itself, so after `SET a.k = 9` every value that holds a reads 9, and after `DELETE
// a` every one of them is a deleted node. The write operators refresh the cells of
// the row they write (exec refreshNodeCells, rmp #3215). They do not refresh what is
// inside a list, a map or a path, nor the cells of the rows an operator above them
// holds back: that would cost work proportional to those values per write.
//
// The read side does it instead, at a cost proportional to what is read. The writing
// adapter records the entities the statement changes ([writtenEntities]). A value is
// compared with that record where it is observed, and read again only if it holds
// one of them:
//
//   - a property, a subscript, a label test and a map projection read their operand
//     through the internal function [freshEntityFunction], which a rewritten copy of
//     the expression calls;
//   - a function that may look inside an entity gets its arguments fresh: the same
//     copy marks its calls ([freshNamespace]);
//   - an entity that is a cell of its own is read again before an expression reads the
//     row ([freshReader.row]);
//   - patterns and subqueries inside an expression follow the same rules;
//   - the rows of the result are read again, at every depth, as they are collected.
//
// Everything between, such as carrying, sorting, grouping, comparing or counting,
// tells entities apart by identity and needs no property.
//
// # Cost
//
// A read-only statement has no [freshReader], and every hook is a nil check. In a
// writing statement every hook first asks whether anything was changed: until the
// first SET, REMOVE or DELETE the original expression runs. CREATE records nothing,
// because no value built before can hold what it makes; a MERGE that creates sets its
// labels and properties one by one, and counts as a change.

// freshEntityFunction names the internal function the rewrite wraps an operand in.
// It is resolved only through [freshRegistry]; the scope analyser rejects it in a
// query.
const freshEntityFunction = "__fresh_entity"

// freshNamespace is the namespace the rewrite puts before the name of a call whose
// arguments must be fresh. It is resolved only through [freshRegistry].
const freshNamespace = "__fresh"

// writtenEntities records the entities a writing statement changed or deleted. Its
// zero value is ready to use and it is safe for concurrent use.
type writtenEntities struct {
	any         atomic.Bool
	mu          sync.Mutex
	nodes, rels roaring64.Bitmap // guarded by mu
}

func (w *writtenEntities) addNode(id uint64) { w.add(&w.nodes, id) }
func (w *writtenEntities) addRel(id uint64)  { w.add(&w.rels, id) }

func (w *writtenEntities) add(set *roaring64.Bitmap, id uint64) {
	w.mu.Lock()
	set.Add(id)
	w.mu.Unlock()
	w.any.Store(true)
}

// empty reports whether nothing has been recorded.
func (w *writtenEntities) empty() bool { return !w.any.Load() }

func (w *writtenEntities) has(set *roaring64.Bitmap, id uint64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return set.Contains(id)
}

// writtenEntitySource is implemented by the engine's write adapter, which records the
// entities a statement changes and through whose source the statement reads.
type writtenEntitySource interface {
	writtenEntities() *writtenEntities
	readSource() exec.PagedSource
}

// freshReader serves the fresh reads of one writing statement. A nil reader changes
// nothing.
type freshReader struct {
	// written says what to read again; nil reads every entity again.
	written *writtenEntities
	// src is what the statement reads through: its own writes are visible in it.
	src exec.PagedSource
	// view is the statement's view over src; nil for a caller-supplied label
	// resolver. The paths in a write expression are built from it (rmp #3833).
	view *lpg.ReadView[string, float64]
	// rewritten memoises the rewritten copy of each expression, keyed by the
	// original node: the plan's expressions are immutable and shared, so the
	// copy is built once per statement and site.
	rewritten sync.Map // ast.Expression → ast.Expression
	// registries memoises the wrapping registry per base registry.
	registries sync.Map // expr.FunctionRegistry → *freshRegistry
	// handover is the state of [freshRows], nil for the reader of a statement.
	handover *rowHandover
}

// rowHandover is what [freshRows], and a kept result for the lists and maps of one row, keep
// while they read the entities again.
type rowHandover struct {
	ctx context.Context //nolint:containedctx // of the one call
	// lists maps a list to what it became. Rows share the list a collect() made before an
	// UNWIND, and it may hold every node of the graph: it is read once, and stays one list.
	lists map[sharedList]expr.Value
	// mem is charged with what is read, and left is what the byte cap leaves of it.
	mem  *memtrack.Local
	left int64
	// result is the kept result, nil for [freshRows]. It is charged in the place of mem, with
	// charged bytes for this row.
	result  *Result
	charged int64
	// err ends the call: the first failed read, the end of ctx, or a refusal of memory.
	err error
}

// sharedList identifies a list by its elements, which nobody changes.
type sharedList struct {
	first *expr.Value
	n     int
}

// start begins the next row of the kept result r, whose rows take before bytes so far. It does
// nothing on nil.
func (h *rowHandover) start(r *Result, before int64) {
	if h == nil {
		return
	}
	clear(h.lists)
	h.result, h.charged, h.left = r, 0, math.MaxInt64
	if r.maxBytes > 0 {
		h.left = r.maxBytes - before
	}
}

// took accounts for an entity of size bytes that was read, or failed with err.
func (h *rowHandover) took(size int64, err error) {
	if h == nil || h.err != nil {
		return
	}
	if err != nil && h.result != nil {
		return // recorded on the view, which fails the statement
	}
	if err == nil {
		err = h.ctx.Err()
	}
	switch {
	case err != nil:
	case h.result == nil:
		err = h.mem.Grow(size)
	case h.result.charged():
		h.charged += size
		err = h.result.charge(size)
	}
	if h.left -= size; err == nil && h.left < 0 {
		err = ErrResultBytesExceeded
	}
	h.err = err
}

// newFreshReader returns the reader for a statement writing through mut, or nil when
// mut records no written entities.
func newFreshReader(mut exec.GraphMutator) *freshReader {
	s, ok := mut.(writtenEntitySource)
	if !ok {
		return nil
	}
	return &freshReader{written: s.writtenEntities(), src: s.readSource()}
}

// idle reports whether every value is as it was built.
func (f *freshReader) idle() bool {
	return f == nil || f.written != nil && f.written.empty()
}

// prepare returns what an evaluation of e over row must use: its arguments while the
// statement has changed nothing, else the rewritten copy of e, row with its entity
// cells fresh, and a registry that resolves [freshEntityFunction].
func (f *freshReader) prepare(e ast.Expression, row expr.RowContext, reg expr.FunctionRegistry) (ast.Expression, expr.RowContext, expr.FunctionRegistry) {
	if f.idle() || e == nil {
		return e, row, reg
	}
	re, ok := f.rewritten.Load(e)
	if !ok {
		re = wrapEntityReads(e)
		f.rewritten.Store(e, re)
	}
	fr, ok := f.registries.Load(reg)
	if !ok {
		fr = &freshRegistry{base: reg, f: f}
		f.registries.Store(reg, fr)
	}
	return re.(ast.Expression), f.row(row), fr.(*freshRegistry) //nolint:forcetypeassert // each map holds one type
}

// row returns row with every binding that is a changed entity read again. A binding
// that contains one is left: its reads are fresh.
func (f *freshReader) row(row expr.RowContext) expr.RowContext {
	out := row
	for name, v := range row.All() {
		if nv, changed := f.entity(v); changed {
			out = out.With(name, nv)
		}
	}
	return out
}

// entity returns v read again, and true, when v is a node or a relationship the
// statement changed.
func (f *freshReader) entity(v expr.Value) (expr.Value, bool) {
	switch t := v.(type) {
	case expr.NodeValue:
		if n, changed := f.node(&t); changed {
			return n, true
		}
	case expr.RelationshipValue:
		if r, changed := f.rel(&t); changed {
			return r, true
		}
	}
	return v, false
}

// node reads v again as the statement now sees it. A node that is gone is marked
// Deleted and holds nothing, as the cell a DELETE stamps.
func (f *freshReader) node(v *expr.NodeValue) (expr.NodeValue, bool) {
	if v.Deleted || f.written != nil && !f.written.has(&f.written.nodes, v.ID) {
		return *v, false
	}
	r := pagedReader(f.src)
	n, exists, err := r.node(v.ID, true, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		f.handover.took(0, err)
		return *v, false
	}
	if !exists {
		return expr.NodeValue{ID: v.ID, Deleted: true}, true
	}
	if f.handover != nil {
		f.handover.took(expr.HeapSize(n), nil)
	}
	return n, true
}

// rel is [freshReader.node] for a relationship. One that is gone keeps its type and
// endpoints, as the cell a DELETE stamps.
func (f *freshReader) rel(v *expr.RelationshipValue) (expr.RelationshipValue, bool) {
	if v.Deleted || f.written != nil && !f.written.has(&f.written.rels, v.ID) {
		return *v, false
	}
	r := pagedReader(f.src)
	n, exists, err := r.rel(v.ID, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		f.handover.took(0, err)
		return *v, false
	}
	if !exists {
		n = *v
		n.Properties, n.Deleted = nil, true
	} else if f.handover != nil {
		f.handover.took(expr.HeapSize(n), nil)
	}
	return n, true
}

// value returns v with every changed entity it holds, at any depth, read again. It
// copies only the containers that hold one, and returns v itself when none does.
func (f *freshReader) value(v expr.Value) expr.Value {
	if f.idle() {
		return v
	}
	out, _ := f.deep(v)
	return out
}

func (f *freshReader) deep(v expr.Value) (res expr.Value, changed bool) {
	h := f.handover
	if h != nil && h.err != nil {
		return v, false
	}
	switch t := v.(type) {
	case expr.NodeValue, expr.RelationshipValue:
		return f.entity(v)
	case *expr.LazyNodeValue:
		// Only the rows of `CALL { … } IN TRANSACTIONS` bring one here. It reads through
		// the view it was made for, so it is replaced whatever becomes of the read.
		n, _ := f.node(&expr.NodeValue{ID: t.ID()})
		return n, true
	case expr.ListValue:
		if h != nil && len(t) > 0 {
			key := sharedList{&t[0], len(t)}
			if done, ok := h.lists[key]; ok {
				return done, true
			}
			defer func() { h.lists[key] = res }()
		}
		var out expr.ListValue
		for i, e := range t {
			n, changed := f.deep(e)
			if !changed {
				continue
			}
			if out == nil {
				out = slices.Clone(t)
			}
			out[i] = n
		}
		if out != nil {
			return out, true
		}
	case expr.MapValue:
		var out expr.MapValue
		for k, e := range t {
			n, changed := f.deep(e)
			if !changed {
				continue
			}
			if out == nil {
				out = make(expr.MapValue, len(t))
				for k2, e2 := range t {
					out[k2] = e2
				}
			}
			out[k] = n
		}
		if out != nil {
			return out, true
		}
	case expr.PathValue:
		return f.path(t)
	}
	return v, false
}

func (f *freshReader) path(p expr.PathValue) (expr.Value, bool) {
	var nodes []expr.NodeValue
	for i := range p.Nodes {
		n, changed := f.node(&p.Nodes[i])
		if !changed {
			continue
		}
		if nodes == nil {
			nodes = append(nodes, p.Nodes...)
		}
		nodes[i] = n
	}
	var rels []expr.RelationshipValue
	for i := range p.Relationships {
		r, changed := f.rel(&p.Relationships[i])
		if !changed {
			continue
		}
		if rels == nil {
			rels = append(rels, p.Relationships...)
		}
		rels[i] = r
	}
	if nodes == nil && rels == nil {
		return p, false
	}
	if nodes != nil {
		p.Nodes = nodes
	}
	if rels != nil {
		p.Relationships = rels
	}
	return p, true
}

// freshRows returns rows with every entity they hold read again from src, for the rows
// one transaction of a statement hands to the next (`CALL { … } IN TRANSACTIONS`):
// what changed in between is not recorded. The rows are not modified, and no value of the
// result reads through another view.
//
// It reads every entity of the rows once for each list, map, path or cell that holds it, and a
// list that several rows share once. What it reads is charged to mem, which the caller closes
// when it drops the rows, and may take maxBytes at most (0 is no limit). The first failed read
// and the end of ctx end it.
func freshRows(ctx context.Context, rows []exec.Row, src exec.PagedSource, maxBytes int64, mem *memtrack.Local) ([]exec.Row, error) {
	if maxBytes <= 0 {
		maxBytes = math.MaxInt64
	}
	h := &rowHandover{ctx: ctx, lists: map[sharedList]expr.Value{}, mem: mem, left: maxBytes}
	f := &freshReader{src: src, handover: h}
	var out []exec.Row
	for i, row := range rows {
		var fresh exec.Row
		for j, v := range row {
			n, changed := f.deep(v)
			if !changed {
				continue
			}
			if fresh == nil {
				fresh = slices.Clone(row)
			}
			fresh[j] = n
		}
		if h.err != nil {
			return nil, h.err
		}
		if fresh == nil {
			continue
		}
		if out == nil {
			out = slices.Clone(rows)
		}
		out[i] = fresh
	}
	if out == nil {
		return rows, nil
	}
	return out, nil
}

// freshRegistry resolves [freshEntityFunction] and the calls marked with
// [freshNamespace], and delegates every other name.
type freshRegistry struct {
	base expr.FunctionRegistry
	f    *freshReader
}

// Resolve implements expr.FunctionRegistry.
func (r *freshRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	if name == freshEntityFunction {
		return r.f.freshEntity, true
	}
	if r.base == nil {
		return nil, false
	}
	marked, ok := strings.CutPrefix(name, freshNamespace+".")
	if !ok {
		return r.base.Resolve(name)
	}
	fn, ok := r.base.Resolve(marked)
	return r.f.freshArgs(fn), ok
}

// ResolveBuiltin implements the evaluator's capability to call a built-in function the
// host replaces.
func (r *freshRegistry) ResolveBuiltin(name string) (expr.BuiltinFn, bool) {
	marked, ok := strings.CutPrefix(name, freshNamespace+".")
	if !ok {
		return funcs.DefaultRegistry.Resolve(name)
	}
	fn, ok := funcs.DefaultRegistry.Resolve(marked)
	return r.f.freshArgs(fn), ok
}

// freshArgs returns fn called with fresh arguments.
func (f *freshReader) freshArgs(fn expr.BuiltinFn) expr.BuiltinFn {
	return func(args []expr.Value) (expr.Value, error) {
		for i := range args { // the slice is the call's own
			args[i] = f.value(args[i])
		}
		return fn(args)
	}
}

// readsArguments reports whether the function fn calls may read the labels or the
// properties of an argument, or return the entities one holds. A function of the host
// may do either, whatever its name.
func readsArguments(fn *ast.FunctionInvocation) bool {
	switch fn.Builtin() {
	case "labels", "properties", "keys", "nodes", "relationships":
		return true
	}
	return fn.Host
}

// freshEntity is [freshEntityFunction]: a node or a relationship as the statement now
// sees it; any other value unchanged.
func (f *freshReader) freshEntity(args []expr.Value) (expr.Value, error) {
	if len(args) != 1 {
		return expr.Null, nil
	}
	v, _ := f.entity(args[0])
	return v, nil
}

// freshLeafTypes are the expression nodes the rewrite does not enter: a
// subquery or a pattern is evaluated by its own evaluator, which has the
// statement's [freshReader].
var freshLeafTypes = map[reflect.Type]bool{
	reflect.TypeFor[*ast.ExistsSubquery]():       true,
	reflect.TypeFor[*ast.CountSubquery]():        true,
	reflect.TypeFor[*ast.CollectSubquery]():      true,
	reflect.TypeFor[*ast.PatternComprehension](): true,
	reflect.TypeFor[*ast.PathPattern]():          true,
}

// wrapEntityReads returns e unchanged when it reads inside no value that could hold
// an entity, else a copy of e in which the operand R of each such read — a property, a
// subscript, a label test or a map projection — is replaced by `__fresh_entity(R)`, and
// each call of a function that [readsArguments] is marked with [freshNamespace]. A
// variable bound to a row column — any variable not bound by a list comprehension or a
// reduce inside e — needs no wrapping, because [freshReader.row] has read it again, and
// reads inside a subquery or a pattern are left to its evaluator. e is not modified.
func wrapEntityReads(e ast.Expression) ast.Expression {
	bound := map[string]bool{}
	collectLocalVars(reflect.ValueOf(e), bound)
	if !hasEntityRead(reflect.ValueOf(e), bound) {
		return e
	}
	out, ok := copyWrap(reflect.ValueOf(e), bound).Interface().(ast.Expression)
	if !ok {
		return e
	}
	return out
}

// readOperand returns the operand n reads inside of, or nil when n is no such read or
// its operand needs no wrapping.
func readOperand(n any, bound map[string]bool) *ast.Expression { //nolint:gocritic // the caller replaces the operand in its node
	var operand *ast.Expression
	switch x := n.(type) {
	case *ast.Property:
		operand = &x.Receiver
	case *ast.SubscriptExpr:
		operand = &x.Expr
	case *ast.LabelPredicate:
		operand = &x.Receiver
	case *ast.MapProjection:
		operand = &x.Subject
	default:
		return nil
	}
	if v, isVar := (*operand).(*ast.Variable); isVar && !bound[v.Name] {
		return nil
	}
	return operand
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

// hasEntityRead reports whether v holds a read to wrap.
func hasEntityRead(v reflect.Value, bound map[string]bool) bool {
	found := false
	walkAST(v, func(n reflect.Value) bool {
		fn, isCall := n.Interface().(*ast.FunctionInvocation)
		found = readOperand(n.Interface(), bound) != nil || isCall && readsArguments(fn)
		return !found
	})
	return found
}

// copyWrap deep-copies the AST value v, wrapping each operand [readOperand] selects and
// marking each call of a function that [readsArguments].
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
		wrap := readOperand(v.Interface(), bound) != nil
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
		if wrap {
			operand := readOperand(cp.Interface(), bound)
			*operand = &ast.FunctionInvocation{Name: freshEntityFunction, Args: []ast.Expression{*operand}}
		}
		if fn, isCall := cp.Interface().(*ast.FunctionInvocation); isCall && readsArguments(fn) {
			fn.Namespace = append([]string{freshNamespace}, fn.Namespace...)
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
