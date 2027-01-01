package cypher

// hints.go — the USING planner hints (rmp #2165, design
// docs/design-schema-indexes-376.md §4).
//
// # What a hint may do
//
// A hint selects among the result-identical plans the planner already proves;
// it never changes a result multiset. Three phases carry it:
//
//  1. Validation, at compile time, over the AST ([analyseHints]). A hint that is
//     unusable by construction — a variable the hinted MATCH does not bind, one
//     an earlier clause bound, a label or type the pattern does not give it, a
//     property no supported predicate uses, two leaf hints on one variable — is
//     a [*HintError] wrapping [ErrInvalidHint], always, as in Neo4j.
//  2. Preparation, at compile time, over the logical plan ([prepareHints]). The
//     translator lifts a WHERE above the whole pattern, so an access path for an
//     interior variable never sees its predicate. For a hinted variable only,
//     the conjuncts that read that variable alone are moved down to sit directly
//     above its leaf; a hinted node that is not a leaf is re-rooted onto its
//     single edge first; a JOIN hint splits the path at its variable into two
//     arms joined on node identity. Every move is result-identical: a conjunct
//     over one variable filters the same rows wherever that variable is bound in
//     a plain (non-optional) chain of expands. A named path is read from the two
//     ends of each hop, in the order the hops are walked, so a move that walks a
//     hop of one the other way is declined, except the re-rooting of a path of
//     one hop, which [ir.NamedPath.Reversed] describes (rmp #4107).
//  3. Enforcement, at build time ([hintState]). Each access path consults the
//     hints: USING SCAN declines every index path for its variable; USING INDEX
//     restricts the paths to the hinted property and bypasses the selectivity
//     and population gates. Neither bypasses the snapshot proof or the
//     pending-delta decline, whose fallbacks are the scan's answer. A path that
//     honours a hint claims it.
//
// # An unfulfilled hint
//
// A hint no path claimed is reported after the build: as a [Notification]
// (Neo4j's HintedIndexNotFound or JoinHintUnfulfillableWarning) by default, or
// as an error wrapping [ErrHintedIndexNotFound] or [ErrJoinHintUnfulfillable]
// when [EngineOptions.HintsError] is set (Neo4j's dbms.cypher.hints_error).
// EngineOptions.Disable* switches win over hints: a disabled path leaves its
// hint unfulfilled.

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
)

// ErrInvalidHint reports a hint that is unusable by construction. It is always
// an error, whatever [EngineOptions.HintsError] says.
var ErrInvalidHint = errors.New("cypher: invalid planner hint")

// ErrHintedIndexNotFound reports, under [EngineOptions.HintsError], an index
// hint no access path could honour. It wraps index.ErrIndexNotFound.
var ErrHintedIndexNotFound = fmt.Errorf("cypher: hinted index not usable: %w", index.ErrIndexNotFound)

// ErrJoinHintUnfulfillable reports, under [EngineOptions.HintsError], a join
// hint the planner could not plan.
var ErrJoinHintUnfulfillable = errors.New("cypher: SemanticError.JoinHintUnfulfillable: join hint cannot be fulfilled")

// HintError is the error of one hint. It wraps [ErrInvalidHint],
// [ErrHintedIndexNotFound] or [ErrJoinHintUnfulfillable]. It is an immutable
// value, safe for concurrent use.
type HintError struct {
	err    error
	Hint   string // the hint as written, e.g. "USING INDEX n:L(p)"
	Reason string
}

// Error implements error. An invalid hint renders with the TCK-style
// "cypher: SemanticError." prefix, which the Bolt layer maps to
// Neo.ClientError.Statement.SemanticError.
func (e *HintError) Error() string {
	if errors.Is(e.err, ErrInvalidHint) {
		return "cypher: SemanticError.InvalidHint: " + e.Hint + ": " + e.Reason
	}
	return e.err.Error() + ": " + e.Hint + ": " + e.Reason
}

// Unwrap returns the sentinel the error wraps.
func (e *HintError) Unwrap() error { return e.err }

// Notification codes of an unfulfilled hint (design §4.2).
const (
	hintIndexNotFoundCode  = "Neo.ClientNotification.Schema.HintedIndexNotFound"
	hintIndexNotFoundTitle = "The request (directly or indirectly) referred to an index that does not exist."
	hintJoinCode           = "Neo.ClientNotification.Statement.JoinHintUnfulfillableWarning"
	hintJoinTitle          = "The database was unable to plan a hinted join."
	hintSeverity           = "WARNING"
	hintCategory           = "HINT"
)

// hintKind tags a [planHint].
type hintKind uint8

const (
	hintIndex hintKind = iota + 1
	hintScan
	hintJoin
)

// planHint is one validated hint. It is immutable after compilation and shared
// by every execution of its plan-cache entry.
type planHint struct {
	text  string // the hint as written
	v     string // the hinted variable (index, scan)
	label string // label or relationship type
	prop  string
	join  []string
	kind  hintKind
	rel   bool // v is a relationship
	seek  bool
	// existenceOnly: the only predicate on v.prop is IS NOT NULL, which no
	// GoGraph access path serves.
	existenceOnly bool
	// staticClaim: the hint is fulfilled by the plan's structure, decided by
	// [prepareHints] (a USING SCAN on a node whose leaf is a label scan of the
	// hinted label, which the builder then keeps).
	staticClaim bool
}

// hintStats counts hint claims; a diagnostic seam read by tests.
var hintClaimCount atomic.Uint64

// ── validation ───────────────────────────────────────────────────────────────

// patternEntity is one variable of a hinted MATCH pattern.
type patternEntity struct {
	labels   []string // node labels, or relationship types
	props    []string // inline property keys
	rel      bool
	varLen   bool
	userName bool
}

// analyseHints validates every hint in q (design §4.2) and returns them in
// source order. A query with no hint returns (nil, nil).
func analyseHints(q ast.Query) ([]planHint, error) {
	var out []planHint
	for _, sq := range ast.QueryBranches(q) {
		hs, err := analyseSingleQueryHints(sq)
		if err != nil {
			return nil, err
		}
		out = append(out, hs...)
	}
	return out, nil
}

// hintClause is a clause of a single query, ordered by source offset.
type hintClause struct {
	c   ast.Clause
	off uint32
}

func analyseSingleQueryHints(sq *ast.SingleQuery) ([]planHint, error) {
	if sq == nil {
		return nil, nil
	}
	clauses := make([]hintClause, 0, len(sq.ReadingClauses)+len(sq.OtherWith())+len(sq.UpdatingClauses))
	hasHints := false
	for _, rc := range sq.ReadingClauses {
		switch m := rc.(type) {
		case *ast.Match:
			clauses = append(clauses, hintClause{m, m.Pos.Offset})
			hasHints = hasHints || len(m.Hints) > 0
		case *ast.OptionalMatch:
			clauses = append(clauses, hintClause{m, m.Pos.Offset})
			hasHints = hasHints || len(m.Hints) > 0
		case *ast.Unwind:
			clauses = append(clauses, hintClause{m, m.Pos.Offset})
		case *ast.With:
			clauses = append(clauses, hintClause{m, m.Pos.Offset})
		}
	}
	if !hasHints {
		return nil, nil
	}
	for _, w := range sq.OtherWith() {
		clauses = append(clauses, hintClause{w, w.Pos.Offset})
	}
	for _, uc := range sq.UpdatingClauses {
		clauses = append(clauses, hintClause{uc, ast.Position{}.Offset})
	}
	sort.SliceStable(clauses, func(i, j int) bool { return clauses[i].off < clauses[j].off })
	bound := map[string]struct{}{}
	var out []planHint
	for _, hc := range clauses {
		var pat *ast.Pattern
		var where *ast.Where
		var hints []ast.Hint
		switch m := hc.c.(type) {
		case *ast.Match:
			pat, where, hints = m.Pattern, m.Where, m.Hints
		case *ast.OptionalMatch:
			pat, where, hints = m.Pattern, m.Where, m.Hints
		case *ast.Unwind:
			bound[m.Variable] = struct{}{}
			continue
		case *ast.With:
			if m.Projection != nil {
				next := map[string]struct{}{}
				if m.Projection.All {
					next = bound
				}
				for _, it := range m.Projection.Items {
					if it.Alias != nil {
						next[*it.Alias] = struct{}{}
					} else if v, ok := it.Expr.(*ast.Variable); ok {
						next[v.Name] = struct{}{}
					}
				}
				bound = next
			}
			continue
		default:
			continue
		}
		ents := patternEntities(pat)
		if len(hints) > 0 {
			hs, err := validateClauseHints(hints, ents, where, bound)
			if err != nil {
				return nil, err
			}
			out = append(out, hs...)
		}
		for v := range ents {
			bound[v] = struct{}{}
		}
	}
	return out, nil
}

// patternEntities returns the named variables of pat with their labels or types
// and inline property keys.
func patternEntities(pat *ast.Pattern) map[string]*patternEntity {
	out := map[string]*patternEntity{}
	if pat == nil {
		return out
	}
	get := func(name string, rel bool) *patternEntity {
		e, ok := out[name]
		if !ok {
			e = &patternEntity{rel: rel, userName: true}
			out[name] = e
		}
		return e
	}
	mapKeys := func(props ast.Expression) []string {
		if m, ok := props.(*ast.MapLiteral); ok {
			return m.Keys
		}
		return nil
	}
	for _, pp := range pat.Paths {
		for el := pp.Head; el != nil; el = el.Next {
			if n := el.Node; n != nil && n.Variable != nil && userWrittenVar(*n.Variable) {
				e := get(*n.Variable, false)
				e.labels = append(e.labels, n.Labels...)
				e.props = append(e.props, mapKeys(n.Properties)...)
			}
			if r := el.Relationship; r != nil && r.Variable != nil && userWrittenVar(*r.Variable) {
				e := get(*r.Variable, true)
				e.labels = append(e.labels, r.Types...)
				e.props = append(e.props, mapKeys(r.Properties)...)
				e.varLen = e.varLen || r.Range != nil
			}
		}
	}
	return out
}

// userWrittenVar reports whether a pattern variable name was written by the
// user rather than minted for an anonymous entity.
func userWrittenVar(name string) bool {
	return name != "" && !strings.HasPrefix(name, "__") && !strings.HasPrefix(name, ast.SyntheticSubqueryVarPrefix)
}

// validateClauseHints checks the hints of one MATCH against its pattern, its
// WHERE and the variables earlier clauses bound.
func validateClauseHints(hints []ast.Hint, ents map[string]*patternEntity, where *ast.Where, bound map[string]struct{}) ([]planHint, error) {
	invalid := func(h ast.Hint, format string, args ...any) error {
		return &HintError{err: ErrInvalidHint, Hint: h.String(), Reason: fmt.Sprintf(format, args...)}
	}
	var conjuncts []ast.Expression
	if where != nil && where.Predicate != nil {
		conjuncts = splitConjuncts(where.Predicate)
	}
	leaf := map[string]bool{}
	out := make([]planHint, 0, len(hints))
	checkVar := func(h ast.Hint, v string) (*patternEntity, error) {
		e, ok := ents[v]
		if !ok {
			if _, was := bound[v]; was {
				return nil, invalid(h, "variable %q is bound by an earlier clause; a hint applies to a variable its own MATCH introduces", v)
			}
			return nil, invalid(h, "variable %q is not bound by this MATCH", v)
		}
		if _, was := bound[v]; was {
			return nil, invalid(h, "variable %q is bound by an earlier clause; a hint applies to a variable its own MATCH introduces", v)
		}
		return e, nil
	}
	hasLabel := func(e *patternEntity, v, l string) bool {
		for _, x := range e.labels {
			if x == l {
				return true
			}
		}
		if e.rel {
			return false
		}
		for _, c := range conjuncts {
			if lp, ok := c.(*ast.LabelPredicate); ok {
				if rv, ok := lp.Receiver.(*ast.Variable); ok && rv.Name == v {
					for _, x := range lp.Labels {
						if x == l {
							return true
						}
					}
				}
			}
		}
		return false
	}
	for _, h := range hints {
		switch x := h.(type) {
		case *ast.IndexHint:
			e, err := checkVar(h, x.Var)
			if err != nil {
				return nil, err
			}
			if leaf[x.Var] {
				return nil, invalid(h, "variable %q already carries a USING INDEX or USING SCAN hint", x.Var)
			}
			leaf[x.Var] = true
			if !hasLabel(e, x.Var, x.LabelOrType) {
				return nil, invalid(h, "%q is not a label or type the pattern gives %q", x.LabelOrType, x.Var)
			}
			if e.varLen {
				return nil, invalid(h, "an index hint cannot apply to a variable-length relationship")
			}
			seekable, existence := propertyUse(x.Var, x.Property, e, conjuncts)
			if !seekable && !existence {
				return nil, invalid(h, "no equality, range, STARTS WITH, IN or IS NOT NULL predicate on %s.%s can use the index", x.Var, x.Property)
			}
			if !seekable && x.Seek {
				return nil, invalid(h, "USING INDEX SEEK needs a seekable predicate on %s.%s; IS NOT NULL is a scan", x.Var, x.Property)
			}
			out = append(out, planHint{kind: hintIndex, text: h.String(), v: x.Var, label: x.LabelOrType,
				prop: x.Property, rel: e.rel, seek: x.Seek, existenceOnly: !seekable})
		case *ast.ScanHint:
			e, err := checkVar(h, x.Var)
			if err != nil {
				return nil, err
			}
			if leaf[x.Var] {
				return nil, invalid(h, "variable %q already carries a USING INDEX or USING SCAN hint", x.Var)
			}
			leaf[x.Var] = true
			if !hasLabel(e, x.Var, x.LabelOrType) {
				return nil, invalid(h, "%q is not a label or type the pattern gives %q", x.LabelOrType, x.Var)
			}
			out = append(out, planHint{kind: hintScan, text: h.String(), v: x.Var, label: x.LabelOrType, rel: e.rel})
		case *ast.JoinHint:
			for _, v := range x.Vars {
				e, err := checkVar(h, v)
				if err != nil {
					return nil, err
				}
				if e.rel {
					return nil, invalid(h, "%q is a relationship; a join is on node variables", v)
				}
			}
			out = append(out, planHint{kind: hintJoin, text: h.String(), join: append([]string(nil), x.Vars...)})
		}
	}
	return out, nil
}

// propertyUse reports whether v.prop is used by a seekable predicate (an inline
// map entry, a WHERE conjunct comparing it by =, <, <=, >, >=, IN or STARTS
// WITH with an operand that reads no property, or an OR of such equalities),
// and whether it is used by an IS NOT NULL. A comparison of two properties is
// not seekable.
func propertyUse(v, prop string, e *patternEntity, conjuncts []ast.Expression) (seekable, existence bool) {
	for _, k := range e.props {
		if k == prop {
			seekable = true
		}
	}
	isTarget := func(x ast.Expression) bool {
		p, ok := x.(*ast.Property)
		if !ok || p.Key != prop {
			return false
		}
		rv, ok := p.Receiver.(*ast.Variable)
		return ok && rv.Name == v
	}
	operandOK := func(x ast.Expression) bool {
		for n := range ast.Walk(x) {
			if _, isProp := n.(*ast.Property); isProp {
				return false
			}
			if vv, isVar := n.(*ast.Variable); isVar && vv.Name == v {
				return false
			}
		}
		return true
	}
	// orOfEqualities reports whether e is an OR of equalities on v.prop, the
	// form an IN list takes once expanded.
	var orOfEqualities func(e ast.Expression) bool
	orOfEqualities = func(e ast.Expression) bool {
		b, ok := e.(*ast.BinaryOp)
		if !ok {
			return false
		}
		switch strings.ToUpper(b.Operator) {
		case "OR":
			return orOfEqualities(b.Left) && orOfEqualities(b.Right)
		case "=":
			return (isTarget(b.Left) && operandOK(b.Right)) || (isTarget(b.Right) && operandOK(b.Left))
		}
		return false
	}
	for _, c := range conjuncts {
		switch x := c.(type) {
		case *ast.BinaryOp:
			op := strings.ToUpper(x.Operator)
			if op == "OR" && orOfEqualities(x) {
				seekable = true
			}
			switch op {
			case "=", "<", "<=", ">", ">=":
				if (isTarget(x.Left) && operandOK(x.Right)) || (isTarget(x.Right) && operandOK(x.Left)) {
					seekable = true
				}
			case "IN", "STARTS WITH":
				if isTarget(x.Left) && operandOK(x.Right) {
					seekable = true
				}
			}
		case *ast.UnaryOp:
			if strings.EqualFold(x.Operator, "IS NOT NULL") && isTarget(x.Operand) {
				existence = true
			}
		}
	}
	return seekable, existence
}

// ── preparation ──────────────────────────────────────────────────────────────

// hintPlan is the outcome of [prepareHints]: the rewritten plan, and for each
// JOIN hint the Selection that carries its join (nil when the shape did not
// qualify).
type hintPlan struct {
	plan     ir.LogicalPlan
	joinSels map[*ir.Selection]int // join Selection → hint index
}

// prepareHints applies the plan rewrites of phase 2 (see the file comment) to
// plan, which the caller owns exclusively (a fresh translation not yet
// published). It never changes a result.
func prepareHints(plan ir.LogicalPlan, hints []planHint) hintPlan {
	hp := hintPlan{plan: plan}
	for i := range hints {
		h := &hints[i]
		switch {
		case h.kind == hintIndex && !h.rel:
			hp.plan = prepareNodeIndexHint(hp.plan, h)
		case h.kind == hintIndex && h.rel:
			hp.plan = prepareRelHint(hp.plan, h.v, true)
		case h.kind == hintScan && h.rel:
			hp.plan = prepareRelHint(hp.plan, h.v, false)
		case h.kind == hintJoin && len(h.join) == 1:
			var sel *ir.Selection
			hp.plan, sel = prepareJoinHint(hp.plan, h.join[0])
			if sel != nil {
				if hp.joinSels == nil {
					hp.joinSels = map[*ir.Selection]int{}
				}
				hp.joinSels[sel] = i
			}
		}
	}
	// After every rewrite: a node SCAN hint is fulfilled when its variable's leaf
	// is a label scan of the hinted label.
	for i := range hints {
		h := &hints[i]
		if h.kind == hintScan && !h.rel {
			h.staticClaim = findPlanNode(hp.plan, func(p ir.LogicalPlan) bool {
				s, ok := p.(*ir.NodeByLabelScan)
				return ok && s.NodeVar == h.v && s.Label == h.label
			}) != nil
		}
	}
	return hp
}

// planChildFields returns setters for every child of p held in a field of
// interface type ir.LogicalPlan, so a rewrite can replace a child in place.
func planChildFields(p ir.LogicalPlan) []reflect.Value {
	rv := reflect.ValueOf(p)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return nil
	}
	rv = rv.Elem()
	if rv.Kind() != reflect.Struct {
		return nil
	}
	lpType := reflect.TypeFor[ir.LogicalPlan]()
	var out []reflect.Value
	for i := 0; i < rv.NumField(); i++ {
		f := rv.Field(i)
		if f.Type() == lpType && f.CanSet() && !f.IsNil() {
			out = append(out, f)
		}
	}
	return out
}

// replaceInPlan replaces old by repl wherever it is a child in root, or
// returns repl when old is root itself.
func replaceInPlan(root, old, repl ir.LogicalPlan) ir.LogicalPlan {
	if root == old {
		return repl
	}
	var walk func(p ir.LogicalPlan) bool
	walk = func(p ir.LogicalPlan) bool {
		for _, f := range planChildFields(p) {
			c, _ := f.Interface().(ir.LogicalPlan)
			if c == old {
				f.Set(reflect.ValueOf(&repl).Elem())
				return true
			}
			if walk(c) {
				return true
			}
		}
		return false
	}
	walk(root)
	return root
}

// parentOf returns the node whose child is target, or nil.
func parentOf(root, target ir.LogicalPlan) ir.LogicalPlan {
	var found ir.LogicalPlan
	var walk func(p ir.LogicalPlan)
	walk = func(p ir.LogicalPlan) {
		if found != nil {
			return
		}
		for _, c := range p.Children() {
			if c == target {
				found = p
				return
			}
			walk(c)
		}
	}
	walk(root)
	return found
}

// findPlanNode returns the first node of root, in pre-order, that match accepts.
func findPlanNode(root ir.LogicalPlan, match func(ir.LogicalPlan) bool) ir.LogicalPlan {
	if root == nil {
		return nil
	}
	if match(root) {
		return root
	}
	for _, c := range root.Children() {
		if n := findPlanNode(c, match); n != nil {
			return n
		}
	}
	return nil
}

// exprVars returns the variable names e reads. ok is false when e names variables in a
// pattern or a subquery, so that names does not have them all ([exprVarRefs]): e then stays
// where all of them are bound (rmp #4118).
func exprVars(e ast.Expression) (names map[string]struct{}, ok bool) {
	names = map[string]struct{}{}
	ok = exprVarRefs(e, names)
	return names, ok
}

// conjoin returns the AND of es (es non-empty).
func conjoin(es []ast.Expression) ast.Expression {
	out := es[0]
	for _, e := range es[1:] {
		out = &ast.BinaryOp{Operator: "AND", Left: out, Right: e}
	}
	return out
}

// newSel returns a Selection of the AND of es over child.
func newSel(es []ast.Expression, child ir.LogicalPlan) *ir.Selection {
	e := conjoin(es)
	return ir.NewSelectionExpr(e.String(), e, child)
}

// pushDownTo moves, from the chain of plain Selections and Expands above
// target, every conjunct that reads only the variables in only, is
// deterministic, and reads at least one of them, into Selections directly above
// target: first those prefer accepts, then the rest. It returns the new root.
func pushDownTo(root, target ir.LogicalPlan, only map[string]struct{}, prefer func(ast.Expression) bool) ir.LogicalPlan {
	var moved []ast.Expression
	node := target
	for {
		parent := parentOf(root, node)
		if parent == nil {
			break
		}
		switch pp := parent.(type) {
		case *ir.Selection:
			if pp.PredicateExpr == nil {
				node = parent
				continue
			}
			var keep []ast.Expression
			for _, c := range splitConjuncts(pp.PredicateExpr) {
				vars, ok := exprVars(c)
				ok = ok && len(vars) > 0 && ir.ExprIsDeterministic(c)
				for v := range vars {
					if _, in := only[v]; !in {
						ok = false
						break
					}
				}
				if ok {
					moved = append(moved, c)
				} else {
					keep = append(keep, c)
				}
			}
			switch {
			case len(keep) == 0:
				root = replaceInPlan(root, pp, pp.Child)
				// node keeps its place: its new parent is pp's parent.
				continue
			case len(keep) != len(splitConjuncts(pp.PredicateExpr)):
				e := conjoin(keep)
				pp.PredicateExpr, pp.Predicate = e, e.String()
			}
			node = parent
			continue
		case *ir.Expand:
			node = parent
			continue
		}
		break
	}
	if len(moved) == 0 {
		return root
	}
	var first, rest []ast.Expression
	for _, c := range moved {
		if prefer != nil && prefer(c) {
			first = append(first, c)
		} else {
			rest = append(rest, c)
		}
	}
	stack := target
	if len(first) > 0 {
		stack = newSel(first, stack)
	}
	if len(rest) > 0 {
		stack = newSel(rest, stack)
	}
	return replaceTargetParent(root, target, stack)
}

// replaceTargetParent makes stack (whose bottom is target) take target's place.
func replaceTargetParent(root, target, stack ir.LogicalPlan) ir.LogicalPlan {
	if stack == target {
		return root
	}
	parent := parentOf(root, target)
	if parent == nil {
		return stack
	}
	for _, f := range planChildFields(parent) {
		if c, _ := f.Interface().(ir.LogicalPlan); c == target {
			f.Set(reflect.ValueOf(&stack).Elem())
		}
	}
	return root
}

// propRef reports whether c reads v.prop.
func propRef(c ast.Expression, v, prop string) bool {
	for n := range ast.Walk(c) {
		if p, ok := n.(*ast.Property); ok && p.Key == prop {
			if rv, ok := p.Receiver.(*ast.Variable); ok && rv.Name == v {
				return true
			}
		}
	}
	return false
}

// prepareNodeIndexHint makes the hinted node a leaf scan of its hinted label
// (re-rooting a single edge when it is the edge's destination) and moves its
// own conjuncts down onto that leaf, the hinted property's first.
func prepareNodeIndexHint(root ir.LogicalPlan, h *planHint) ir.LogicalPlan {
	isLeaf := func(p ir.LogicalPlan) bool {
		s, ok := p.(*ir.NodeByLabelScan)
		return ok && s.NodeVar == h.v
	}
	leaf := findPlanNode(root, isLeaf)
	if leaf == nil {
		root = rerootOnto(root, h.v, h.label)
		leaf = findPlanNode(root, isLeaf)
	}
	if leaf == nil {
		return root
	}
	return pushDownTo(root, leaf, map[string]struct{}{h.v: {}}, func(c ast.Expression) bool {
		return propRef(c, h.v, h.prop)
	})
}

// rerootOnto re-roots the single-edge pattern whose destination is v, so v
// becomes the leaf scan of label: the site
//
//	Selection(v:labels) → Expand(a →…→ v) → NodeByLabelScan(a:A) | AllNodesScan(a)
//
// becomes Scan(v:label) → Expand(v →…→ a) → [Selection(a:A)] with the other
// labels of v re-checked above the scan. The same (a, r, v) bindings result:
// it is the plan the translator emits for the mirrored pattern. A path of that one
// hop is then walked from its last node; a longer named path keeps the plan it has.
func rerootOnto(root ir.LogicalPlan, v, label string) ir.LogicalPlan {
	var site *ir.Selection
	findPlanNode(root, func(p ir.LogicalPlan) bool {
		s, ok := p.(*ir.Selection)
		if !ok {
			return false
		}
		lp, ok := s.PredicateExpr.(*ast.LabelPredicate)
		if !ok {
			return false
		}
		if rv, ok := lp.Receiver.(*ast.Variable); !ok || rv.Name != v {
			return false
		}
		ex, ok := s.Child.(*ir.Expand)
		if !ok || ex.ToVar != v || ex.IntoVar != "" || ex.PathVar != "" || len(ex.SiblingRelVars) != 0 {
			return false
		}
		switch l := ex.Child.(type) {
		case *ir.NodeByLabelScan:
			if l.NodeVar != ex.FromVar {
				return false
			}
		case *ir.AllNodesScan:
			if l.NodeVar != ex.FromVar {
				return false
			}
		default:
			return false
		}
		for _, l := range lp.Labels {
			if l == label {
				site = s
				return true
			}
		}
		return false
	})
	if site == nil {
		return root
	}
	path := pathOver(root, site)
	if path != nil && len(path.Chain) != 2 {
		return root
	}
	ex, _ := site.Child.(*ir.Expand)
	lp, _ := site.PredicateExpr.(*ast.LabelPredicate)
	from := ex.FromVar
	fromLabel := ""
	if l, ok := ex.Child.(*ir.NodeByLabelScan); ok {
		fromLabel = l.Label
	}
	if from == "" {
		from = mintAnchorMirrorName(planNamespace(root))
	}
	var stack ir.LogicalPlan = ir.NewNodeByLabelScan(v, label)
	var others []string
	for _, l := range lp.Labels {
		if l != label {
			others = append(others, l)
		}
	}
	if len(others) > 0 {
		p := &ast.LabelPredicate{Receiver: &ast.Variable{Name: v}, Labels: others}
		stack = ir.NewSelectionExpr(p.String(), p, stack)
	}
	stack = ir.NewExpand(v, ex.RelVar, ex.RelTypes, reverseSingleEdgeDir(ex.Direction), from, stack)
	if fromLabel != "" {
		p := &ast.LabelPredicate{Receiver: &ast.Variable{Name: from}, Labels: []string{fromLabel}}
		stack = ir.NewSelectionExpr(p.String(), p, stack)
	}
	if path != nil {
		path.Chain = []ir.PathChainElement{{NodeVar: v, IsLeading: true},
			{NodeVar: from, RelVar: ex.RelVar, RelTypes: ex.RelTypes, Direction: reverseSingleEdgeDir(ex.Direction)}}
		path.Reversed = !path.Reversed
	}
	return replaceInPlan(root, site, stack)
}

// pathOver returns the named path of fixed-length hops that reads the hops of the
// chain p is in, or nil: the first operator above p that is no hop and no filter.
func pathOver(root, p ir.LogicalPlan) *ir.NamedPath {
	for {
		switch x := parentOf(root, p).(type) {
		case *ir.NamedPath:
			return x
		case *ir.Selection, *ir.Expand, *ir.OptionalExpand, *ir.VarLengthExpand:
			p = x
		default:
			return nil
		}
	}
}

// prepareRelHint moves the conjuncts that read only relationship r down onto
// its Expand (index hint), or gives the Expand a Selection to sit under (scan
// hint), the shapes the relationship access paths recognise.
func prepareRelHint(root ir.LogicalPlan, r string, indexHint bool) ir.LogicalPlan {
	exNode := findPlanNode(root, func(p ir.LogicalPlan) bool {
		ex, ok := p.(*ir.Expand)
		return ok && ex.RelVar == r
	})
	if exNode == nil {
		return root
	}
	if indexHint {
		return pushDownTo(root, exNode, map[string]struct{}{r: {}}, nil)
	}
	if _, ok := parentOf(root, exNode).(*ir.Selection); ok {
		return root
	}
	t := &ast.BoolLiteral{Value: true}
	return replaceTargetParent(root, exNode, ir.NewSelectionExpr(t.String(), t, exNode))
}

// joinVarName is the name the right arm of a join binds the join node under.
func joinVarName(v string) string { return "__join_" + v }

// prepareJoinHint splits the path through v into two arms joined on v (design
// §4.3): the left arm is the plan up to and including the hop into v; the right
// arm scans the far end of the path and walks the hops after v in reverse,
// binding v as [joinVarName](v). The arms are combined by a plain Apply under a
// Selection holding id(v) = id(v'), the relationship-uniqueness conjuncts
// between the arms, and every conjunct of the chain that reads both. It returns
// the new root and the join Selection, or (root, nil) when the shape does not
// qualify: v must be interior (bound by an Expand, not a leaf), and the hops
// after it a chain of plain single-hop Expands with no named path, no
// Expand(Into) and no variable-length hop.
func prepareJoinHint(root ir.LogicalPlan, v string) (ir.LogicalPlan, *ir.Selection) {
	// The first hop out of v.
	firstNode := findPlanNode(root, func(p ir.LogicalPlan) bool {
		ex, ok := p.(*ir.Expand)
		return ok && ex.FromVar == v
	})
	if firstNode == nil {
		return root, nil
	}
	first, _ := firstNode.(*ir.Expand)
	left := first.Child
	// v must be interior: bound by an Expand of the left arm, not scanned.
	if findPlanNode(left, func(p ir.LogicalPlan) bool {
		ex, ok := p.(*ir.Expand)
		return ok && ex.ToVar == v
	}) == nil {
		return root, nil
	}
	leftVars := map[string]struct{}{}
	findPlanNode(left, func(p ir.LogicalPlan) bool {
		if !passesVarsOn(p) {
			for _, n := range p.Vars() {
				leftVars[n] = struct{}{}
			}
		}
		return false
	})
	var leftRels []string
	okLeft := true
	findPlanNode(left, func(p ir.LogicalPlan) bool {
		switch x := p.(type) {
		case *ir.Expand:
			leftRels = append(leftRels, x.RelVar)
		case *ir.VarLengthExpand, *ir.OptionalExpand:
			okLeft = false
		}
		return false
	})
	if !okLeft {
		return root, nil
	}
	// Walk up from the first hop: the right arm's hops and the chain's
	// Selections, until the chain ends.
	hops := []*ir.Expand{first}
	var sels []*ir.Selection
	top := ir.LogicalPlan(first)
	for {
		parent := parentOf(root, top)
		if parent == nil {
			break
		}
		if s, ok := parent.(*ir.Selection); ok {
			sels = append(sels, s)
			top = parent
			continue
		}
		if ex, ok := parent.(*ir.Expand); ok && ex.FromVar == hops[len(hops)-1].ToVar {
			hops = append(hops, ex)
			top = parent
			continue
		}
		break
	}
	if pathOver(root, top) != nil {
		// The path reads the hops in the order the split would undo.
		return root, nil
	}
	rightVars := map[string]struct{}{}
	for _, ex := range hops {
		if ex.IntoVar != "" || ex.PathVar != "" || ex.RelVar == "" || ex.ToVar == "" {
			return root, nil
		}
		if _, clash := leftVars[ex.ToVar]; clash {
			return root, nil
		}
		rightVars[ex.ToVar] = struct{}{}
		rightVars[ex.RelVar] = struct{}{}
	}
	vj := joinVarName(v)
	if _, taken := planNamespace(root)[vj]; taken {
		return root, nil
	}
	// Classify the chain's conjuncts: right-only ones go to the right arm (a
	// one-label predicate on the far end becomes its scan), the rest stay above
	// the join.
	far := hops[len(hops)-1].ToVar
	farLabel := ""
	var rightConj, topConj []ast.Expression
	for _, s := range sels {
		if s.PredicateExpr == nil {
			return root, nil
		}
		for _, c := range splitConjuncts(s.PredicateExpr) {
			if lp, ok := c.(*ast.LabelPredicate); ok && farLabel == "" && len(lp.Labels) == 1 {
				if rv, ok := lp.Receiver.(*ast.Variable); ok && rv.Name == far {
					farLabel = lp.Labels[0]
					continue
				}
			}
			vars, ok := exprVars(c)
			right := ok && len(vars) > 0
			for n := range vars {
				if _, in := rightVars[n]; !in {
					right = false
					break
				}
			}
			if right {
				rightConj = append(rightConj, c)
			} else {
				topConj = append(topConj, c)
			}
		}
	}
	// The right arm: scan the far end, then each hop reversed back to v'.
	var rp ir.LogicalPlan
	if farLabel != "" {
		rp = ir.NewNodeByLabelScan(far, farLabel)
	} else {
		rp = ir.NewAllNodesScan(far)
	}
	var builtRels []string
	for i := len(hops) - 1; i >= 0; i-- {
		ex := hops[i]
		to := ex.FromVar
		if i == 0 {
			to = vj
		}
		rev := ir.NewExpand(ex.ToVar, ex.RelVar, ex.RelTypes, reverseSingleEdgeDir(ex.Direction), to, rp)
		rev.SiblingRelVars = append([]string(nil), builtRels...)
		builtRels = append(builtRels, ex.RelVar)
		rp = rev
	}
	if len(rightConj) > 0 {
		rp = newSel(rightConj, rp)
	}
	// The join key and the relationship uniqueness between the arms.
	key := &ast.BinaryOp{Operator: "=",
		Left:  &ast.FunctionInvocation{Internal: true, Name: "id", Args: []ast.Expression{&ast.Variable{Name: v}}},
		Right: &ast.FunctionInvocation{Internal: true, Name: "id", Args: []ast.Expression{&ast.Variable{Name: vj}}}}
	conj := []ast.Expression{key}
	for _, l := range leftRels {
		if !userOrSynthRel(l) {
			continue
		}
		for _, r := range builtRels {
			conj = append(conj, &ast.BinaryOp{Operator: "<>",
				Left:  &ast.FunctionInvocation{Internal: true, Name: "id", Args: []ast.Expression{&ast.Variable{Name: l}}},
				Right: &ast.FunctionInvocation{Internal: true, Name: "id", Args: []ast.Expression{&ast.Variable{Name: r}}}})
		}
	}
	conj = append(conj, topConj...)
	ap := ir.NewApply(left, rp)
	if findPlanNode(left, func(p ir.LogicalPlan) bool { _, ok := p.(*ir.Argument); return ok }) != nil {
		ap.Disjoint = outerSiblings(hops, leftRels, builtRels)
	}
	join := newSel(conj, ap)
	return replaceInPlan(root, top, join), join
}

// outerSiblings returns the uniqueness check between the right arm's
// relationships and the siblings its hops excluded that neither arm binds: the
// relationships an outer row carries into the left arm's Argument leaf, which the
// rebuilt right arm does not see. nil when there is none. A left arm without that
// leaf holds no such column: a relationship bound earlier has there the column of the
// hop that matched it again, which is among leftRels (rmp #4107).
func outerSiblings(hops []*ir.Expand, leftRels, rightRels []string) *ir.RelDisjoint {
	seen := make(map[string]struct{}, len(leftRels)+len(rightRels))
	for _, s := range leftRels {
		seen[s] = struct{}{}
	}
	for _, s := range rightRels {
		seen[s] = struct{}{}
	}
	var outer []string
	for _, ex := range hops {
		for _, s := range ex.SiblingRelVars {
			if _, known := seen[s]; !known {
				seen[s] = struct{}{}
				outer = append(outer, s)
			}
		}
	}
	if len(outer) == 0 {
		return nil
	}
	return &ir.RelDisjoint{Outer: outer, Inner: slices.Clone(rightRels)}
}

// userOrSynthRel reports whether a relationship variable is named (a user or
// translator name), which the uniqueness conjunct can address.
func userOrSynthRel(r string) bool { return r != "" }

// ── enforcement ──────────────────────────────────────────────────────────────

// hintState is one build's view of its entry's hints: which ones a path
// claimed. It belongs to one build and is not safe for concurrent use; a nil
// *hintState means "no hints", and every method accepts it.
type hintState struct {
	hints   []planHint
	claimed []bool
	joins   map[*ir.Selection]int
}

// newHintState returns the state for one build of entry, or nil when the entry
// carries no hint.
func newHintState(hints []planHint, joins map[*ir.Selection]int) *hintState {
	if len(hints) == 0 {
		return nil
	}
	s := &hintState{hints: hints, claimed: make([]bool, len(hints)), joins: joins}
	for i := range hints {
		s.claimed[i] = hints[i].staticClaim
	}
	return s
}

// leafHint returns the INDEX or SCAN hint on variable v, and its index.
func (s *hintState) leafHint(v string) (*planHint, int) {
	if s == nil || v == "" {
		return nil, -1
	}
	for i := range s.hints {
		h := &s.hints[i]
		if (h.kind == hintIndex || h.kind == hintScan) && h.v == v {
			return h, i
		}
	}
	return nil, -1
}

// forbidsIndex reports whether a USING SCAN hint forbids every index path for v.
func (s *hintState) forbidsIndex(v string) bool {
	h, _ := s.leafHint(v)
	return h != nil && h.kind == hintScan
}

// indexHint returns the USING INDEX hint on node or relationship v.
func (s *hintState) indexHint(v string) (*planHint, int) {
	h, i := s.leafHint(v)
	if h == nil || h.kind != hintIndex {
		return nil, -1
	}
	return h, i
}

// admitsIndex reports whether an index access path on (v, label, prop) may be
// built: no SCAN hint on v, and an INDEX hint on v, if any, names that label
// and property.
func (s *hintState) admitsIndex(v, label, prop string) bool {
	h, _ := s.leafHint(v)
	if h == nil {
		return true
	}
	return h.kind == hintIndex && h.label == label && h.prop == prop
}

// claim records that a path honoured the hint at i.
func (s *hintState) claim(i int) {
	if s == nil || i < 0 {
		return
	}
	if !s.claimed[i] {
		s.claimed[i] = true
		hintClaimCount.Add(1)
	}
}

// claimIndex claims the INDEX hint on (v, label, prop), if any.
func (s *hintState) claimIndex(v, label, prop string) {
	if h, i := s.indexHint(v); h != nil && h.label == label && h.prop == prop {
		s.claim(i)
	}
}

// outcome returns the notifications of the unclaimed hints, or the error of the
// first one when hintsError is set.
func (s *hintState) outcome(hintsError bool) ([]Notification, error) {
	if s == nil {
		return nil, nil
	}
	var notes []Notification
	for i := range s.hints {
		if s.claimed[i] {
			continue
		}
		h := &s.hints[i]
		reason := hintUnfulfilledReason(h)
		if hintsError {
			sentinel := ErrHintedIndexNotFound
			if h.kind == hintJoin {
				sentinel = ErrJoinHintUnfulfillable
			}
			return nil, &HintError{err: sentinel, Hint: h.text, Reason: reason}
		}
		n := Notification{Code: hintIndexNotFoundCode, Title: hintIndexNotFoundTitle,
			Description: h.text + ": " + reason, Severity: hintSeverity, Category: hintCategory}
		if h.kind == hintJoin {
			n.Code, n.Title = hintJoinCode, hintJoinTitle
		}
		notes = append(notes, n)
	}
	return notes, nil
}

// withHintNotes returns the entry's notifications followed by one execution's
// hint notifications, without modifying the shared entry slice.
func withHintNotes(entryNotes, hintNotes []Notification) []Notification {
	if len(hintNotes) == 0 {
		return entryNotes
	}
	out := make([]Notification, 0, len(entryNotes)+len(hintNotes))
	out = append(out, entryNotes...)
	return append(out, hintNotes...)
}

// hintUnfulfilledReason explains why no path claimed h.
func hintUnfulfilledReason(h *planHint) string {
	switch h.kind {
	case hintJoin:
		if len(h.join) != 1 {
			return "GoGraph plans a join on exactly one node variable"
		}
		return "the join needs " + h.join[0] + " to be interior to one unnamed path whose later hops are plain single hops, and the hash join enabled"
	case hintScan:
		if h.rel {
			return "no relationship type (LOOKUP) index can serve a type scan of " + h.v + ":" + h.label + " here"
		}
		return h.v + " is not planned as a label scan of " + h.label + " here"
	default:
		if h.existenceOnly {
			return "GoGraph has no index scan for the IS NOT NULL predicate on " + h.v + "." + h.prop
		}
		return "no index on " + h.label + "(" + h.prop + ") is usable for " + h.v + " in this plan"
	}
}

// ── NodeHashJoin build ───────────────────────────────────────────────────────

// nodeHashJoinBuildCount counts NodeHashJoin builds; a diagnostic seam.
var nodeHashJoinBuildCount atomic.Uint64

// tryBuildNodeHashJoin builds the hinted join of a Selection [prepareHints]
// produced: a hash join on node identity of its Apply's two arms, built on the
// arm with the smaller exact leading-scan count, with the Selection's other
// conjuncts as the residual. Disabled hash joins (EngineOptions.DisableHashJoin)
// win: the Selection is then built as written and the hint stays unclaimed.
func tryBuildNodeHashJoin(
	sel *ir.Selection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || bopts.hints == nil || !bopts.hashJoinEnabled {
		return nil, false, nil
	}
	hi, ok := bopts.hints.joins[sel]
	if !ok {
		return nil, false, nil
	}
	apply, ok := sel.Child.(*ir.Apply)
	if !ok || sel.PredicateExpr == nil {
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil {
		return nil, false, nil
	}
	g := lw.g
	conjuncts := splitConjuncts(sel.PredicateExpr)
	key, ok := conjuncts[0].(*ast.BinaryOp)
	if !ok {
		return nil, false, nil
	}
	leftRows, lok := estimateLeadingScanRows(apply.Outer, labelSrc)
	rightRows, rok := estimateLeadingScanRows(apply.Inner, labelSrc)
	buildLeft := lok && rok && leftRows < rightRows

	outerOp, err := buildOperator(apply.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	outerWidth := schemaWidth(schema)
	outerSchema := copySchema(schema)
	innerSchema := map[string]int{}
	preEdgeKeys := setSnap(bopts.edgeVarMeta)
	prePathChainKeys := setSnap(bopts.pathVarChain)
	prePathMetaKeys := setSnap(bopts.pathVarMeta)
	preVLEKeys := setSnap(bopts.vleRelMeta)
	preTripletLen := len(bopts.expandTripletSeq)
	innerOp, err := buildOperator(apply.Inner, walker, labelSrc, reg, params, innerSchema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	bopts.flushBindPlans()
	for k, v := range innerSchema {
		schema[k] = v + outerWidth
	}
	shiftApplyMetaColumns(bopts, outerWidth, preEdgeKeys, prePathChainKeys, prePathMetaKeys, preVLEKeys, preTripletLen)

	outerKey, innerKey := key.Left, key.Right
	// Only the names each key can read, each whole (rmp #3326, [nodeRefsUse]).
	outerPlan := newRefsRowBindPlan(nil, newRowSchema(outerSchema), bopts, g, nodeRefsUseFor(bopts, outerKey))
	innerPlan := newRefsRowBindPlan(nil, newRowSchema(copySchema(innerSchema)), bopts, g, nodeRefsUseFor(bopts, innerKey))
	outerFn := func(row exec.Row) (expr.Value, error) {
		return evalRow(bopts, outerKey, buildRowCtx(row, outerPlan), params, reg)
	}
	innerFn := func(row exec.Row) (expr.Value, error) {
		return evalRow(bopts, innerKey, buildRowCtx(row, innerPlan), params, reg)
	}
	mb, est := resultByteBudget(bopts)
	var op exec.Operator
	if buildLeft {
		op = exec.NewNodeHashJoin(outerOp, innerOp, outerFn, innerFn, true).WithByteBudget(mb, est)
	} else {
		op = exec.NewNodeHashJoin(innerOp, outerOp, innerFn, outerFn, false).WithByteBudget(mb, est)
	}
	if op, err = applyRelDisjoint(op, apply, schema, bopts); err != nil {
		return nil, false, err
	}
	if len(conjuncts) > 1 {
		// The join is built here, under the residual, so the single wrap point of
		// buildOperator would not see it: profile it explicitly (rmp #2665).
		op = buildResidualFilter(profileIntermediate(bopts, op), conjuncts[1:], copySchema(schema), g, params, reg, bopts)
	}
	bopts.hints.claim(hi)
	nodeHashJoinBuildCount.Add(1)
	return op, true, nil
}
