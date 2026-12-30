package cyphergen

import (
	"cmp"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// eval_query.go — clause-at-a-time evaluation of a single query: MATCH by
// enumeration, the updating clauses row by row, and the final projection.

// row is one record: variable name to value.
type row map[string]any

type evaluator struct {
	g       *wgraph
	params  map[string]any
	newNode func() uint64
	newRel  func() uint64
	// written records, for the current updating clause, the value each
	// (entity, key) last received and from which row, to detect writes
	// whose result depends on row order.
	written map[string]writeRec
}

type writeRec struct {
	val    any
	row    int
	before *any // the value the rows before row left, nil when none wrote
}

// typeErrVal is a type error carried as a value through the logical
// operators, so that `false AND <type error>` can be told apart from a type
// error no evaluation order avoids.
type typeErrVal struct{ msg string }

// clausePos returns the source offset of a clause.
func clausePos(c ast.Node) uint32 {
	switch v := c.(type) {
	case *ast.Match:
		return v.Pos.Offset
	case *ast.OptionalMatch:
		return v.Pos.Offset
	case *ast.Unwind:
		return v.Pos.Offset
	case *ast.With:
		return v.Pos.Offset
	case *ast.Call:
		return v.Pos.Offset
	case *ast.CallSubquery:
		return v.Pos.Offset
	case *ast.Create:
		return v.Pos.Offset
	case *ast.Merge:
		return v.Pos.Offset
	case *ast.Set:
		return v.Pos.Offset
	case *ast.Remove:
		return v.Pos.Offset
	case *ast.Delete:
		return v.Pos.Offset
	case *ast.DetachDelete:
		return v.Pos.Offset
	case *ast.Foreach:
		return v.Pos.Offset
	}
	return 0
}

func (e *evaluator) singleQuery(q *ast.SingleQuery) (Rows, error) {
	if len(q.With) > 0 {
		return Rows{}, fmt.Errorf("%w: WITH", ErrUnsupported)
	}
	clauses := make([]ast.Node, 0, len(q.ReadingClauses)+len(q.UpdatingClauses))
	for _, c := range q.ReadingClauses {
		clauses = append(clauses, c)
	}
	for _, c := range q.UpdatingClauses {
		clauses = append(clauses, c)
	}
	slices.SortStableFunc(clauses, func(a, b ast.Node) int { return cmp.Compare(clausePos(a), clausePos(b)) })
	rows := []row{{}}
	for _, c := range clauses {
		var err error
		switch x := c.(type) {
		case *ast.Match:
			if len(x.Hints) > 0 {
				return Rows{}, fmt.Errorf("%w: MATCH hint", ErrUnsupported)
			}
			rows, err = e.match(rows, x.Pattern, x.Where)
		case *ast.Create:
			rows, err = e.create(rows, x)
		case *ast.Merge:
			rows, err = e.merge(rows, x)
		case *ast.Set:
			err = e.set(rows, x)
		case *ast.Remove:
			err = e.remove(rows, x)
		case *ast.Delete:
			err = e.del(rows, x.Expressions, false)
		case *ast.DetachDelete:
			err = e.del(rows, x.Expressions, true)
		default:
			return Rows{}, fmt.Errorf("%w: clause %T", ErrUnsupported, c)
		}
		if err != nil {
			return Rows{}, err
		}
	}
	if q.Return == nil {
		return Rows{}, nil
	}
	return e.project(rows, q.Return.Projection)
}

// ─── MATCH ──────────────────────────────────────────────────────────────────

func (e *evaluator) match(in []row, p *ast.Pattern, where *ast.Where) ([]row, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: MATCH without a pattern", ErrUnsupported)
	}
	for _, pp := range p.Paths {
		if pp.Variable != nil || pp.Shortest != ast.ShortestNone {
			return nil, fmt.Errorf("%w: named or shortest path", ErrUnsupported)
		}
	}
	var out []row
	for _, r := range in {
		used := map[uint64]bool{}
		cur := cloneRow(r)
		err := e.matchPaths(cur, p.Paths, 0, used, func(m row) error {
			if where != nil {
				ok, err := e.predicate(where.Predicate, m)
				if err != nil || !ok {
					return err
				}
			}
			out = append(out, cloneRow(m))
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func cloneRow(r row) row {
	out := make(row, len(r))
	for k, v := range r {
		out[k] = v
	}
	return out
}

// predicate evaluates a WHERE predicate: true keeps the row. A type error is
// ErrUnsupported: whether an engine evaluates the failing operand at all
// depends on its plan (a conjunct pushed below a join, a short-circuited AND).
func (e *evaluator) predicate(x ast.Expression, r row) (bool, error) {
	v, err := e.eval(x, r)
	if err != nil {
		return false, err
	}
	switch b := v.(type) {
	case bool:
		return b, nil
	case nil:
		return false, nil
	case typeErrVal:
		return false, fmt.Errorf("%w: type error in WHERE (%s) is plan-dependent", ErrUnsupported, b.msg)
	}
	return false, fmt.Errorf("%w: WHERE predicate of type %T is plan-dependent", ErrUnsupported, v)
}

func (e *evaluator) matchPaths(r row, paths []*ast.PathPattern, i int, used map[uint64]bool, emit func(row) error) error {
	if i == len(paths) {
		return emit(r)
	}
	head := paths[i].Head
	if head == nil || head.Node == nil {
		return fmt.Errorf("%w: empty path", ErrUnsupported)
	}
	next := func(r row) error { return e.matchPaths(r, paths, i+1, used, emit) }
	return e.matchNode(r, head.Node, nil, func(r row, id uint64) error {
		return e.matchSteps(r, head.Next, id, used, next)
	})
}

// matchNode binds node pattern np: to at (the end of the previous step) when
// at is set, else to every node; a bound variable restricts the candidates
// to its value.
func (e *evaluator) matchNode(r row, np *ast.NodePattern, at *uint64, k func(row, uint64) error) error {
	var name string
	if np.Variable != nil {
		name = *np.Variable
	}
	if name != "" {
		if bv, bound := r[name]; bound {
			ref, ok := bv.(NodeRef)
			if !ok {
				if bv == nil {
					return nil
				}
				return evalErrorf("TypeError: %s is not a node", name)
			}
			if at != nil && *at != ref.ID {
				return nil
			}
			ok, err := e.nodeMatches(np, ref.ID, r)
			if err != nil || !ok {
				return err
			}
			return k(r, ref.ID)
		}
	}
	try := func(id uint64) error {
		ok, err := e.nodeMatches(np, id, r)
		if err != nil || !ok {
			return err
		}
		if name == "" {
			return k(r, id)
		}
		r[name] = NodeRef{ID: id}
		err = k(r, id)
		delete(r, name)
		return err
	}
	if at != nil {
		return try(*at)
	}
	for _, id := range e.g.liveNodeIDs() {
		if err := try(id); err != nil {
			return err
		}
	}
	return nil
}

func (e *evaluator) nodeMatches(np *ast.NodePattern, id uint64, r row) (bool, error) {
	n := e.g.nodes[id]
	if n == nil || n.deleted {
		return false, nil
	}
	for _, l := range np.Labels {
		if !slices.Contains(n.labels, l) {
			return false, nil
		}
	}
	return e.propsMatch(np.Properties, n.props, r)
}

// propsMatch reports whether every entry of a pattern's property map equals
// (openCypher =, so a null never matches) the entity's property.
func (e *evaluator) propsMatch(m ast.Expression, props map[string]any, r row) (bool, error) {
	if m == nil {
		return true, nil
	}
	mv, err := e.eval(m, r)
	if err != nil {
		return false, err
	}
	mp, ok := mv.(map[string]any)
	if !ok {
		return false, evalErrorf("TypeError: pattern properties of type %T", mv)
	}
	for k, want := range mp {
		eq, err := equal(props[k], want)
		if err != nil {
			return false, err
		}
		if eq != triTrue {
			return false, nil
		}
	}
	return true, nil
}

// matchSteps matches the relationship steps from el on, starting at node from.
func (e *evaluator) matchSteps(r row, el *ast.PathElement, from uint64, used map[uint64]bool, k func(row) error) error {
	if el == nil {
		return k(r)
	}
	rp := el.Relationship
	if rp == nil || el.Node == nil {
		return fmt.Errorf("%w: malformed path element", ErrUnsupported)
	}
	cont := func(r row, to uint64) error {
		return e.matchNode(r, el.Node, &to, func(r row, _ uint64) error {
			return e.matchSteps(r, el.Next, to, used, k)
		})
	}
	if rp.Range == nil {
		return e.matchHop(r, rp, from, used, cont)
	}
	return e.matchVarLength(r, rp, from, used, cont)
}

// hops returns the traversals of node from that rp's direction admits, as
// (relationship, other end) pairs: an undirected pattern traverses a
// relationship from each end, a self-loop once (TCK Match2 [3],
// CountingSubgraphMatches1 [1]–[3]).
func (e *evaluator) hops(rp *ast.RelationshipPattern, from uint64) [][2]uint64 {
	var out [][2]uint64
	for _, rid := range e.g.incident(from) {
		rel := e.g.rels[rid]
		switch rp.Direction {
		case ast.RelDirectionOutgoing:
			if rel.src == from {
				out = append(out, [2]uint64{rid, rel.dst})
			}
		case ast.RelDirectionIncoming:
			if rel.dst == from {
				out = append(out, [2]uint64{rid, rel.src})
			}
		default:
			if rel.src == from {
				out = append(out, [2]uint64{rid, rel.dst})
			} else {
				out = append(out, [2]uint64{rid, rel.src})
			}
		}
	}
	return out
}

func (e *evaluator) relMatches(rp *ast.RelationshipPattern, rid uint64, r row) (bool, error) {
	rel := e.g.rels[rid]
	if len(rp.Types) > 0 && !slices.Contains(rp.Types, rel.typ) {
		return false, nil
	}
	return e.propsMatch(rp.Properties, rel.props, r)
}

func (e *evaluator) matchHop(r row, rp *ast.RelationshipPattern, from uint64, used map[uint64]bool, k func(row, uint64) error) error {
	var name string
	if rp.Variable != nil {
		name = *rp.Variable
	}
	var boundRef *RelRef
	if name != "" {
		if bv, bound := r[name]; bound {
			ref, ok := bv.(RelRef)
			if !ok {
				return nil
			}
			boundRef = &ref
		}
	}
	for _, h := range e.hops(rp, from) {
		rid, to := h[0], h[1]
		if used[rid] || (boundRef != nil && boundRef.ID != rid) {
			continue
		}
		ok, err := e.relMatches(rp, rid, r)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		used[rid] = true
		if name != "" && boundRef == nil {
			r[name] = RelRef{ID: rid}
		}
		err = k(r, to)
		if name != "" && boundRef == nil {
			delete(r, name)
		}
		used[rid] = false
		if err != nil {
			return err
		}
	}
	return nil
}

// matchVarLength enumerates the trails of rp's length range from node from:
// every relationship distinct within the trail and from every relationship
// the clause already matched (relationship isomorphism within one MATCH).
func (e *evaluator) matchVarLength(r row, rp *ast.RelationshipPattern, from uint64, used map[uint64]bool, k func(row, uint64) error) error {
	lo, hi := int64(1), int64(-1)
	if rp.Range.Min != nil {
		lo = *rp.Range.Min
	}
	if rp.Range.Max == nil {
		return fmt.Errorf("%w: unbounded variable-length relationship", ErrUnsupported)
	}
	hi = *rp.Range.Max
	if lo < 0 || hi < lo {
		return fmt.Errorf("%w: variable-length range %d..%d", ErrUnsupported, lo, hi)
	}
	var name string
	if rp.Variable != nil {
		name = *rp.Variable
		if _, bound := r[name]; bound {
			return fmt.Errorf("%w: bound variable-length relationship variable", ErrUnsupported)
		}
	}
	var trail []any
	var walk func(at uint64, depth int64) error
	walk = func(at uint64, depth int64) error {
		if depth >= lo {
			if name != "" {
				r[name] = slices.Clone(trail)
			}
			err := k(r, at)
			if name != "" {
				delete(r, name)
			}
			if err != nil {
				return err
			}
		}
		if depth == hi {
			return nil
		}
		for _, h := range e.hops(rp, at) {
			rid, to := h[0], h[1]
			if used[rid] {
				continue
			}
			ok, err := e.relMatches(rp, rid, r)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			used[rid] = true
			trail = append(trail, RelRef{ID: rid})
			err = walk(to, depth+1)
			trail = trail[:len(trail)-1]
			used[rid] = false
			if err != nil {
				return err
			}
		}
		return nil
	}
	return walk(from, 0)
}

// ─── updating clauses ───────────────────────────────────────────────────────

func (e *evaluator) create(in []row, c *ast.Create) ([]row, error) {
	if c.Pattern == nil {
		return nil, fmt.Errorf("%w: CREATE without a pattern", ErrUnsupported)
	}
	out := make([]row, 0, len(in))
	for _, r := range in {
		cur := cloneRow(r)
		for _, pp := range c.Pattern.Paths {
			if err := e.createPath(cur, pp); err != nil {
				return nil, err
			}
		}
		out = append(out, cur)
	}
	return out, nil
}

// createPath creates every unbound node and every relationship of pp, binding
// their variables in r.
func (e *evaluator) createPath(r row, pp *ast.PathPattern) error {
	if pp.Variable != nil || pp.Shortest != ast.ShortestNone {
		return fmt.Errorf("%w: named path in CREATE", ErrUnsupported)
	}
	var prev uint64
	for el := pp.Head; el != nil; el = el.Next {
		id, err := e.createNode(r, el.Node)
		if err != nil {
			return err
		}
		if el.Relationship != nil {
			if err := e.createRel(r, el.Relationship, prev, id); err != nil {
				return err
			}
		}
		prev = id
	}
	return nil
}

func (e *evaluator) createNode(r row, np *ast.NodePattern) (uint64, error) {
	if np.Variable != nil {
		if bv, bound := r[*np.Variable]; bound {
			ref, ok := bv.(NodeRef)
			if !ok {
				return 0, evalErrorf("TypeError: %s is not a node", *np.Variable)
			}
			if len(np.Labels) > 0 || np.Properties != nil {
				return 0, fmt.Errorf("%w: CREATE of a bound node with labels or properties", ErrUnsupported)
			}
			if n := e.g.nodes[ref.ID]; n == nil || n.deleted {
				return 0, evalErrorf("EntityNotFound: node %d", ref.ID)
			}
			return ref.ID, nil
		}
	}
	props, err := e.patternProps(np.Properties, r)
	if err != nil {
		return 0, err
	}
	labels := slices.Clone(np.Labels)
	slices.Sort(labels)
	labels = slices.Compact(labels)
	id := e.newNode()
	if _, taken := e.g.nodes[id]; taken {
		return 0, fmt.Errorf("cyphergen: allocated node id %d is in use", id)
	}
	e.g.nodes[id] = &wnode{labels: labels, props: props, created: true}
	e.g.createdNodes = append(e.g.createdNodes, id)
	e.g.dirty = true
	if np.Variable != nil {
		r[*np.Variable] = NodeRef{ID: id}
	}
	return id, nil
}

func (e *evaluator) createRel(r row, rp *ast.RelationshipPattern, left, right uint64) error {
	if len(rp.Types) != 1 || rp.Range != nil {
		return evalErrorf("SyntaxError: a created relationship needs exactly one type and no length")
	}
	if rp.Variable != nil {
		if _, bound := r[*rp.Variable]; bound {
			return evalErrorf("SyntaxError: relationship variable %s already bound", *rp.Variable)
		}
	}
	src, dst := left, right
	switch rp.Direction {
	case ast.RelDirectionIncoming:
		src, dst = right, left
	case ast.RelDirectionOutgoing:
	default:
		return evalErrorf("SyntaxError: a created relationship needs a direction")
	}
	props, err := e.patternProps(rp.Properties, r)
	if err != nil {
		return err
	}
	id := e.newRel()
	if _, taken := e.g.rels[id]; taken {
		return fmt.Errorf("cyphergen: allocated relationship id %d is in use", id)
	}
	e.g.rels[id] = &wrel{src: src, dst: dst, typ: rp.Types[0], props: props, created: true}
	e.g.createdRels = append(e.g.createdRels, id)
	e.g.dirty = true
	if rp.Variable != nil {
		r[*rp.Variable] = RelRef{ID: id}
	}
	return nil
}

// patternProps evaluates the property map of a created entity; a null value
// sets no property.
func (e *evaluator) patternProps(m ast.Expression, r row) (map[string]any, error) {
	out := map[string]any{}
	if m == nil {
		return out, nil
	}
	mv, err := e.eval(m, r)
	if err != nil {
		return nil, err
	}
	mp, ok := mv.(map[string]any)
	if !ok {
		return nil, evalErrorf("TypeError: pattern properties of type %T", mv)
	}
	for k, v := range mp {
		if v == nil {
			continue
		}
		if _, err := toProp(v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

// merge evaluates MERGE row by row: every match of the pattern against the
// graph as the earlier rows left it, or, when there is none, the pattern
// created.
func (e *evaluator) merge(in []row, m *ast.Merge) ([]row, error) {
	if len(m.OnCreate)+len(m.OnMatch) > 0 {
		return nil, fmt.Errorf("%w: MERGE ON CREATE/ON MATCH", ErrUnsupported)
	}
	pp := m.Pattern
	if pp == nil || pp.Variable != nil || pp.Shortest != ast.ShortestNone {
		return nil, fmt.Errorf("%w: MERGE pattern", ErrUnsupported)
	}
	if err := e.mergeNullCheck(pp, in); err != nil {
		return nil, err
	}
	var out []row
	for _, r := range in {
		var found []row
		cur := cloneRow(r)
		err := e.matchPaths(cur, []*ast.PathPattern{pp}, 0, map[uint64]bool{}, func(x row) error {
			found = append(found, cloneRow(x))
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(found) > 0 {
			out = append(out, found...)
			continue
		}
		cur = cloneRow(r)
		if err := e.createPath(cur, pp); err != nil {
			return nil, err
		}
		out = append(out, cur)
	}
	return out, nil
}

// mergeNullCheck fails a MERGE whose pattern property map evaluates a null
// value: openCypher cannot match or create it (Neo4j SemanticError "Cannot
// merge the following node because of null property value").
func (e *evaluator) mergeNullCheck(pp *ast.PathPattern, in []row) error {
	for _, r := range in {
		for el := pp.Head; el != nil; el = el.Next {
			exprs := []ast.Expression{el.Node.Properties}
			if el.Relationship != nil {
				exprs = append(exprs, el.Relationship.Properties)
			}
			for _, m := range exprs {
				if m == nil {
					continue
				}
				mv, err := e.eval(m, r)
				if err != nil {
					return err
				}
				if mp, ok := mv.(map[string]any); ok {
					for _, v := range mp {
						if v == nil {
							return fmt.Errorf("%w: MERGE with a null property value", ErrUnsupported)
						}
					}
				}
			}
		}
	}
	return nil
}

// noteWrite records that row i wrote v to the (entity, key) target k; a
// different value from another row makes the clause order-dependent.
func (e *evaluator) noteWrite(k string, v any, i int) error {
	if e.written == nil {
		e.written = map[string]writeRec{}
	}
	rec := writeRec{val: v, row: i}
	if prev, ok := e.written[k]; ok {
		// What the rows before row i left: row i may write k more than once, when two variables of it
		// are one node.
		if rec.before = prev.before; prev.row != i {
			rec.before = &prev.val
		}
		if rec.before != nil && Render(*rec.before) != Render(v) {
			return ErrOrderDependent
		}
	}
	e.written[k] = rec
	return nil
}

func entityKey(ref any) (string, bool) {
	switch x := ref.(type) {
	case NodeRef:
		return "n" + strconv.FormatUint(x.ID, 10), true
	case RelRef:
		return "r" + strconv.FormatUint(x.ID, 10), true
	}
	return "", false
}

// props returns the live property map of a node or relationship value.
func (e *evaluator) entityProps(ref any) (map[string]any, error) {
	switch x := ref.(type) {
	case NodeRef:
		n := e.g.nodes[x.ID]
		if n == nil || n.deleted {
			return nil, evalErrorf("EntityNotFound: DeletedEntityAccess node %d", x.ID)
		}
		return n.props, nil
	case RelRef:
		rel := e.g.rels[x.ID]
		if rel == nil || rel.deleted {
			return nil, evalErrorf("EntityNotFound: DeletedEntityAccess relationship %d", x.ID)
		}
		return rel.props, nil
	}
	return nil, evalErrorf("TypeError: %T is not a node or a relationship", ref)
}

func (e *evaluator) set(rows []row, s *ast.Set) error {
	e.written = nil
	for i, r := range rows {
		for _, it := range s.Items {
			if len(it.Labels) > 0 {
				if err := e.setLabels(r, it.Target, it.Labels, true, i); err != nil {
					return err
				}
				continue
			}
			p, ok := it.Target.(*ast.Property)
			if !ok || it.Operator != "=" {
				return fmt.Errorf("%w: SET %s", ErrUnsupported, it.Operator)
			}
			recv, err := e.eval(p.Receiver, r)
			if err != nil {
				return err
			}
			if recv == nil {
				continue
			}
			v, err := e.eval(it.Value, r)
			if err != nil {
				return err
			}
			if tv, ok := v.(typeErrVal); ok {
				return evalErrorf("TypeError: %s", tv.msg)
			}
			props, err := e.entityProps(recv)
			if err != nil {
				return err
			}
			ek, _ := entityKey(recv)
			if err := e.noteWrite(ek+"."+p.Key, v, i); err != nil {
				return err
			}
			if v == nil {
				delete(props, p.Key)
			} else {
				if _, err := toProp(v); err != nil {
					return err
				}
				props[p.Key] = v
			}
			e.g.dirty = true
		}
	}
	return nil
}

func (e *evaluator) setLabels(r row, target ast.Expression, labels []string, add bool, i int) error {
	recv, err := e.eval(target, r)
	if err != nil {
		return err
	}
	if recv == nil {
		return nil
	}
	ref, ok := recv.(NodeRef)
	if !ok {
		return evalErrorf("TypeError: labels of %T", recv)
	}
	n := e.g.nodes[ref.ID]
	if n == nil || n.deleted {
		return evalErrorf("EntityNotFound: DeletedEntityAccess node %d", ref.ID)
	}
	for _, l := range labels {
		if err := e.noteWrite("n"+strconv.FormatUint(ref.ID, 10)+":"+l, add, i); err != nil {
			return err
		}
		has := slices.Contains(n.labels, l)
		switch {
		case add && !has:
			n.labels = append(n.labels, l)
			slices.Sort(n.labels)
		case !add && has:
			n.labels = slices.DeleteFunc(n.labels, func(x string) bool { return x == l })
		}
	}
	e.g.dirty = true
	return nil
}

func (e *evaluator) remove(rows []row, rm *ast.Remove) error {
	e.written = nil
	for i, r := range rows {
		for _, it := range rm.Items {
			if len(it.Labels) > 0 {
				if err := e.setLabels(r, it.Target, it.Labels, false, i); err != nil {
					return err
				}
				continue
			}
			p, ok := it.Target.(*ast.Property)
			if !ok {
				return fmt.Errorf("%w: REMOVE target %T", ErrUnsupported, it.Target)
			}
			recv, err := e.eval(p.Receiver, r)
			if err != nil {
				return err
			}
			if recv == nil {
				continue
			}
			props, err := e.entityProps(recv)
			if err != nil {
				return err
			}
			ek, _ := entityKey(recv)
			if err := e.noteWrite(ek+"."+p.Key, nil, i); err != nil {
				return err
			}
			delete(props, p.Key)
			e.g.dirty = true
		}
	}
	return nil
}

// del deletes the entities rows bind: a relationship, or a node — with its
// relationships when detach. A node deleted without detach while it still has
// relationships fails the statement when it ends (checkDeletes): openCypher
// checks the constraint after the clause, so `DELETE n, r` is legal.
func (e *evaluator) del(rows []row, exprs []ast.Expression, detach bool) error {
	for _, r := range rows {
		for _, x := range exprs {
			v, err := e.eval(x, r)
			if err != nil {
				return err
			}
			switch ref := v.(type) {
			case nil:
			case NodeRef:
				n := e.g.nodes[ref.ID]
				if n == nil || n.deleted {
					continue
				}
				n.deleted = true
				if detach {
					for _, rid := range e.g.incident(ref.ID) {
						e.g.rels[rid].deleted = true
					}
				}
			case RelRef:
				rel := e.g.rels[ref.ID]
				if rel == nil || rel.deleted {
					continue
				}
				rel.deleted = true
			default:
				return evalErrorf("TypeError: DELETE of %T", v)
			}
			e.g.dirty = true
		}
	}
	return nil
}

// checkDeletes fails when a deleted node keeps a live relationship.
func (e *evaluator) checkDeletes() error {
	for rid, rel := range e.g.rels {
		if rel.deleted {
			continue
		}
		if e.g.nodes[rel.src].deleted || e.g.nodes[rel.dst].deleted {
			return evalErrorf("ConstraintValidationFailed: DeleteConnectedNode (relationship %d)", rid)
		}
	}
	return nil
}

// ─── expressions ────────────────────────────────────────────────────────────

var aggregateNamesSet = map[string]bool{"count": true, "sum": true, "min": true, "max": true, "avg": true, "collect": true}

func (e *evaluator) eval(x ast.Expression, r row) (any, error) {
	switch n := x.(type) {
	case *ast.IntLiteral:
		return n.Value, nil
	case *ast.OverflowIntLit:
		i, err := strconv.ParseInt(n.Text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: integer literal %s", ErrUnsupported, n.Text)
		}
		return i, nil
	case *ast.FloatLiteral:
		return n.Value, nil
	case *ast.StringLiteral:
		return n.Value, nil
	case *ast.BoolLiteral:
		return n.Value, nil
	case *ast.NullLiteral:
		return nil, nil
	case *ast.ListLiteral:
		out := make([]any, len(n.Elements))
		for i, el := range n.Elements {
			v, err := e.eval(el, r)
			if err != nil {
				return nil, err
			}
			if _, ok := v.(typeErrVal); ok {
				return nil, fmt.Errorf("%w: type error inside a list", ErrUnsupported)
			}
			out[i] = v
		}
		return out, nil
	case *ast.MapLiteral:
		out := make(map[string]any, len(n.Keys))
		for i, k := range n.Keys {
			v, err := e.eval(n.Values[i], r)
			if err != nil {
				return nil, err
			}
			if _, ok := v.(typeErrVal); ok {
				return nil, fmt.Errorf("%w: type error inside a map", ErrUnsupported)
			}
			out[k] = v
		}
		return out, nil
	case *ast.Parameter:
		v, ok := e.params[n.Name]
		if !ok {
			return nil, evalErrorf("ParameterMissing: $%s", n.Name)
		}
		return normParam(v)
	case *ast.Variable:
		v, ok := r[n.Name]
		if !ok {
			return nil, evalErrorf("SyntaxError: UndefinedVariable %s", n.Name)
		}
		return v, nil
	case *ast.Property:
		recv, err := e.eval(n.Receiver, r)
		if err != nil {
			return nil, err
		}
		switch rv := recv.(type) {
		case nil:
			return nil, nil
		case NodeRef, RelRef:
			props, err := e.entityProps(rv)
			if err != nil {
				return nil, err
			}
			v := props[n.Key]
			if _, ok := v.(unsupportedValue); ok {
				return nil, ErrUnsupported
			}
			return v, nil
		case map[string]any:
			return rv[n.Key], nil
		}
		return nil, evalErrorf("TypeError: property %s of %T", n.Key, recv)
	case *ast.LabelPredicate:
		recv, err := e.eval(n.Receiver, r)
		if err != nil {
			return nil, err
		}
		switch rv := recv.(type) {
		case nil:
			return nil, nil
		case NodeRef:
			node := e.g.nodes[rv.ID]
			if node == nil || node.deleted {
				return nil, evalErrorf("EntityNotFound: DeletedEntityAccess node %d", rv.ID)
			}
			for _, l := range n.Labels {
				if !slices.Contains(node.labels, l) {
					return false, nil
				}
			}
			return true, nil
		}
		return nil, fmt.Errorf("%w: label predicate on %T", ErrUnsupported, recv)
	case *ast.FunctionInvocation:
		return e.function(n, r)
	case *ast.UnaryOp:
		return e.unary(n, r)
	case *ast.BinaryOp:
		return e.binary(n, r)
	}
	return nil, fmt.Errorf("%w: expression %T", ErrUnsupported, x)
}

func (e *evaluator) function(n *ast.FunctionInvocation, r row) (any, error) {
	name := strings.ToLower(n.Name)
	if len(n.Namespace) > 0 || aggregateNamesSet[name] {
		return nil, fmt.Errorf("%w: function %s outside an aggregating projection", ErrUnsupported, n.Name)
	}
	if name != "id" || len(n.Args) != 1 || n.Distinct {
		return nil, fmt.Errorf("%w: function %s", ErrUnsupported, n.Name)
	}
	v, err := e.eval(n.Args[0], r)
	if err != nil {
		return nil, err
	}
	switch x := v.(type) {
	case nil:
		return nil, nil
	case NodeRef:
		return int64(x.ID), nil //nolint:gosec // G115: engine and model ids are allocated far below 2^63
	case RelRef:
		return int64(x.ID), nil //nolint:gosec // G115: engine and model ids are allocated far below 2^63
	}
	return nil, evalErrorf("TypeError: id() of %T", v)
}

// logical converts an operand of a logical operator to a tri, or to a type
// error value.
func logical(v any) (tri, *typeErrVal) {
	switch b := v.(type) {
	case nil:
		return triNull, nil
	case bool:
		return triOf(b), nil
	case typeErrVal:
		return 0, &b
	}
	return 0, &typeErrVal{msg: fmt.Sprintf("logical operand of type %T", v)}
}

func (e *evaluator) unary(n *ast.UnaryOp, r row) (any, error) {
	v, err := e.eval(n.Operand, r)
	if err != nil {
		return nil, err
	}
	switch strings.ToUpper(n.Operator) {
	case "NOT":
		t, te := logical(v)
		if te != nil {
			return *te, nil
		}
		return triNot(t).value(), nil
	case "IS NULL":
		if _, ok := v.(typeErrVal); ok {
			return v, nil
		}
		return v == nil, nil
	case "IS NOT NULL":
		if _, ok := v.(typeErrVal); ok {
			return v, nil
		}
		return v != nil, nil
	case "-":
		switch x := v.(type) {
		case nil:
			return nil, nil
		case int64:
			if x == math.MinInt64 {
				return nil, evalErrorf("ArithmeticError: integer overflow negating %d", x)
			}
			return -x, nil
		case float64:
			return -x, nil
		case typeErrVal:
			return x, nil
		}
		return typeErrVal{msg: fmt.Sprintf("unary minus of %T", v)}, nil
	}
	return nil, fmt.Errorf("%w: unary %s", ErrUnsupported, n.Operator)
}

func (e *evaluator) binary(n *ast.BinaryOp, r row) (any, error) {
	op := strings.ToUpper(n.Operator)
	l, err := e.eval(n.Left, r)
	if err != nil {
		return nil, err
	}
	rv, err := e.eval(n.Right, r)
	if err != nil {
		return nil, err
	}
	switch op {
	case "AND", "OR", "XOR":
		lt, lte := logical(l)
		rt, rte := logical(rv)
		if lte != nil || rte != nil {
			// A type error an implementation may skip by short-circuiting
			// (false AND x, true OR x) is not decidable; otherwise it stands.
			dominant := (op == "AND" && ((lte == nil && lt == triFalse) || (rte == nil && rt == triFalse))) ||
				(op == "OR" && ((lte == nil && lt == triTrue) || (rte == nil && rt == triTrue)))
			if dominant {
				return nil, fmt.Errorf("%w: short-circuited type error", ErrUnsupported)
			}
			if lte != nil {
				return *lte, nil
			}
			return *rte, nil
		}
		switch op {
		case "AND":
			return triAnd(lt, rt).value(), nil
		case "OR":
			return triOr(lt, rt).value(), nil
		}
		if lt == triNull || rt == triNull {
			return nil, nil
		}
		return lt != rt, nil
	}
	if _, ok := l.(typeErrVal); ok {
		return nil, fmt.Errorf("%w: type error operand", ErrUnsupported)
	}
	if _, ok := rv.(typeErrVal); ok {
		return nil, fmt.Errorf("%w: type error operand", ErrUnsupported)
	}
	switch op {
	case "=", "<>", "<", "<=", ">", ">=":
		return compareOp(op, l, rv)
	case "IN":
		return in(l, rv)
	}
	return nil, fmt.Errorf("%w: operator %s", ErrUnsupported, n.Operator)
}

// in evaluates x IN list: true when an element equals x, else null when a
// comparison was null, else false (openCypher 9; TCK List11/Null3).
func in(x, list any) (any, error) {
	if list == nil {
		return nil, nil
	}
	l, ok := list.([]any)
	if !ok {
		return typeErrVal{msg: fmt.Sprintf("IN over %T", list)}, nil
	}
	sawNull := false
	for _, el := range l {
		eq, err := equal(x, el)
		if err != nil {
			return nil, err
		}
		switch eq {
		case triTrue:
			return true, nil
		case triNull:
			sawNull = true
		}
	}
	if sawNull {
		return nil, nil
	}
	return false, nil
}

// ─── projection ─────────────────────────────────────────────────────────────

// projected is one output row: its cells and, for the ORDER BY of a
// projection that neither aggregates nor is DISTINCT, the input row.
type projected struct {
	cells []any
	env   row
}

func columnName(it *ast.ProjectionItem) string {
	switch {
	case it.Alias != nil:
		return *it.Alias
	case it.Text != "":
		return it.Text
	}
	return it.Expr.String()
}

type aggItem struct {
	name     string
	distinct bool
	star     bool
	arg      ast.Expression
}

// aggregateOf returns the aggregate an item is, false for a plain expression,
// and ErrUnsupported for an aggregate nested inside an expression.
func aggregateOf(x ast.Expression) (aggItem, bool, error) {
	if f, ok := x.(*ast.FunctionInvocation); ok && len(f.Namespace) == 0 && aggregateNamesSet[strings.ToLower(f.Name)] {
		a := aggItem{name: strings.ToLower(f.Name), distinct: f.Distinct, star: f.CountStar}
		if !a.star {
			if len(f.Args) != 1 {
				return aggItem{}, false, fmt.Errorf("%w: %s arity", ErrUnsupported, f.Name)
			}
			a.arg = f.Args[0]
		}
		return a, true, nil
	}
	for n := range ast.Walk(x) {
		if f, ok := n.(*ast.FunctionInvocation); ok && aggregateNamesSet[strings.ToLower(f.Name)] && len(f.Namespace) == 0 {
			return aggItem{}, false, fmt.Errorf("%w: nested aggregate", ErrUnsupported)
		}
	}
	return aggItem{}, false, nil
}

func (e *evaluator) project(in []row, p *ast.Projection) (Rows, error) {
	if p.All {
		return Rows{}, fmt.Errorf("%w: RETURN *", ErrUnsupported)
	}
	res := Rows{Columns: make([]string, len(p.Items)), UnorderedList: make([]bool, len(p.Items))}
	aggs := make([]*aggItem, len(p.Items))
	hasAgg := false
	for i, it := range p.Items {
		res.Columns[i] = columnName(it)
		a, ok, err := aggregateOf(it.Expr)
		if err != nil {
			return Rows{}, err
		}
		if ok {
			aggs[i] = &a
			hasAgg = true
			res.UnorderedList[i] = a.name == "collect"
		}
	}
	var out []projected
	var err error
	if hasAgg {
		out, err = e.aggregate(in, p, aggs)
	} else {
		out, err = e.plain(in, p)
	}
	if err != nil {
		return Rows{}, err
	}
	if p.Distinct && !hasAgg {
		out = distinctRows(out)
	}
	if len(p.OrderBy) == 0 {
		if p.Skip != nil || p.Limit != nil {
			return Rows{}, fmt.Errorf("%w: SKIP or LIMIT without ORDER BY", ErrUnsupported)
		}
		for _, pr := range out {
			res.Data = append(res.Data, pr.cells)
		}
		return res, nil
	}
	return e.order(&res, out, p, hasAgg || p.Distinct)
}

func (e *evaluator) plain(in []row, p *ast.Projection) ([]projected, error) {
	out := make([]projected, 0, len(in))
	for _, r := range in {
		cells := make([]any, len(p.Items))
		for i, it := range p.Items {
			v, err := e.eval(it.Expr, r)
			if err != nil {
				return nil, err
			}
			if tv, ok := v.(typeErrVal); ok {
				return nil, evalErrorf("TypeError: %s", tv.msg)
			}
			cells[i] = v
		}
		out = append(out, projected{cells: cells, env: r})
	}
	return out, nil
}

// distinctRows keeps one row per equivalence class of rows; a cell whose class
// members differ in representation becomes an Alt.
func distinctRows(in []projected) []projected {
	idx := map[string]int{}
	var out []projected
	var seen [][]map[string]any
	for _, pr := range in {
		var b strings.Builder
		for _, c := range pr.cells {
			b.WriteString(equivKey(c))
			b.WriteByte(0)
		}
		k := b.String()
		if i, ok := idx[k]; ok {
			for j, c := range pr.cells {
				seen[i][j][Render(c)] = c
			}
			continue
		}
		idx[k] = len(out)
		out = append(out, projected{cells: pr.cells})
		reps := make([]map[string]any, len(pr.cells))
		for j, c := range pr.cells {
			reps[j] = map[string]any{Render(c): c}
		}
		seen = append(seen, reps)
	}
	for i := range out {
		for j := range out[i].cells {
			out[i].cells[j] = altOf(seen[i][j])
		}
	}
	return out
}

// altOf returns the single value of reps, or an Alt of every representation,
// in render order.
func altOf(reps map[string]any) any {
	if len(reps) == 1 {
		for _, v := range reps {
			return v
		}
	}
	keys := make([]string, 0, len(reps))
	for k := range reps {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	alt := make(Alt, len(keys))
	for i, k := range keys {
		alt[i] = reps[k]
	}
	return alt
}

type group struct {
	keys []map[string]any // per item: representations seen (grouping items only)
	vals [][]any          // per item: aggregate argument values
	n    int64
}

func (e *evaluator) aggregate(in []row, p *ast.Projection, aggs []*aggItem) ([]projected, error) {
	idx := map[string]*group{}
	var order []*group
	for _, r := range in {
		key := make([]any, len(p.Items))
		var b strings.Builder
		for i, it := range p.Items {
			if aggs[i] != nil {
				continue
			}
			v, err := e.eval(it.Expr, r)
			if err != nil {
				return nil, err
			}
			if tv, ok := v.(typeErrVal); ok {
				return nil, evalErrorf("TypeError: %s", tv.msg)
			}
			key[i] = v
			b.WriteString(equivKey(v))
			b.WriteByte(0)
		}
		g, ok := idx[b.String()]
		if !ok {
			g = &group{keys: make([]map[string]any, len(p.Items)), vals: make([][]any, len(p.Items))}
			idx[b.String()] = g
			order = append(order, g)
		}
		g.n++
		for i := range p.Items {
			if aggs[i] == nil {
				if g.keys[i] == nil {
					g.keys[i] = map[string]any{}
				}
				g.keys[i][Render(key[i])] = key[i]
				continue
			}
			if aggs[i].star {
				continue
			}
			v, err := e.eval(aggs[i].arg, r)
			if err != nil {
				return nil, err
			}
			if tv, ok := v.(typeErrVal); ok {
				return nil, evalErrorf("TypeError: %s", tv.msg)
			}
			g.vals[i] = append(g.vals[i], v)
		}
	}
	hasKey := slices.ContainsFunc(aggs, func(a *aggItem) bool { return a == nil })
	if len(order) == 0 && !hasKey {
		order = append(order, &group{keys: make([]map[string]any, len(p.Items)), vals: make([][]any, len(p.Items))})
	}
	out := make([]projected, 0, len(order))
	for _, g := range order {
		cells := make([]any, len(p.Items))
		for i := range p.Items {
			if aggs[i] == nil {
				cells[i] = altOf(g.keys[i])
				continue
			}
			v, err := aggResult(aggs[i], g.vals[i], g.n)
			if err != nil {
				return nil, err
			}
			cells[i] = v
		}
		out = append(out, projected{cells: cells})
	}
	return out, nil
}

// aggResult computes one aggregate over the values of a group (CIP2016-06-14,
// Aggregation: nulls removed; DISTINCT removes equivalent duplicates).
func aggResult(a *aggItem, vals []any, rows int64) (any, error) {
	if a.star {
		return rows, nil
	}
	nonNull := make([]any, 0, len(vals))
	seen := map[string]bool{}
	for _, v := range vals {
		if v == nil {
			continue
		}
		if a.distinct {
			k := equivKey(v)
			if seen[k] {
				continue
			}
			seen[k] = true
		}
		nonNull = append(nonNull, v)
	}
	switch a.name {
	case "count":
		return int64(len(nonNull)), nil
	case "collect":
		if a.distinct {
			return nil, fmt.Errorf("%w: collect(DISTINCT)", ErrUnsupported)
		}
		for _, v := range nonNull {
			if orderUnsupported(v) {
				return nil, ErrUnsupported
			}
		}
		return nonNull, nil
	case "min", "max":
		return minMax(nonNull, a.name == "max")
	case "sum":
		// DISTINCT keeps one of 1 and 1.0: a float makes the sum a float also when it is
		// the one dropped (rmp #4166).
		return sum(nonNull, slices.ContainsFunc(vals, func(v any) bool { _, ok := v.(float64); return ok }))
	case "avg":
		return avg(nonNull)
	}
	return nil, fmt.Errorf("%w: aggregate %s", ErrUnsupported, a.name)
}

// minMax returns the least or greatest value under orderability (TCK
// Aggregation2 [11]/[12]); equivalent values of different representations
// tie, and openCypher does not say which one is kept.
func minMax(vals []any, isMax bool) (any, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	for _, v := range vals {
		if orderUnsupported(v) {
			return nil, ErrUnsupported
		}
	}
	best := vals[0]
	for _, v := range vals[1:] {
		c := order(v, best)
		if (isMax && c > 0) || (!isMax && c < 0) {
			best = v
		}
	}
	reps := map[string]any{}
	for _, v := range vals {
		if order(v, best) == 0 {
			reps[Render(v)] = v
		}
	}
	return altOf(reps), nil
}

// onlyNumbers returns ErrUnsupported unless every one of vals is a number: sum and
// avg refuse any other value but a duration (rmp #3919), and the evaluator has no
// durations.
func onlyNumbers(vals []any) error {
	for _, v := range vals {
		if !isNumber(v) {
			return fmt.Errorf("%w: sum or avg of a value that is not a number", ErrUnsupported)
		}
	}
	return nil
}

// floatSpecial returns the IEEE-754 result of summing nums when it is NaN or
// an infinity, independent of order, and false otherwise.
func floatSpecial(nums []any) (float64, bool) {
	pos, neg := false, false
	for _, v := range nums {
		f, ok := v.(float64)
		if !ok {
			continue
		}
		switch {
		case math.IsNaN(f):
			return math.NaN(), true
		case math.IsInf(f, 1):
			pos = true
		case math.IsInf(f, -1):
			neg = true
		}
	}
	switch {
	case pos && neg:
		return math.NaN(), true
	case pos:
		return math.Inf(1), true
	case neg:
		return math.Inf(-1), true
	}
	return 0, false
}

// exactSum returns the exact sum of finite numbers and the sum of their
// magnitudes.
func exactSum(nums []any) (sum, mag *big.Float) {
	sum, mag = new(big.Float).SetPrec(2048), new(big.Float).SetPrec(2048)
	for _, v := range nums {
		x := bigOf(v)
		sum.Add(sum, x)
		mag.Add(mag, new(big.Float).Abs(x))
	}
	return sum, mag
}

// sumTolerance bounds the rounding error of a float accumulation of n terms
// of total magnitude mag, in any order (n·u·Σ|x|, Higham, "Accuracy and
// Stability of Numerical Algorithms", §4.2), with a margin.
func sumTolerance(n int, mag float64) float64 {
	const u = 0x1p-52
	return float64(n+2) * u * mag
}

// sum returns the sum of nums, the values that DISTINCT keeps: their exact total when float,
// which reports whether a float was seen, is false, and an error when that total is no Int64.
// The order of the values decides nothing but the rounding of a float (rmp #4166).
func sum(nums []any, float bool) (any, error) {
	if err := onlyNumbers(nums); err != nil {
		return nil, err
	}
	if len(nums) == 0 {
		return int64(0), nil
	}
	if !float {
		s := new(big.Int)
		for _, v := range nums {
			i, ok := v.(int64)
			if !ok {
				return nil, fmt.Errorf("%w: a float in a sum without floats", ErrUnsupported)
			}
			s.Add(s, big.NewInt(i))
		}
		if !s.IsInt64() {
			return nil, evalErrorf("ArithmeticError: the sum %v is no Int64", s)
		}
		return s.Int64(), nil
	}
	if f, ok := floatSpecial(nums); ok {
		return f, nil
	}
	total, magnitude := exactSum(nums)
	sf, _ := total.Float64()
	mf, _ := magnitude.Float64()
	return Approx{V: sf, Tol: sumTolerance(len(nums), mf)}, nil
}

func avg(nums []any) (any, error) {
	if err := onlyNumbers(nums); err != nil {
		return nil, err
	}
	if len(nums) == 0 {
		return nil, nil
	}
	if f, ok := floatSpecial(nums); ok {
		return f, nil
	}
	s, mag := exactSum(nums)
	n := new(big.Float).SetInt64(int64(len(nums)))
	mean, _ := new(big.Float).SetPrec(2048).Quo(s, n).Float64()
	mf, _ := mag.Float64()
	tol := sumTolerance(len(nums), mf)/float64(len(nums)) + 4*0x1p-52*math.Abs(mean)
	return Approx{V: mean, Tol: tol}, nil
}

// order sorts out by the projection's ORDER BY under orderability, groups the
// rows its keys do not separate, and applies SKIP and LIMIT.
func (e *evaluator) order(res *Rows, out []projected, p *ast.Projection, collapsed bool) (Rows, error) {
	keys := make([][]any, len(out))
	for i, pr := range out {
		env := row{}
		if !collapsed {
			for k, v := range pr.env {
				env[k] = v
			}
		}
		for j, c := range res.Columns {
			env[c] = pr.cells[j]
		}
		keys[i] = make([]any, len(p.OrderBy))
		for j, s := range p.OrderBy {
			v, err := e.eval(s.Expr, env)
			if err != nil {
				return Rows{}, err
			}
			if tv, ok := v.(typeErrVal); ok {
				return Rows{}, evalErrorf("TypeError: %s", tv.msg)
			}
			if orderUnsupported(v) || !orderable(v) {
				return Rows{}, fmt.Errorf("%w: ORDER BY over an unorderable value", ErrUnsupported)
			}
			keys[i][j] = v
		}
	}
	perm := make([]int, len(out))
	for i := range perm {
		perm[i] = i
	}
	cmpKeys := func(a, b []any) int {
		for j, s := range p.OrderBy {
			c := order(sortVal(a[j]), sortVal(b[j]))
			if s.Descending {
				c = -c
			}
			if c != 0 {
				return c
			}
		}
		return 0
	}
	slices.SortStableFunc(perm, func(a, b int) int { return cmpKeys(keys[a], keys[b]) })
	sorted := make([][]any, len(perm))
	for i, j := range perm {
		sorted[i] = keys[j]
	}
	ties := tieGroups(sorted)
	res.Keys = sortKeys(res.Columns, p.OrderBy)
	skip, err := e.count(p.Skip, 0)
	if err != nil {
		return Rows{}, err
	}
	limit, err := e.count(p.Limit, int64(len(perm)))
	if err != nil {
		return Rows{}, err
	}
	from := min(int(skip), len(perm))
	to := min(from+int(limit), len(perm))
	res.Ordered = true
	groupRows := func(g int) [][]any {
		var rows [][]any
		for i, t := range ties {
			if t == g {
				rows = append(rows, out[perm[i]].cells)
			}
		}
		return rows
	}
	if from < to {
		if from > 0 && ties[from-1] == ties[from] {
			res.Head = groupRows(ties[from])
		}
		if to < len(perm) && ties[to] == ties[to-1] {
			res.Tail = groupRows(ties[to-1])
		}
	}
	for i := from; i < to; i++ {
		res.Data = append(res.Data, out[perm[i]].cells)
		res.Ties = append(res.Ties, ties[i])
	}
	return *res, nil
}

// orderable reports whether a sort key is a value orderability places
// deterministically: no node or relationship, whose order is implementation
// specific (CIP, Maps), at any depth; an Approx or Alt is placed by its value.
func orderable(v any) bool {
	switch x := v.(type) {
	case NodeRef, RelRef:
		return false
	case []any:
		return !slices.ContainsFunc(x, func(e any) bool { return !orderable(e) })
	case map[string]any:
		for _, e := range x {
			if !orderable(e) {
				return false
			}
		}
	}
	return true
}

// sortVal returns the value a cell sorts by.
func sortVal(v any) any {
	switch x := v.(type) {
	case Approx:
		return x.V
	case Alt:
		return x[0]
	}
	return v
}

// tieGroups numbers the tie group of each row of an ordered result from the
// rows' sort keys: two rows that may come in either order share a group, and so
// does every row between them.
func tieGroups(keys [][]any) []int {
	ties := make([]int, len(keys))
	// Exact keys order rows totally, so a tie is always a tie with the next
	// row. An Approx may reach past a row whose own key is narrower.
	reach := func(i int) int {
		for j := len(keys) - 1; j > i; j-- {
			if tied(keys[i], keys[j]) {
				return j
			}
		}
		return i
	}
	if !slices.ContainsFunc(keys, func(k []any) bool {
		return slices.ContainsFunc(k, func(v any) bool { _, ok := v.(Approx); return ok })
	}) {
		reach = func(i int) int {
			if i+1 < len(keys) && tied(keys[i], keys[i+1]) {
				return i + 1
			}
			return i
		}
	}
	last := 0 // the last row known to belong to the current group
	for i := range keys {
		if i > 0 {
			ties[i] = ties[i-1]
			if i > last {
				ties[i]++
			}
		}
		last = max(last, reach(i))
	}
	return ties
}

// tied reports whether two sort-key tuples may come in either order. The first
// key that separates them decides, and an Approx within tolerance of the other
// value may separate them either way whatever keys follow: the engine sorts by
// the float it accumulated, so two averages equal here may differ there in
// their last bit. Exact keys tie only when all are equal under orderability.
func tied(a, b []any) bool {
	for j := range a {
		x, xa := a[j].(Approx)
		y, ya := b[j].(Approx)
		c := order(sortVal(a[j]), sortVal(b[j]))
		if !xa && !ya {
			if c != 0 {
				return false
			}
			continue
		}
		xf, ok1 := toFloat(sortVal(a[j]))
		yf, ok2 := toFloat(sortVal(b[j]))
		return c == 0 || ok1 && ok2 && math.Abs(xf-yf) <= x.Tol+y.Tol
	}
	return true
}

// sortKeys returns the leading sort keys that name a result column: the keys
// CompareRows can read from the engine's own rows.
func sortKeys(columns []string, by []*ast.SortItem) []SortKey {
	var out []SortKey
	for _, s := range by {
		v, ok := s.Expr.(*ast.Variable)
		if !ok {
			break
		}
		col := slices.Index(columns, v.Name)
		if col < 0 {
			break
		}
		out = append(out, SortKey{Col: col, Desc: s.Descending})
	}
	return out
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// count evaluates a SKIP or LIMIT operand: a non-negative integer.
func (e *evaluator) count(x ast.Expression, def int64) (int64, error) {
	if x == nil {
		return def, nil
	}
	v, err := e.eval(x, row{})
	if err != nil {
		return 0, err
	}
	n, ok := v.(int64)
	if !ok || n < 0 {
		return 0, evalErrorf("ArgumentError: SKIP/LIMIT %v", v)
	}
	return n, nil
}
