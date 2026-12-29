package ir

// eagerness.go — read/write isolation between the clauses of one statement
// (rmp #3732).
//
// # The semantics
//
// openCypher evaluates a statement clause by clause: a reading clause sees the
// graph as left by EVERY row of the updating clauses before it, and an updating
// clause does not change what a reading clause before it produced. TCK Create3
// [3] (`MATCH () CREATE () WITH * MATCH () CREATE ()`, +nodes 10 on two nodes)
// is reachable only that way. The executor streams rows instead, so two shapes
// break the rule unless a pipeline breaker separates the clauses:
//
//   - read → write: a read that is re-initialised per row (the inner arm of an
//     Apply, a pattern predicate) or that is evaluated live per row (a property
//     or label predicate) observes the writes earlier rows of a LATER clause
//     already made. `UNWIND range(1, 3) AS x MATCH () CREATE ()` over six nodes
//     counted 42 rows instead of 18, growing exponentially with the rows.
//   - write → read: a later reading clause runs once per row while the earlier
//     updating clause has only processed the rows before it.
//
// # The fix: Eager where a read and a write conflict
//
// The model is Neo4j's (2025.12.1, cypher-planner
// rewriter/eager/ConflictFinder.scala, isValidConflict; study only): an [Eager]
// is planned between a read and a write that can observe each other, except
// when the read is a STABLE iterator. Here the barrier is placed while the
// statement is translated, at the clause boundary, by wrapping the child plan:
//
//   - before an updating clause, when the clause's write footprint conflicts
//     with a read of the child that is not stable ([translator.isolateWrites]);
//   - before a reading clause (and a MERGE, whose search reads), when the
//     clause's read footprint conflicts with a write of the child that no
//     pipeline breaker has already completed ([translator.isolateReads]);
//     for a WITH, RETURN or UNWIND the footprint includes the property, label
//     and whole-entity reads of its expressions, ORDER BY and aggregation
//     arguments included, unless the row reads only the entity it wrote
//     ([translator.projectionReadsAfterWrites], rmp #3738);
//   - before an updating clause, when an earlier one can write what it reads or
//     writes on another row ([translator.updatesMeet], rmp #3893). CIP2015-10-27: a
//     clause sees the graph as the one before it left it, so of two clauses that set
//     one property the later one wins, whatever the rows. The body of a FOREACH is
//     run for one element after the other, and its clauses are not separated so;
//   - between a value of an updating clause that holds a subquery or a pattern and the
//     writes of the same clause, when they conflict ([translator.takeValues], rmp #4139).
//
// Stable means "initialised once, and snapshotting at Init": the operators on
// the plan's leftmost spine — the leaf scan or seek, Expand and VarLengthExpand
// (whose adjacency is resolved at Init, rmp #2317) — and everything below a
// pipeline breaker on that spine. A property or label read of the leaf's own
// variable in the Selection/Projection run directly above the leaf is stable
// too when every property and label write of the clause targets that variable:
// each row then carries a distinct leaf entity, read before that row writes it.
// Every other read is unstable: the inner arm of every Apply-family operator,
// a shortest-path search, expression reads anywhere else, pattern predicates
// and subqueries, a MERGE's search, and a procedure call.
//
// A name is not a variable: WITH, CALL and a comprehension may give the name of one to
// another. Every set of names here is of the scope at the top of the plan it describes,
// or of the scope the expression stands in, and is translated where the scope changes
// ([writeSet.rename], [boundIn], [aboveProjection]; rmp #3902, #3903).
//
// The footprints are coarse and conservative. A conflict that is not real
// costs one Eager (memory proportional to the rows, bounded by the Eager caps);
// a conflict that is missed costs a wrong answer, so every unrecognised shape
// conflicts with everything.

import (
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// readSet is the part of the graph a plan fragment or clause reads.
type readSet struct {
	props    map[string]struct{}
	labels   map[string]struct{}
	nodes    tokenLists // the labels each node read requires (empty: any node)
	rels     tokenLists // the types each relationship read admits (empty: any type)
	all      bool       // unknown read: conflicts with every write
	anyProp  bool
	anyLabel bool
	// entity is set when an expression or a pattern names a variable: whatever it reads of a
	// node or relationship — its id, its type, its identity — is gone once the
	// entity is deleted, so it conflicts with a delete and with nothing else
	// (rmp #3782).
	entity bool
}

// tokenLists is a set of lists of labels or types. The lists a statement holds are
// few however many patterns it has, and a conflict test compares every pair.
type tokenLists struct {
	lists [][]string
	seen  map[string]struct{}
}

func (s *tokenLists) add(list []string) {
	key := strings.Join(list, "\x00")
	if _, dup := s.seen[key]; dup {
		return
	}
	if s.seen == nil {
		s.seen = map[string]struct{}{}
	}
	s.seen[key] = struct{}{}
	s.lists = append(s.lists, list)
}

func (s *tokenLists) merge(o *tokenLists) {
	for _, l := range o.lists {
		s.add(l)
	}
}

func (r *readSet) empty() bool {
	return !r.all && !r.anyProp && !r.anyLabel && !r.entity && len(r.nodes.lists) == 0 && len(r.rels.lists) == 0 &&
		len(r.props) == 0 && len(r.labels) == 0
}

func (r *readSet) addProp(key string) {
	if r.props == nil {
		r.props = map[string]struct{}{}
	}
	r.props[key] = struct{}{}
}

func (r *readSet) addLabels(labels []string) {
	if len(labels) == 0 {
		return
	}
	if r.labels == nil {
		r.labels = map[string]struct{}{}
	}
	for _, l := range labels {
		r.labels[l] = struct{}{}
	}
}

func (r *readSet) merge(o *readSet) {
	r.all = r.all || o.all
	r.anyProp = r.anyProp || o.anyProp
	r.anyLabel = r.anyLabel || o.anyLabel
	r.entity = r.entity || o.entity
	r.nodes.merge(&o.nodes)
	r.rels.merge(&o.rels)
	for k := range o.props {
		r.addProp(k)
	}
	for l := range o.labels {
		r.addLabels([]string{l})
	}
}

// writeSet is the part of the graph a plan fragment or clause writes.
type writeSet struct {
	props   map[string]struct{}
	labels  map[string]struct{} // labels set or removed
	targets map[string]struct{} // variables whose entity has a property or label written, or is deleted
	nodes   tokenLists          // the labels of each created node
	rels    map[string]struct{} // the types of the created relationships ("" when unknown)
	all     bool                // unknown write: conflicts with every read
	anyProp bool
	deletes bool
	// unknownTarget reports a property, label or delete write whose target is
	// not a plain variable.
	unknownTarget bool

	// What follows says which variable each write goes through, for the comparison of
	// two updating clauses ([writeSet.meets]); "" is an entity without a variable.
	//
	// by holds the variables written for each key: propKey and labelKey, anyPropKey for
	// a write of any property. ends are the bound ends of created relationships, and
	// removed the deleted variables. lost says that the names are not those of the scope
	// the later clause reads them in.
	by            map[string]map[string]struct{}
	ends, removed map[string]struct{}
	lost          bool
}

const anyPropKey = "."

func propKey(name string) string  { return "." + name }
func labelKey(name string) string { return ":" + name }

// withName adds name to the set, which it makes if it is nil, and returns the set.
func withName(set map[string]struct{}, name string) map[string]struct{} {
	if set == nil {
		set = map[string]struct{}{}
	}
	set[name] = struct{}{}
	return set
}

// through records a write of key through the variable target.
func (w *writeSet) through(target, key string) {
	if w.by == nil {
		w.by = map[string]map[string]struct{}{}
	}
	names := w.by[key]
	names = withName(names, target)
	w.by[key] = names
}

// throughLabels is [writeSet.through] for every label of labels.
func (w *writeSet) throughLabels(target string, labels []string) {
	for _, l := range labels {
		w.through(target, labelKey(l))
	}
}

// unname turns the writes through the variable name into writes through none: what it
// holds is not what the scope around holds under the name.
func (w *writeSet) unname(name string) {
	for _, names := range w.by {
		if _, ok := names[name]; ok {
			delete(names, name)
			names[""] = struct{}{}
		}
	}
	for _, names := range []map[string]struct{}{w.ends, w.removed} {
		if _, ok := names[name]; ok {
			delete(names, name)
			names[""] = struct{}{}
		}
	}
	w.loseTarget(name)
}

// loseTarget turns the target name into an unknown one: the scope around holds another
// variable under the name, or none (rmp #3936).
func (w *writeSet) loseTarget(name string) {
	if _, ok := w.targets[name]; ok {
		delete(w.targets, name)
		w.unknownTarget = true
	}
}

// targetName returns the variable e is, or "".
func targetName(e ast.Expression) string {
	if v, ok := e.(*ast.Variable); ok {
		return v.Name
	}
	return ""
}

func (w *writeSet) empty() bool {
	return !w.all && !w.anyProp && !w.deletes && len(w.nodes.lists) == 0 && len(w.rels) == 0 &&
		len(w.props) == 0 && len(w.labels) == 0
}

func (w *writeSet) addRel(typ string) {
	if w.rels == nil {
		w.rels = map[string]struct{}{}
	}
	w.rels[typ] = struct{}{}
}

func (w *writeSet) addProp(key string) {
	if w.props == nil {
		w.props = map[string]struct{}{}
	}
	w.props[key] = struct{}{}
}

func (w *writeSet) addLabels(labels []string) {
	if w.labels == nil {
		w.labels = map[string]struct{}{}
	}
	for _, l := range labels {
		w.labels[l] = struct{}{}
	}
}

// addTarget records the entity a property, label or delete write touches.
func (w *writeSet) addTarget(e ast.Expression) {
	v, ok := e.(*ast.Variable)
	if !ok {
		w.unknownTarget = true
		return
	}
	if w.targets == nil {
		w.targets = map[string]struct{}{}
	}
	w.targets[v.Name] = struct{}{}
}

func (w *writeSet) merge(o *writeSet) {
	w.all = w.all || o.all
	w.anyProp = w.anyProp || o.anyProp
	w.deletes = w.deletes || o.deletes
	w.unknownTarget = w.unknownTarget || o.unknownTarget
	w.lost = w.lost || o.lost
	for key, names := range o.by {
		for name := range names {
			w.through(name, key)
		}
	}
	for name := range o.ends {
		w.ends = withName(w.ends, name)
	}
	for name := range o.removed {
		w.removed = withName(w.removed, name)
	}
	w.nodes.merge(&o.nodes)
	for typ := range o.rels {
		w.addRel(typ)
	}
	for k := range o.props {
		w.addProp(k)
	}
	if len(o.labels) > 0 {
		for l := range o.labels {
			w.addLabels([]string{l})
		}
	}
	for v := range o.targets {
		if w.targets == nil {
			w.targets = map[string]struct{}{}
		}
		w.targets[v] = struct{}{}
	}
}

// onlyTargets reports whether every property, label and delete write touches
// the entity bound to v (vacuously true when there is none).
func (w *writeSet) onlyTargets(v string) bool {
	if w.all || w.unknownTarget {
		return false
	}
	for t := range w.targets {
		if t != v {
			return false
		}
	}
	return true
}

// conflicts reports whether w can change what r reads.
func conflicts(r *readSet, w *writeSet) bool {
	if r.empty() || w.empty() {
		return false
	}
	if r.all || w.all || w.deletes {
		return true
	}
	for _, created := range w.nodes.lists {
		for _, need := range r.nodes.lists {
			if subset(need, created) {
				return true
			}
		}
	}
	if len(w.rels) > 0 {
		_, anyType := w.rels[""]
		for _, admit := range r.rels.lists {
			if len(admit) == 0 || anyType || slices.ContainsFunc(admit, func(typ string) bool { return has(w.rels, typ) }) {
				return true
			}
		}
	}
	if w.anyProp && (r.anyProp || len(r.props) > 0) {
		return true
	}
	if len(w.props) > 0 && r.anyProp {
		return true
	}
	for k := range w.props {
		if _, ok := r.props[k]; ok {
			return true
		}
	}
	if len(w.labels) > 0 {
		if r.anyLabel {
			return true
		}
		for l := range w.labels {
			if has(r.labels, l) {
				return true
			}
		}
		for _, need := range r.nodes.lists {
			if slices.ContainsFunc(need, func(l string) bool { return has(w.labels, l) }) {
				return true
			}
		}
	}
	return false
}

// has reports whether name is in set.
func has(set map[string]struct{}, name string) bool {
	_, ok := set[name]
	return ok
}

// subset reports whether every element of a is in b.
func subset(a, b []string) bool {
	const few = 12 // up to here a scan of b costs less than a map
	if min(len(a), len(b)) > few {
		set := make(map[string]struct{}, len(b))
		for _, x := range b {
			set[x] = struct{}{}
		}
		return !slices.ContainsFunc(a, func(x string) bool { return !has(set, x) })
	}
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	return true
}

// ─────────────────────────────────────────────────────────────────────────────
// Clause boundaries
// ─────────────────────────────────────────────────────────────────────────────

// isolateWrites returns child, or child under an [Eager], so that the updating
// clause uc cannot change what child reads and, for a MERGE, so that its search
// sees every write of child.
func (t *translator) isolateWrites(uc ast.UpdatingClause, child LogicalPlan) LogicalPlan {
	if child == nil || t.inForeach {
		return child
	}
	bound := t.facts(child).live
	if m, ok := uc.(*ast.Merge); ok {
		if r := clauseReads(m, bound); t.readAfterWrites(&r, child) {
			return NewEager(child)
		}
	}
	w := clauseWrites(uc, bound)
	if deletesVariables(uc) {
		// DELETE clauses that follow one another take each row through all of them before
		// the first looks for relationships that are left, so what separates any of them
		// from the reads below stands below them all (rmp #4139).
		for _, same := range t.sameDelete {
			addClauseWrites(same, bound.has, &w)
		}
	}
	if t.writeAfterReads(&w, child) || t.updatesMeet(uc, &w, child) {
		return NewEager(child)
	}
	return child
}

// deletesVariables reports whether uc is a DELETE or a DETACH DELETE of plain variables.
func deletesVariables(uc ast.UpdatingClause) bool {
	var targets []ast.Expression
	switch x := uc.(type) {
	case *ast.Delete:
		targets = x.Expressions
	case *ast.DetachDelete:
		targets = x.Expressions
	default:
		return false
	}
	return !slices.ContainsFunc(targets, func(e ast.Expression) bool { return targetName(e) == "" })
}

// deletesFrom returns the clauses that [deletesVariables] accepts from clauses[i] up to the
// first that it does not. It returns nil when it accepts the one before clauses[i]: the first
// of them has answered for all.
func deletesFrom[C any](clauses []C, i int, updating func(C) ast.UpdatingClause) []ast.UpdatingClause {
	if i > 0 && deletesVariables(updating(clauses[i-1])) {
		return nil
	}
	var out []ast.UpdatingClause
	for _, c := range clauses[i:] {
		uc := updating(c)
		if !deletesVariables(uc) {
			break
		}
		out = append(out, uc)
	}
	return out
}

// updatesMeet reports whether the updating clause uc, which writes w, can read or write
// on one row what a pending write of child writes on a later one. Run row by row, the
// earlier clause would then undo the later one, or not be seen by it (rmp #3893).
func (t *translator) updatesMeet(uc ast.UpdatingClause, w *writeSet, child LogicalPlan) bool {
	f := t.facts(child)
	if f.oneRow {
		return false
	}
	pending := t.pendingOf(child)
	if pending.empty() {
		return false
	}
	_, isSet := uc.(*ast.Set)
	_, isRemove := uc.(*ast.Remove)
	if pending.meets(w, f, isSet || isRemove) {
		return true
	}
	if _, isMerge := uc.(*ast.Merge); isMerge {
		return false // its reads are those of its search, compared above
	}
	var r readSet
	updateReads(uc, f.live.has, f.plain.has, &r)
	if !conflicts(&r, pending) {
		return false
	}
	// A row that reads only the entity that it alone writes reads it after writing it.
	distinct := f.rowDistinct()
	if pending.lost || distinct.empty() || !pending.onlyThrough(distinct) {
		return true
	}
	r = readSet{}
	updateReads(uc, f.live.has, func(name string) bool { return distinct.has(name) || f.plain.has(name) }, &r)
	return conflicts(&r, pending)
}

// onlyThrough reports whether every property, label and delete write goes through a
// variable of vars.
func (w *writeSet) onlyThrough(vars nameView) bool {
	if w.all {
		return false
	}
	for _, names := range w.by {
		if !allIn(names, vars) {
			return false
		}
	}
	return allIn(w.removed, vars)
}

func allIn(names map[string]struct{}, vars nameView) bool {
	for name := range names {
		if !vars.has(name) {
			return false
		}
	}
	return true
}

// meets reports whether a write of w and a write of the later clause u can touch one
// entity on different rows and give another graph in another order. f holds the facts of
// the plan between the two. always says that u writes all its keys on every row: the last
// row of an entity then ends with the write of u if both go through the same variable.
func (w *writeSet) meets(u *writeSet, f *planFacts, always bool) bool {
	if w.all || u.all {
		return true
	}
	distinct := f.rowDistinct()
	// An entity one of them deletes and the other writes or connects.
	if w.deletes && (len(u.by) > 0 || len(u.ends) > 0) || u.deletes && (len(w.by) > 0 || len(w.ends) > 0) {
		alone := !w.lost && w.onlyThrough(distinct) && u.onlyThrough(distinct) && allIn(w.ends, distinct) && allIn(u.ends, distinct)
		// Deleting a relationship leaves the nodes, whose properties and other
		// relationships are what is written.
		apart := w.deletes != u.deletes && !w.lost && allIn(w.removed, f.relations) && allIn(u.removed, f.relations) &&
			w.onlyNodes(f) && u.onlyNodes(f)
		if !alone && !apart {
			return true
		}
	}
	meet := func(a, b string, always bool) bool {
		switch {
		case w.lost || a == "" || b == "":
			return true
		case a == b:
			return !always && !distinct.has(a)
		}
		apart := distinct.has(a) && distinct.has(b) ||
			f.nodes.has(a) && f.relations.has(b) || f.relations.has(a) && f.nodes.has(b)
		return !apart
	}
	pairs := func(as, bs map[string]struct{}, always bool) bool {
		for a := range as {
			for b := range bs {
				if meet(a, b, always) {
					return true
				}
			}
		}
		return false
	}
	for key, names := range u.by {
		if key == anyPropKey {
			for earlier, as := range w.by {
				if earlier[0] == '.' && pairs(as, names, false) {
					return true
				}
			}
			continue
		}
		if pairs(w.by[key], names, always) || key[0] == '.' && pairs(w.by[anyPropKey], names, always) {
			return true
		}
	}
	return false
}

// onlyNodes reports whether every property and label write goes through a variable
// known to hold a node.
func (w *writeSet) onlyNodes(f *planFacts) bool {
	for _, names := range w.by {
		if !allIn(names, f.nodes) {
			return false
		}
	}
	return true
}

// updateReads accumulates into r what the expressions of the updating clause uc read,
// but for the variables exempt accepts. The target of a write is not read.
func updateReads(uc ast.Node, bound, exempt func(string) bool, r *readSet) {
	read := func(e ast.Expression) {
		if e == nil {
			return
		}
		expressionReads(e, bound, exempt, r)
		patternReads(e, bound, r)
	}
	// target reads what an expression that names an entity to write computes.
	target := func(e ast.Expression) {
		if _, ok := e.(*ast.Variable); !ok {
			read(e)
		}
	}
	property := func(e ast.Expression) {
		switch n := e.(type) {
		case *ast.Property:
			target(n.Receiver)
		case *ast.SubscriptExpr:
			target(n.Expr)
			read(n.Index)
		default:
			target(e)
		}
	}
	switch x := uc.(type) {
	case *ast.Set:
		for _, it := range x.Items {
			property(it.Target)
			read(it.Value)
		}
	case *ast.Remove:
		for _, it := range x.Items {
			property(it.Target)
		}
	case *ast.Delete:
		for _, e := range x.Expressions {
			target(e)
		}
	case *ast.DetachDelete:
		for _, e := range x.Expressions {
			target(e)
		}
	case *ast.Create:
		if x.Pattern == nil {
			return
		}
		for _, pp := range x.Pattern.Paths {
			for el := pp.Head; el != nil; el = el.Next {
				if el.Node != nil {
					read(el.Node.Properties)
				}
				if el.Relationship != nil {
					read(el.Relationship.Properties)
				}
			}
		}
	case *ast.Merge:
		collectReads(x, bound, r)
	case *ast.Foreach:
		read(x.Expr)
		inner := func(name string) bool { return name == x.Var || bound(name) }
		for _, b := range x.Body {
			updateReads(b, inner, func(name string) bool { return name != x.Var && exempt(name) }, r)
		}
	}
}

// isolateReads returns child, or child under an [Eager], so that the reading
// clause rc sees every write of child and, for a CALL subquery whose body
// writes, so that the body cannot change what child reads.
func (t *translator) isolateReads(rc ast.Node, child LogicalPlan) LogicalPlan {
	if child == nil {
		return nil
	}
	bound := t.facts(child).live
	if r := clauseReads(rc, bound); t.readAfterWrites(&r, child) {
		return NewEager(child)
	}
	if t.projectionReadsAfterWrites(rc, bound, child) {
		return NewEager(child)
	}
	if cs, ok := rc.(*ast.CallSubquery); ok {
		w := subqueryWrites(cs, bound.has)
		// The names of the body are its own.
		if f := t.facts(child); t.writeAfterReads(&w, child) || !f.oneRow && w.touches() && t.pendingOf(child).meetsUnnamed(&w, f) {
			return NewEager(child)
		}
	}
	return child
}

// projectionReadsAfterWrites reports whether the WITH, RETURN or UNWIND rc
// reads a property, a label or a whole entity that a write of child, not yet
// completed by a pipeline breaker on child's spine, can change (rmp #3738).
//
// clauseReads covers only the graph reads of such a clause (its patterns and
// subqueries); its other reads are of entities the row carries, and they too
// must see the graph as the preceding updating clause left it after ALL its
// rows: `UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x RETURN a.c` returns 3 on
// every row. A read of a row-distinct variable ([planFacts.rowDistinct]) is exempt when
// every property, label and delete write targets row-distinct variables: each
// row then reads the entity only it wrote, after writing it, so
// `MATCH (n:P) SET n.c = 1 RETURN n` keeps streaming.
func (t *translator) projectionReadsAfterWrites(rc ast.Node, bound nameView, child LogicalPlan) bool {
	switch rc.(type) {
	case *ast.With, *ast.Return, *ast.Unwind:
	default:
		return false
	}
	w := t.pendingOf(child)
	if w.empty() {
		return false
	}
	distinct := t.facts(child).rowDistinct()
	if w.lost || !w.onlyThrough(distinct) {
		distinct = nameView{}
	}
	var reads readSet
	entityReads(rc, bound, distinct, &reads)
	return conflicts(&reads, w)
}

// identityFuncs are the functions whose single variable argument is read for
// its identity or presence only, never for a property or a label, so they read
// nothing a SET, REMOVE or CREATE can change. properties, keys and labels are
// absent: nodeReads records their reads.
var identityFuncs = map[string]struct{}{"id": {}, "elementid": {}, "type": {}, "count": {}}

// entityReads accumulates into reads the property, label and whole-entity
// reads of the expressions of the WITH, RETURN or UNWIND c, skipping the reads
// whose receiver is a variable of exempt. A bound variable used other than as
// the receiver of a property, a label predicate or an identity function is a
// whole-entity read: its value carries every property and label.
func entityReads(c ast.Node, bound, exempt nameView, reads *readSet) {
	var discard readSet
	route := func(recv ast.Expression) *readSet {
		if v, ok := recv.(*ast.Variable); ok {
			if exempt.has(v.Name) {
				return &discard
			}
		}
		return reads
	}
	visit := func(e ast.Expression) { expressionReads(e, bound.has, exempt.has, reads) }
	var proj *ast.Projection
	var where *ast.Where
	switch x := c.(type) {
	case *ast.With:
		proj, where = x.Projection, x.Where
	case *ast.Return:
		proj = x.Projection
	case *ast.Unwind:
		visit(x.Expr)
	}
	if proj == nil {
		return
	}
	// A whole column is read by its item.
	column, exemptAbove := aboveProjection(proj, exempt.has)
	above := func(e ast.Expression) {
		expressionReads(e, func(name string) bool { return !column(name) && bound.has(name) }, exemptAbove, reads)
	}
	if where != nil {
		above(where.Predicate)
	}
	if proj.All {
		if exempt.empty() && !bound.empty() {
			reads.anyProp, reads.anyLabel = true, true
		} else {
			for _, v := range bound.slice() {
				r := route(&ast.Variable{Name: v})
				r.anyProp = true
				r.anyLabel = true
			}
		}
	}
	for _, it := range proj.Items {
		visit(it.Expr)
	}
	for _, s := range proj.OrderBy {
		above(s.Expr)
	}
	visit(proj.Skip)
	visit(proj.Limit)
}

// aboveProjection returns what a name means to the sort keys and the WHERE of proj:
// whether it is a column, and whether it stands for a variable exempt accepts below. The
// names of the columns come first.
func aboveProjection(proj *ast.Projection, exempt func(string) bool) (column, exemptAbove func(string) bool) {
	columns := make(map[string]ast.Expression, len(proj.Items))
	for _, it := range proj.Items {
		columns[projectionColumnName(it)] = it.Expr
	}
	column = func(name string) bool { _, ok := columns[name]; return ok }
	exemptAbove = func(name string) bool {
		if e, ok := columns[name]; ok {
			v, isVar := e.(*ast.Variable)
			return isVar && exempt(v.Name)
		}
		return exempt(name)
	}
	return column, exemptAbove
}

// localNames returns the names that the comprehensions and reductions in e bind.
func localNames(e ast.Expression) map[string]struct{} {
	var out map[string]struct{}
	for n := range ast.Walk(e) {
		switch x := n.(type) {
		case *ast.ListComprehension:
			out = withName(out, x.Variable)
		case *ast.ReduceExpr:
			out = withName(out, x.AccVar)
			out = withName(out, x.ElemVar)
		}
	}
	return out
}

// expressionReads accumulates into reads the property, label and whole-entity reads of e
// ([entityReads]), but for those of a variable exempt accepts. bound and exempt speak of
// the names around e; one that e binds itself is another variable.
func expressionReads(e ast.Expression, bound, exempt func(string) bool, reads *readSet) {
	if e == nil {
		return
	}
	local := localNames(e)
	var discard readSet
	route := func(recv ast.Expression) *readSet {
		v, ok := recv.(*ast.Variable)
		if !ok {
			return reads
		}
		if _, isLocal := local[v.Name]; !isLocal && exempt(v.Name) {
			return &discard
		}
		return reads
	}
	receivers := map[*ast.Variable]struct{}{}
	for n := range ast.Walk(e) {
		switch x := n.(type) {
		case *ast.Property:
			if v, ok := x.Receiver.(*ast.Variable); ok {
				receivers[v] = struct{}{}
			}
		case *ast.LabelPredicate:
			if v, ok := x.Receiver.(*ast.Variable); ok {
				receivers[v] = struct{}{}
			}
		case *ast.FunctionInvocation:
			if _, ok := identityFuncs[x.Builtin()]; ok && len(x.Args) == 1 {
				if v, ok := x.Args[0].(*ast.Variable); ok {
					receivers[v] = struct{}{}
				}
			}
		}
		if recv := readReceiver(n); recv != nil {
			nodeReads(n, nil, route(recv))
		}
	}
	for n := range ast.Walk(e) {
		v, ok := n.(*ast.Variable)
		if !ok {
			continue
		}
		if _, isRecv := receivers[v]; isRecv {
			continue
		}
		if bound(v.Name) {
			r := route(v)
			r.anyProp = true
			r.anyLabel = true
		}
	}
}

// readAfterWrites reports whether r conflicts with a write of child that no
// pipeline breaker on child's spine has completed.
func (t *translator) readAfterWrites(r *readSet, child LogicalPlan) bool {
	if r.empty() {
		return false
	}
	return conflicts(r, t.pendingOf(child))
}

// writeAfterReads reports whether w conflicts with a read of child that is not
// stable.
func (t *translator) writeAfterReads(w *writeSet, child LogicalPlan) bool {
	if w.empty() {
		return false
	}
	acc := t.unstableOf(child)
	return conflicts(&acc.reads, w) || !w.onlyTargets(acc.stableVar) && conflicts(&acc.seg, w)
}

// ─────────────────────────────────────────────────────────────────────────────
// Plan footprints
// ─────────────────────────────────────────────────────────────────────────────

// mergeFootprint is the AST-derived footprint of one MERGE operator, recorded
// when the clause is translated: the IR keeps the pattern only as text.
type mergeFootprint struct {
	reads  readSet
	writes writeSet
}

// recordMerge records fp for every MERGE operator between plan and child.
func (t *translator) recordMerge(plan, child LogicalPlan, fp *mergeFootprint) {
	for p := plan; p != nil && p != child; {
		switch p.(type) {
		case *Merge, *MergePattern, *MergeRelationship:
			if t.merges == nil {
				t.merges = map[LogicalPlan]*mergeFootprint{}
			}
			t.merges[p] = fp
		}
		ch := p.Children()
		if len(ch) == 0 {
			return
		}
		p = ch[0]
	}
}

// pendingWrites accumulates into w the writes of p. On the spine (an operator
// initialised once), a pipeline breaker completes every write below it before
// it emits a row, so the walk stops there.
func (t *translator) pendingWrites(p LogicalPlan, spine bool, w *writeSet) {
	if p == nil || spine && p == t.counted {
		return
	}
	switch n := p.(type) {
	case *Eager, *EagerAggregation, *Sort, *Top:
		if spine {
			return
		}
	case *CreateNode:
		w.nodes.add(n.Labels)
	case *CreateRelationship:
		w.addRel(n.RelType)
		w.ends = withName(w.ends, n.StartVar)
		w.ends = withName(w.ends, n.EndVar)
	case *SetProperty:
		w.addProp(n.PropertyKey)
		w.through(n.EntityVar, propKey(n.PropertyKey))
	case *RemoveProperty:
		w.addProp(n.PropertyKey)
		w.through(n.EntityVar, propKey(n.PropertyKey))
	case *SetAllProperties:
		w.anyProp = true
		w.through(n.EntityVar, anyPropKey)
	case *SetLabels:
		w.addLabels(n.Labels)
		w.throughLabels(n.NodeVar, n.Labels)
	case *RemoveLabels:
		w.addLabels(n.Labels)
		w.throughLabels(n.NodeVar, n.Labels)
	case *DeleteNode:
		w.deletes = true
		w.removed = withName(w.removed, targetName(n.TargetExpr))
	case *DetachDelete:
		w.deletes = true
		w.removed = withName(w.removed, targetName(n.TargetExpr))
	case *DeleteRelationship:
		w.deletes = true
		w.removed = withName(w.removed, n.RelVar)
	case *Merge, *MergePattern, *MergeRelationship:
		if fp, ok := t.merges[p]; ok {
			w.merge(&fp.writes)
		} else {
			w.all = true
		}
	}
	switch n := p.(type) {
	case *Apply:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *CorrelatedApply:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *OptionalApply:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *SemiApply:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *AntiSemiApply:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *RollUpApply:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *CallSubquery:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *Foreach:
		t.pendingWrites(n.Outer, spine, w)
		t.pendingWrites(n.Inner, false, w)
	case *MergeActions:
		t.pendingWrites(n.Merge, spine, w) // the footprint of the MERGE holds its items
	default:
		for _, c := range p.Children() {
			t.pendingWrites(c, spine, w)
		}
	}
	if !spine && w.touches() {
		w.lost = true // an inner arm has names of its own
	}
	if pj, ok := p.(*Projection); ok {
		w.rename(pj)
	}
}

// touches reports whether w writes or deletes through a variable.
func (w *writeSet) touches() bool { return len(w.by) > 0 || len(w.ends) > 0 || len(w.removed) > 0 }

// rename gives the names of w, which are of the scope below p, the names of the columns
// of p that hold the same variables. An entity no column holds has none.
func (w *writeSet) rename(p *Projection) {
	if !w.touches() {
		return
	}
	names := func(old map[string]struct{}) map[string]struct{} {
		var out map[string]struct{}
		for name := range old {
			found := false
			for _, it := range p.Items {
				if v := targetName(it.Expr); v != "" && v == name {
					out = withName(out, it.Name)
					found = true
				}
			}
			if !found {
				out = withName(out, "")
			}
		}
		return out
	}
	for key, old := range w.by {
		w.by[key] = names(old)
	}
	w.ends, w.removed = names(w.ends), names(w.removed)
}

// columnOf returns the first column of p that holds the variable name, or "".
func columnOf(p *Projection, name string) string {
	for _, it := range p.Items {
		if name != "" && targetName(it.Expr) == name {
			return it.Name
		}
	}
	return ""
}

// meetsUnnamed is [writeSet.meets] for a later clause whose names are not those of f.
func (w *writeSet) meetsUnnamed(u *writeSet, f *planFacts) bool {
	saved := w.lost
	w.lost = true
	defer func() { w.lost = saved }()
	return w.meets(u, f, false)
}

// readAcc accumulates the unstable reads of a plan.
type readAcc struct {
	// stableVar is the variable bound by the leftmost leaf scan or seek, under the name
	// it has at the top of the plan, or "" when a projection dropped it.
	stableVar string
	// reads are the unstable reads.
	reads readSet
	// seg are the property and label reads of stableVar made in the
	// Selection/Projection run directly above the leaf: stable only when
	// every property and label write targets stableVar.
	seg readSet
	// inSeg is what unstableReads returned for the plan the accumulator covers.
	inSeg bool
}

// spineBelow returns the plan that p's spine continues with, or nil at a leaf, at a
// pipeline breaker, and at an operator with two sides of equal standing.
func spineBelow(p LogicalPlan) LogicalPlan {
	switch n := p.(type) {
	case *Eager, *EagerAggregation, *Sort, *Top, *Union, *UnionAll, *SubqueryExists, *SubqueryCount:
		return nil
	case *Foreach:
		return n.Outer
	case *CallSubquery:
		return n.Outer
	case *RollUpApply:
		return n.Outer
	case *MergeActions:
		return n.Merge
	}
	if ch := p.Children(); len(ch) > 0 {
		return ch[0]
	}
	return nil
}

// takeCovered removes and returns the footprint in done of the nearest plan on p's
// spine that has one, and that plan. The caller extends the footprint to p: each
// clause adds the operators it stacked and never revisits the ones below.
func takeCovered[F any](done map[LogicalPlan]*F, p LogicalPlan) (*F, LogicalPlan) {
	for q := p; q != nil; q = spineBelow(q) {
		if f, ok := done[q]; ok {
			delete(done, q)
			return f, q
		}
	}
	return new(F), nil
}

// pendingOf returns the writes of p that no pipeline breaker on its spine has
// completed. The result is valid until the next call for a plan above p.
func (t *translator) pendingOf(p LogicalPlan) *writeSet {
	w, below := takeCovered(t.pending, p)
	t.counted = below
	t.pendingWrites(p, true, w)
	t.counted = nil
	if t.pending == nil {
		t.pending = map[LogicalPlan]*writeSet{}
	}
	t.pending[p] = w
	return w
}

// unstableOf returns the reads of p that are not stable, under the rule of
// [translator.pendingOf].
func (t *translator) unstableOf(p LogicalPlan) *readAcc {
	acc, below := takeCovered(t.unstable, p)
	t.counted = below
	acc.inSeg = t.unstableReads(p, true, acc)
	t.counted = nil
	if t.unstable == nil {
		t.unstable = map[LogicalPlan]*readAcc{}
	}
	t.unstable[p] = acc
	return acc
}

// unstableReads accumulates into acc the reads of p that are not stable, and
// reports whether p is the leaf scan or a row-local operator directly above it
// (the stable segment). spine is true for an operator initialised once.
func (t *translator) unstableReads(p LogicalPlan, spine bool, acc *readAcc) bool {
	if p == nil {
		return false
	}
	if spine && p == t.counted {
		return acc.inSeg
	}
	switch n := p.(type) {
	case *Argument:
		return false
	case *AllNodesScan:
		if spine {
			acc.stableVar = n.NodeVar
			return true
		}
		acc.reads.nodes.add(nil)
		return false
	case *NodeByLabelScan:
		if spine {
			acc.stableVar = n.NodeVar
			return true
		}
		acc.reads.nodes.add([]string{n.Label})
		return false
	case *NodeByIndexSeek:
		if spine {
			acc.stableVar = n.NodeVar
			return true
		}
		acc.reads.nodes.add([]string{n.Label})
		acc.reads.addProp(n.Property)
		return false
	case *NodeByIndexRangeScan:
		if spine {
			acc.stableVar = n.NodeVar
			return true
		}
		acc.reads.nodes.add([]string{n.Label})
		acc.reads.addProp(n.Property)
		return false
	case *Eager, *EagerAggregation, *Sort, *Top:
		if spine {
			// A breaker on the spine finishes reading before the clause
			// above it writes anything.
			return false
		}
	case *Expand:
		if !spine {
			acc.reads.rels.add(n.RelTypes)
		}
		t.unstableReads(n.Child, spine, acc)
		return false
	case *OptionalExpand:
		if !spine {
			acc.reads.rels.add(n.RelTypes)
		}
		t.unstableReads(n.Child, spine, acc)
		return false
	case *VarLengthExpand:
		if !spine {
			acc.reads.rels.add(n.RelTypes)
		}
		t.unstableReads(n.Child, spine, acc)
		return false
	case *ShortestPath:
		acc.reads.rels.add(n.RelTypes)
		acc.reads.nodes.add(nil)
		t.unstableReads(n.Child, spine, acc)
		return false
	case *Apply:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *CorrelatedApply:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *OptionalApply:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *SemiApply:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *AntiSemiApply:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *RollUpApply:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *CallSubquery:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *Foreach:
		t.unstableReads(n.Outer, spine, acc)
		t.unstableReads(n.Inner, false, acc)
		return false
	case *MergeActions:
		t.unstableReads(n.Merge, spine, acc) // the footprint of the MERGE holds its items
		return false
	case *SubqueryExists:
		t.unstableReads(n.Inner, false, acc)
		return false
	case *SubqueryCount:
		t.unstableReads(n.Inner, false, acc)
		return false
	case *Union:
		t.unstableReads(n.Left, false, acc)
		t.unstableReads(n.Right, false, acc)
		return false
	case *UnionAll:
		t.unstableReads(n.Left, false, acc)
		t.unstableReads(n.Right, false, acc)
		return false
	case *ProcedureCall:
		acc.reads.all = true
		t.unstableReads(n.Child, spine, acc)
		return false
	case *Merge, *MergePattern, *MergeRelationship:
		if fp, ok := t.merges[p]; ok {
			acc.reads.merge(&fp.reads)
		} else {
			acc.reads.all = true
		}
		for _, c := range p.Children() {
			t.unstableReads(c, spine, acc)
		}
		return false
	}

	exprs, rowLocal, known := planExprs(p)
	if !known {
		acc.reads.all = true
		for _, c := range p.Children() {
			t.unstableReads(c, spine, acc)
		}
		return false
	}
	if sel, ok := p.(*Selection); ok && sel.BoundNode != "" {
		acc.reads.entity = true // asks whether the node exists now ([boundNode])
	}
	inSeg := false
	for _, c := range p.Children() {
		if t.unstableReads(c, spine, acc) {
			inSeg = true
		}
	}
	inSeg = inSeg && spine && rowLocal
	seg := ""
	if inSeg {
		seg = acc.stableVar
	}
	for _, e := range exprs {
		exprReads(e, seg, &acc.reads, &acc.seg)
	}
	if pj, ok := p.(*Projection); ok && spine {
		acc.stableVar = columnOf(pj, acc.stableVar)
	}
	return inSeg
}

// planExprs returns the expressions p evaluates per row, whether p maps each
// input row to at most one output row without reading other entities (so it
// keeps the stable segment), and whether p is a known operator. The caller has
// already handled every scan, expand, apply and merge operator.
func planExprs(p LogicalPlan) (exprs []ast.Expression, rowLocal, known bool) {
	switch n := p.(type) {
	case *Selection:
		if n.PredicateExpr == nil {
			return nil, false, false
		}
		return []ast.Expression{n.PredicateExpr}, true, true
	case *Projection:
		for _, it := range n.Items {
			if it.Expr != nil {
				exprs = append(exprs, it.Expr)
			}
		}
		return exprs, true, true
	case *Unwind:
		return []ast.Expression{n.ListExpr}, false, true
	case *EagerAggregation:
		exprs = append(exprs, n.GroupByExprs...)
		for _, a := range n.Aggregates {
			exprs = append(exprs, a.ArgumentExpr, a.SecondArgExpr)
		}
		return exprs, false, true
	case *Sort:
		for _, s := range n.SortItems {
			exprs = append(exprs, s.Expr)
		}
		return exprs, false, true
	case *Top:
		for _, s := range n.SortItems {
			exprs = append(exprs, s.Expr)
		}
		return exprs, false, true
	case *Eager, *Distinct, *Limit, *Skip, *ProduceResults, *NamedPath, *ProjectEndpoints, *EntityCheck:
		return nil, true, true
	case *CreateNode:
		return []ast.Expression{n.PropertiesExpr, n.Properties}, true, true
	case *CreateRelationship:
		return []ast.Expression{n.PropertiesExpr, n.Properties}, true, true
	case *SetProperty:
		return []ast.Expression{n.ValueExpr}, true, true
	case *SetAllProperties:
		exprs = append([]ast.Expression{n.MapAST, n.ExprAST}, wholeReads(n.ExprAST)...)
		if n.MapLiteral != nil {
			exprs = append(exprs, n.MapLiteral)
		}
		if n.SourceVar != "" {
			exprs = append(exprs, &ast.FunctionInvocation{Name: "properties", Args: []ast.Expression{&ast.Variable{Name: n.SourceVar}}})
		}
		return exprs, true, true
	case *SetLabels, *RemoveLabels, *RemoveProperty, *DeleteRelationship:
		return nil, true, true
	case *DeleteNode:
		return deleteTargetExprs(n.TargetExpr), true, true
	case *DetachDelete:
		return deleteTargetExprs(n.TargetExpr), true, true
	}
	return nil, false, false
}

// wholeReads returns properties(v) for each variable v whose entity e may give as a whole,
// as `SET x = coalesce(q, r)` copies q or r (rmp #3937).
func wholeReads(e ast.Expression) []ast.Expression {
	if e == nil {
		return nil
	}
	receivers := map[ast.Expression]struct{}{}
	var out []ast.Expression
	for n := range ast.Walk(e) {
		if p, ok := n.(*ast.Property); ok {
			receivers[p.Receiver] = struct{}{}
		}
		v, ok := n.(*ast.Variable)
		if !ok {
			continue
		}
		if _, isReceiver := receivers[v]; !isReceiver {
			out = append(out, &ast.FunctionInvocation{Name: "properties", Args: []ast.Expression{v}})
		}
	}
	return out
}

// deleteTargetExprs returns the expression a DELETE evaluates per row, or nil
// when its target is a plain variable: deleting an entity a later clause has
// already deleted is a no-op, so that target is not a read.
func deleteTargetExprs(target ast.Expression) []ast.Expression {
	if _, ok := target.(*ast.Variable); ok || target == nil {
		return nil
	}
	return []ast.Expression{target}
}

// ─────────────────────────────────────────────────────────────────────────────
// AST footprints
// ─────────────────────────────────────────────────────────────────────────────

// exprReads accumulates the reads of e. A property or label read whose
// receiver is the variable segVar, and a reference to segVar itself, goes to
// seg; every other read to reads.
// segVar is empty when e is evaluated outside the stable segment.
func exprReads(e ast.Expression, segVar string, reads, seg *readSet) {
	if e == nil {
		return
	}
	for n := range ast.Walk(e) {
		if v, ok := n.(*ast.Variable); ok {
			if segVar != "" && v.Name == segVar {
				seg.entity = true
			} else {
				reads.entity = true
			}
			continue
		}
		if isVar(readReceiver(n), segVar) {
			nodeReads(n, nil, seg)
			continue
		}
		nodeReads(n, nil, reads)
	}
}

// readReceiver returns the expression whose entity the single node n reads a
// property or label of, or nil.
func readReceiver(n ast.Node) ast.Expression {
	switch x := n.(type) {
	case *ast.Property:
		return x.Receiver
	case *ast.LabelPredicate:
		return x.Receiver
	case *ast.FunctionInvocation:
		if len(x.Args) > 0 {
			return x.Args[0]
		}
	case *ast.MapProjection:
		return x.Subject
	case *ast.SubscriptExpr:
		return x.Expr
	}
	return nil
}

// nodeReads accumulates into r the reads of the single node n (not of its
// children, which ast.Walk visits separately). A node pattern whose variable is
// in bound (nil for none) reads no node set, only its labels and keys, and whether it exists.
func nodeReads(n ast.Node, bound func(string) bool, r *readSet) {
	switch x := n.(type) {
	case *ast.Property:
		r.addProp(x.Key)
	case *ast.LabelPredicate:
		r.addLabels(x.Labels)
	case *ast.FunctionInvocation:
		switch x.Builtin() {
		case "properties", "keys":
			r.anyProp = true
		case "labels":
			r.anyLabel = true
		}
	case *ast.MapProjection:
		for _, it := range x.Items {
			switch {
			case it.IsAll:
				r.anyProp = true
			case it.Value == nil && it.Key != "":
				r.addProp(it.Key)
			}
		}
	case *ast.SubscriptExpr:
		switch k := x.Index.(type) {
		case *ast.StringLiteral:
			r.addProp(k.Value)
		case *ast.IntLiteral:
		default:
			r.anyProp = true
		}
	case *ast.NodePattern:
		if x.Variable != nil && bound != nil && bound(*x.Variable) {
			r.addLabels(x.Labels)
			mapKeyReads(x.Properties, r)
			r.entity = true // a deleted node is not found
			return
		}
		r.nodes.add(x.Labels)
		mapKeyReads(x.Properties, r)
	case *ast.RelationshipPattern:
		r.rels.add(x.Types)
		mapKeyReads(x.Properties, r)
	case *ast.Call:
		r.all = true
	}
}

// mapKeyReads records the keys a pattern's property map compares.
func mapKeyReads(props ast.Expression, r *readSet) {
	switch m := props.(type) {
	case nil:
	case *ast.MapLiteral:
		for _, k := range m.Keys {
			r.addProp(k)
		}
	default:
		r.anyProp = true
	}
}

func isVar(e ast.Expression, name string) bool {
	if name == "" {
		return false
	}
	v, ok := e.(*ast.Variable)
	return ok && v.Name == name
}

// clauseReads returns the read footprint of a clause evaluated after the
// clauses that bound the variables in bound. A MATCH, OPTIONAL MATCH, MERGE,
// procedure call or CALL subquery reads everything it mentions; a WITH, RETURN
// or UNWIND reads the graph only through its pattern predicates,
// comprehensions and subqueries (its other property reads are of entities the
// row already carries).
func clauseReads(c ast.Node, bound nameView) readSet {
	var r readSet
	switch x := c.(type) {
	case *ast.Match, *ast.OptionalMatch, *ast.Merge, *ast.Call, *ast.CallSubquery:
		collectReads(c, bound.has, &r)
		if m, ok := c.(*ast.Merge); ok {
			// `ON MATCH SET x = q` reads every property of q (rmp #3937).
			for _, items := range [][]*ast.SetItem{m.OnCreate, m.OnMatch} {
				for _, it := range items {
					expressionReads(it.Value, func(string) bool { return true }, func(string) bool { return false }, &r)
				}
			}
		}
	case *ast.Unwind:
		patternReads(x.Expr, bound.has, &r)
	case *ast.With:
		projectedPatternReads(x.Projection, x.Where, bound.has, &r)
	case *ast.Return:
		projectedPatternReads(x.Projection, nil, bound.has, &r)
	}
	return r
}

// projectedPatternReads is [patternReads] for the expressions of proj and the WHERE that
// follows it. Those above the projection see its columns, and what is below only when it
// keeps the rows: after DISTINCT or an aggregation another name binds a new variable.
func projectedPatternReads(proj *ast.Projection, where *ast.Where, bound func(string) bool, r *readSet) {
	if proj == nil {
		return
	}
	for _, it := range proj.Items {
		patternReads(it.Expr, bound, r)
	}
	column, _ := aboveProjection(proj, bound)
	keeps := proj.All || !proj.Distinct && !hasAggregate(proj)
	above := func(name string) bool { return column(name) || keeps && bound(name) }
	for _, s := range proj.OrderBy {
		patternReads(s.Expr, above, r)
	}
	if where != nil {
		patternReads(where.Predicate, above, r)
	}
	patternReads(proj.Skip, bound, r)
	patternReads(proj.Limit, bound, r)
}

// patternReads accumulates into r the reads of the patterns, comprehensions and
// subqueries in e.
func patternReads(e ast.Expression, bound func(string) bool, r *readSet) {
	if e == nil {
		return
	}
	for n := range ast.Walk(e) {
		switch n.(type) {
		case *ast.PathPattern, *ast.PatternComprehension,
			*ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
			collectReads(n, bound, r)
		}
	}
}

// boundIn returns the names of bound that mean the same variable everywhere under n. A
// CALL subquery sees the variables its importing WITH names and no others, and a later
// WITH of its body drops those it does not keep: a name used after that is another
// variable (rmp #3902). An EXISTS, COUNT or COLLECT subquery sees them all.
//
// It visits n once, however deep the subqueries nest (rmp #4007).
func boundIn(n ast.Node, bound func(string) bool) func(string) bool {
	var (
		other  map[string]struct{}
		bodies map[ast.Node]map[string]struct{} // the names that pass through each body not left yet
		open   []map[string]struct{}            // of the bodies around the node visited, those that pass through all
	)
	ast.WalkScopes(n, func(x ast.Node) bool {
		if cs, ok := x.(*ast.CallSubquery); ok {
			for _, b := range ast.QueryBranches(cs.Query) {
				if bodies == nil {
					bodies = make(map[ast.Node]map[string]struct{})
				}
				through := namesThrough(b)
				set := make(map[string]struct{}, len(through))
				for _, name := range through {
					set[name] = struct{}{}
				}
				bodies[b] = set
			}
			return true
		}
		if kept, ok := bodies[x]; ok {
			if len(open) > 0 {
				around := open[len(open)-1]
				for name := range kept {
					if !has(around, name) {
						delete(kept, name)
					}
				}
			}
			open = append(open, kept)
			return true
		}
		if len(open) > 0 {
			if name := mentionedName(x); name != nil && !has(open[len(open)-1], *name) {
				other = withName(other, *name)
			}
		}
		return true
	}, func(x ast.Node) {
		if _, ok := bodies[x]; ok {
			open = open[:len(open)-1]
			delete(bodies, x)
		}
	})
	if other == nil {
		return bound
	}
	return func(name string) bool {
		_, isOther := other[name]
		return !isOther && bound(name)
	}
}

// namesThrough returns the variables that a CALL subquery with body b takes from its
// importing WITH and that no later WITH of b drops.
func namesThrough(b *ast.SingleQuery) []string {
	importing, kept := ast.ImportingWith(b)
	drop := func(w *ast.With) {
		if w == importing || w.Projection == nil || w.Projection.All {
			return
		}
		same := make(map[string]struct{}, len(w.Projection.Items))
		for _, it := range w.Projection.Items {
			if name := projectionColumnName(it); targetName(it.Expr) == name {
				same[name] = struct{}{}
			}
		}
		kept = slices.DeleteFunc(slices.Clone(kept), func(name string) bool { return !has(same, name) })
	}
	for _, rc := range b.ReadingClauses {
		if w, isWith := rc.(*ast.With); isWith {
			drop(w)
		}
	}
	for _, w := range b.OtherWith() {
		drop(w)
	}
	return kept
}

// collectReads accumulates every read under n.
func collectReads(n ast.Node, bound func(string) bool, r *readSet) {
	bound = boundIn(n, bound)
	for x := range ast.Walk(n) {
		nodeReads(x, bound, r)
	}
}

// clauseWrites returns the write footprint of an updating clause evaluated
// after the clauses that bound the variables in bound.
func clauseWrites(uc ast.UpdatingClause, bound nameView) writeSet {
	var w writeSet
	addClauseWrites(uc, bound.has, &w)
	return w
}

func addClauseWrites(c ast.Node, bound func(string) bool, w *writeSet) {
	switch x := c.(type) {
	case *ast.Create:
		if x.Pattern != nil {
			for _, pp := range x.Pattern.Paths {
				addCreatedPath(pp, bound, w)
			}
		}
	case *ast.Merge:
		addCreatedPath(x.Pattern, bound, w)
		addSetItems(x.OnCreate, w)
		addSetItems(x.OnMatch, w)
	case *ast.Set:
		addSetItems(x.Items, w)
	case *ast.Remove:
		for _, it := range x.Items {
			if len(it.Labels) > 0 {
				w.addLabels(it.Labels)
				w.throughLabels(targetName(it.Target), it.Labels)
				w.addTarget(it.Target)
				continue
			}
			addPropertyTarget(it.Target, w)
		}
	case *ast.Delete:
		w.deletes = true
		for _, e := range x.Expressions {
			w.addTarget(e)
			w.removed = withName(w.removed, targetName(e))
		}
	case *ast.DetachDelete:
		w.deletes = true
		for _, e := range x.Expressions {
			w.addTarget(e)
			w.removed = withName(w.removed, targetName(e))
		}
	case *ast.Foreach:
		inner := func(name string) bool { return name == x.Var || bound(name) }
		var body writeSet
		for _, b := range x.Body {
			addClauseWrites(b, inner, &body)
		}
		body.unname(x.Var)
		w.merge(&body)
	case *ast.CallSubquery:
		sw := subqueryWrites(x, bound)
		w.merge(&sw)
	}
}

// subqueryWrites returns the writes of a CALL subquery body. A variable bound
// inside the body is conservatively treated as fresh, so a CREATE that
// re-references it counts as creating a node. The targets are variables of the scope
// around the CALL.
func subqueryWrites(cs *ast.CallSubquery, bound func(string) bool) writeSet {
	return bodyWrites(cs, boundIn(cs, bound))
}

// bodyWrites is [subqueryWrites] for a bound that already leaves out the other variables
// under cs, the subqueries inside it included.
func bodyWrites(cs *ast.CallSubquery, bound func(string) bool) writeSet {
	var w writeSet
	for _, b := range ast.QueryBranches(cs.Query) {
		for _, rc := range b.ReadingClauses {
			if inner, ok := rc.(*ast.CallSubquery); ok {
				sw := bodyWrites(inner, bound)
				w.merge(&sw)
			}
		}
		for _, uc := range b.UpdatingClauses {
			addClauseWrites(uc, bound, &w)
		}
	}
	for name := range w.targets {
		if !bound(name) {
			w.loseTarget(name)
		}
	}
	return w
}

// addCreatedPath records the entities a CREATE or MERGE path creates: every
// node pattern not already bound, and every relationship.
func addCreatedPath(pp *ast.PathPattern, bound func(string) bool, w *writeSet) {
	if pp == nil {
		return
	}
	for el := pp.Head; el != nil; el = el.Next {
		if el.Relationship != nil {
			typ := ""
			if len(el.Relationship.Types) == 1 {
				typ = el.Relationship.Types[0]
			}
			w.addRel(typ)
		}
		if np := el.Node; np != nil {
			if np.Variable != nil {
				if bound(*np.Variable) {
					if pp.Head.Next != nil {
						w.ends = withName(w.ends, *np.Variable)
					}
					continue
				}
			}
			w.nodes.add(np.Labels)
		}
	}
}

func addSetItems(items []*ast.SetItem, w *writeSet) {
	for _, it := range items {
		if len(it.Labels) > 0 {
			w.addLabels(it.Labels)
			w.throughLabels(targetName(it.Target), it.Labels)
			w.addTarget(it.Target)
			continue
		}
		if v, ok := it.Target.(*ast.Variable); ok {
			// SET n = map / SET n += map: any key.
			w.anyProp = true
			w.through(v.Name, anyPropKey)
			w.addTarget(v)
			continue
		}
		addPropertyTarget(it.Target, w)
	}
}

// addPropertyTarget records a property write through target.
func addPropertyTarget(target ast.Expression, w *writeSet) {
	if p, ok := target.(*ast.Property); ok {
		w.addProp(p.Key)
		w.through(targetName(p.Receiver), propKey(p.Key))
		w.addTarget(p.Receiver)
		return
	}
	name := ""
	if s, ok := target.(*ast.SubscriptExpr); ok {
		name = targetName(s.Expr) // SET n[key] = value
	}
	w.through(name, anyPropKey)
	w.anyProp = true
	w.unknownTarget = true
}
