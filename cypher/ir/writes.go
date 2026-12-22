package ir

import (
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// writes.go — CREATE / MERGE / SET / REMOVE / DELETE translation.
//
// Each write clause translates to one or more write operators layered on top of
// the driving plan (child). The operators are stacked innermost-first so that
// the outermost operator in the plan tree corresponds to the last item processed.
//
// Dispatch entry-point: translator.updatingClause (translator.go).
//
// Supported mappings:
//
//   CREATE (n:Person {name:"Alice"})  → CreateNode("n", ["Person"], "{name:\"Alice\"}", child)
//   CREATE (a)-[:R]->(b)              → CreateRelationship(startVar, "b", "", "R", "", CreateNode("b", …, CreateNode("a", …, child)))
//   MERGE  (n:Person {name:"Alice"})  → Merge(pattern, onCreate, onMatch, boundVars, child)
//   SET    n.name = "Bob"             → SetProperty("n", "name", "\"Bob\"", child)
//   SET    n:Label                    → SetLabels("n", ["Label"], child)
//   REMOVE n.name                     → RemoveProperty("n", "name", child)
//   REMOVE n:Label                    → RemoveLabels("n", ["Label"], child)
//   DELETE n                          → DeleteNode("n", child)
//   DETACH DELETE n                   → DetachDelete("n", child)

// createClause translates a CREATE clause. Each path pattern is translated in
// sequence, with the output of one becoming the child of the next.
//
// A `bound` set tracks every variable already in scope at the start of this
// CREATE clause (from a leading MATCH / WITH / earlier CREATE) plus the
// variables produced by earlier patterns in the same CREATE. When a later
// pattern re-mentions an already-bound variable, the translator references it
// instead of emitting another CreateNode for the same name; this keeps
// `CREATE (a:User), (b:User), (a)-[:F]->(b), (b)-[:F]->(a)` and
// `MATCH (a),(b) CREATE (a)-[:F]->(b)` from spawning duplicate nodes or
// corrupting the schema map.
//
// An element whose property map reads another element of the clause is created after
// it, wherever the two stand (rmp #3849). The analysis refuses a map that reads its
// own element, directly or through others.
func (t *translator) createClause(c *ast.Create, child LogicalPlan) (LogicalPlan, error) {
	child = t.checkEntities(child, c.Pattern.Paths...)
	cr := creation{t: t, plan: child, bound: t.facts(child).live.layer(), defs: map[string]int{}}
	for _, pp := range c.Pattern.Paths {
		if err := cr.addPath(pp); err != nil {
			return nil, err
		}
	}
	for i := range cr.steps {
		if err := t.stopped(); err != nil {
			return nil, err
		}
		cr.emit(i)
	}
	return cr.plan, nil
}

// creation orders the elements of one CREATE clause.
type creation struct {
	t     *translator
	plan  LogicalPlan
	bound nameView
	steps []creationStep
	// defs holds, per variable the clause binds, the step that binds it.
	defs map[string]int
}

// creationStep creates one node or relationship, or binds one path.
type creationStep struct {
	node     *ast.NodePattern
	rel      *ast.RelationshipPattern
	path     *ast.PathPattern
	from, to string // the endpoints of rel, in pattern order
	done     bool
}

// add appends s, which binds name unless the name is bound already.
func (c *creation) add(name *string, s creationStep) {
	if name != nil && !c.bound.has(*name) {
		if _, seen := c.defs[*name]; !seen {
			c.defs[*name] = len(c.steps)
		}
	}
	c.steps = append(c.steps, s)
}

// addPath adds the elements of pp: its first node, then for each hop the other node
// and the relationship, and the path itself.
func (c *creation) addPath(pp *ast.PathPattern) error {
	if pp == nil || pp.Head == nil {
		return nil
	}
	el := pp.Head
	var startVar string
	if el.Node != nil {
		startVar = c.t.ensureNodeVar(el.Node)
		c.add(el.Node.Variable, creationStep{node: el.Node})
	}
	for el = el.Next; el != nil; el = el.Next {
		if err := c.t.stopped(); err != nil {
			return err
		}
		if el.Relationship == nil || el.Node == nil {
			continue
		}
		// A named path needs a column for every relationship it
		// traverses, so an anonymous relationship of a named path gets a
		// synthetic name, exactly as ensureNodeVar names an anonymous node.
		if pp.Variable != nil && el.Relationship.Variable == nil {
			name := c.t.freshAnonVar()
			el.Relationship.Variable = &name
		}
		endVar := c.t.ensureNodeVar(el.Node)
		c.add(el.Node.Variable, creationStep{node: el.Node})
		c.add(el.Relationship.Variable, creationStep{rel: el.Relationship, from: startVar, to: endVar})
		// Subsequent hops chain from the destination of this step.
		startVar = endVar
	}
	// `CREATE p = (...)` binds p to the created path (openCypher 9,
	// CREATE; TCK Return7 [1] header `a | b | p`). Every element of a named path
	// has a name, so the NamedPath chain is complete (rmp #3212).
	if pp.Variable != nil {
		c.add(pp.Variable, creationStep{path: pp})
	}
	return nil
}

// emit stacks the operator of step i on the plan, after those of the steps it needs.
func (c *creation) emit(i int) {
	s := &c.steps[i]
	if s.done {
		return
	}
	s.done = true
	need := func(name string) {
		if j, ok := c.defs[name]; ok {
			c.emit(j)
		}
	}
	needReads := func(props ast.Expression) {
		if props == nil {
			return
		}
		readsName(props, func(name string) bool { need(name); return false })
	}
	switch {
	case s.node != nil:
		needReads(s.node.Properties)
		c.plan = c.t.createNode(s.node, c.plan, &c.bound)
	case s.rel != nil:
		need(s.from)
		need(s.to)
		needReads(s.rel.Properties)
		c.plan = createRelationship(s.rel, c.plan, s.from, s.to)
	default:
		for el := s.path.Head; el != nil; el = el.Next {
			if el.Node != nil && el.Node.Variable != nil {
				need(*el.Node.Variable)
			}
			if el.Relationship != nil && el.Relationship.Variable != nil {
				need(*el.Relationship.Variable)
			}
		}
		c.plan = c.t.applyPathVar(s.path, c.plan)
	}
}

// ensureNodeVar returns the variable name written in np, allocating a fresh
// synthetic "__anon_N" for anonymous patterns and storing it back into
// np.Variable so any later read (in particular [translator.createNode]) sees
// the same name.
//
// The mutation is safe because it is reachable only from an updating clause, and
// updating clauses are translated exactly once, by [FromAST], while the AST is
// still private to the plan-cache builder. It is NOT safe in general to write
// into a translated AST: the reading-clause side of the same mutation raced once
// the AST was published, because a subquery body is re-translated per execution
// (rmp #2508). This comment used to assert "the translator runs on a fresh AST
// per query", which was false as a statement about the cached AST.
func (t *translator) ensureNodeVar(np *ast.NodePattern) string {
	if np.Variable != nil {
		return *np.Variable
	}
	name := t.freshAnonVar()
	np.Variable = &name
	return name
}

// createNode emits a CreateNode operator for the given NodePattern, unless the
// variable is already bound in scope (in which case the pattern is a
// re-reference and the child plan is returned unchanged). Anonymous nodes
// have had a synthetic "__anon_N" name installed on np.Variable upstream by
// [translator.ensureNodeVar], so every anonymous occurrence resolves to a
// fresh creation here.
func (t *translator) createNode(np *ast.NodePattern, child LogicalPlan, bound *nameView) LogicalPlan {
	nodeVar := ""
	if np.Variable != nil {
		nodeVar = *np.Variable
	}
	if nodeVar == "" {
		nodeVar = t.freshAnonVar()
	} else if bound.has(nodeVar) {
		// Re-reference of a variable already bound — either from a
		// leading MATCH/WITH/CREATE, or from an earlier pattern in
		// this same CREATE clause. Do not emit another CreateNode.
		return child
	}
	*bound = bound.with(nodeVar)
	labels := make([]string, len(np.Labels))
	copy(labels, np.Labels)
	props := np.Properties
	if np.Properties != nil {
		if _, isLiteral := allMapValuesLiteral(np.Properties); !isLiteral {
			// Property map contains non-literal expressions (variable refs,
			// property accesses, arithmetic) that cannot be parsed at plan-
			// construction time. Store the AST so the physical builder can
			// construct a per-row evaluation closure.
			return NewCreateNodeExpr(nodeVar, labels, props, np.Properties, child)
		}
	}
	return NewCreateNode(nodeVar, labels, props, child)
}

// createRelationship emits the CreateRelationship of rp, which the pattern writes
// between startVar and endVar, over child, which binds both.
func createRelationship(rp *ast.RelationshipPattern, child LogicalPlan, startVar, endVar string) LogicalPlan {
	relVar := ""
	if rp.Variable != nil {
		relVar = *rp.Variable
	}
	relType := ""
	if len(rp.Types) > 0 {
		relType = rp.Types[0]
	}
	props := rp.Properties
	// Honour the relationship pattern direction: `<-` swaps the endpoint
	// order so the stored edge goes from the right-hand node back to the
	// left-hand node. Direction `none` is treated as outgoing for CREATE
	// (openCypher requires directed CREATE — bidirectional CREATE is a
	// compile-time error elsewhere in the pipeline).
	if rp.Direction == ast.RelDirectionIncoming {
		startVar, endVar = endVar, startVar
	}
	if rp.Properties != nil {
		if _, isLiteral := allMapValuesLiteral(rp.Properties); !isLiteral {
			return NewCreateRelationshipExpr(startVar, endVar, relVar, relType, props, rp.Properties, child)
		}
	}
	return NewCreateRelationship(startVar, endVar, relVar, relType, props, child)
}

// mergeClause translates a MERGE clause.
//
// Three IR shapes are emitted, from most to least specialised:
//
//   - [MergeRelationship]: the pattern is a single-hop relationship between
//     two endpoint variables that are BOTH already bound by the child plan,
//     neither re-asserts labels/properties, and every ON CREATE / ON MATCH
//     action targets the relationship variable. The narrowest, most
//     efficient shape: a single HasEdge check plus a single AddEdge.
//   - [MergePattern]: any other pattern with at least one relationship hop
//     — one or more fresh (not-yet-bound) endpoints, a multi-hop chain, or
//     ON CREATE/ON MATCH actions that target a node variable. Implements
//     openCypher's whole-pattern match-or-create semantics via a
//     search-then-create algorithm.
//   - [Merge]: a pattern with no relationship at all (a lone node).
func (t *translator) mergeClause(m *ast.Merge, child LogicalPlan) (LogicalPlan, error) {
	// Eager pipeline-break when the child contains a DELETE: openCypher
	// requires DELETE's writes to be visible to a subsequent MERGE's
	// match-or-create search. Without the Eager wrap the MERGE-search
	// runs row-by-row interleaved with DELETEs, so the first row's
	// MERGE may match a node that LATER rows would have deleted —
	// surfacing as Merge1 [14]: `MATCH (a:A) DELETE a MERGE (a2:A)
	// RETURN a2.num` returned the second :A node's num before the
	// second row's DELETE completed.
	if _, isolated := child.(*Eager); child != nil && !isolated && t.facts(child).deletes {
		child = NewEager(child)
	}
	child = t.checkEntities(child, m.Pattern)
	if child != nil {
		if r, ok := mergeSingleHopRel(m.Pattern); ok {
			outer := t.facts(child).live
			if outer.has(r.srcVar) {
				if outer.has(r.dstVar) {
					// Extract ON CREATE / ON MATCH SET items whose
					// target is the relationship variable. Other targets
					// (the endpoint nodes or unrelated names) fall back
					// to the node-only Merge path.
					onCreate, ocOk := extractRelKVActions(m.OnCreate, r.relVar)
					onMatch, omOk := extractRelKVActions(m.OnMatch, r.relVar)
					if ocOk && omOk {
						mr := NewMergeRelationshipWithActions(r.srcVar, r.dstVar, r.relVar, r.relType, onCreate, onMatch, child)
						mr.RelProps = r.relPropsAST
						mr.RelPropsAST = r.relPropsAST
						mr.Undirected = r.undirected
						// Carry the non-literal RHS expression ASTs so the
						// physical builder can evaluate `ON MATCH SET r.n =
						// r.n + 1` per row instead of dropping it as a
						// literal-parse failure (fail-silent bug, #1965).
						mr.OnCreateExprs = extractMergeSetExprs(m.OnCreate)
						mr.OnMatchExprs = extractMergeSetExprs(m.OnMatch)
						// MERGE p = (a)-[:R]->(b) on the MergeRelationship
						// shortcut still needs the NamedPath wrapper so the
						// projection of p reconstructs a PathValue from the
						// bound source/dest endpoints. Without it `RETURN p`
						// returns null (Merge5 [10]).
						var plan LogicalPlan = mr
						if m.Pattern != nil && m.Pattern.Variable != nil {
							plan = t.applyPathVar(m.Pattern, plan)
						}
						return plan, nil
					}
				}
			}
		}
	}
	onCreate := make([]string, len(m.OnCreate))
	for i, si := range m.OnCreate {
		onCreate[i] = si.String()
	}
	onMatch := make([]string, len(m.OnMatch))
	for i, si := range m.OnMatch {
		onMatch[i] = si.String()
	}
	// Any remaining pattern with at least one relationship hop needs
	// MergePattern's general whole-pattern search-then-create — the
	// MergeRelationship fast path above only fires for the narrowest shape
	// (both endpoints already bound, no new attributes, actions confined to
	// the relationship). This covers one or more fresh endpoints, multi-hop
	// chains, and node-targeted ON CREATE/ON MATCH actions.
	if m.Pattern != nil && m.Pattern.Head != nil && m.Pattern.Head.Next != nil {
		mp, err := buildMergePatternChain(m.Pattern, t.facts(child).live, onCreate, onMatch, child)
		if err == nil && readsRightward(mp) && (m.Pattern.Variable == nil || len(mp.Hops) == 1) {
			reverseMergePattern(mp)
		}
		if err != nil {
			return nil, err
		}
		// Carry the non-literal RHS expression ASTs so the physical builder
		// can evaluate expression-valued ON CREATE / ON MATCH SET items per
		// row instead of dropping them as literal-parse failures (#1965).
		mp.OnCreateItems = extractMergeSetItems(m.OnCreate)
		mp.OnMatchItems = extractMergeSetItems(m.OnMatch)
		mp.OnCreateExprs = extractMergeSetExprs(m.OnCreate)
		mp.OnMatchExprs = extractMergeSetExprs(m.OnMatch)
		// Whole-entity ON CREATE / ON MATCH SET items (`SET n = <expr>`) on a
		// chain node, which the opaque-string path drops (#2031).
		mp.OnCreateSetAll = extractMergeSetAll(m.OnCreate)
		mp.OnMatchSetAll = extractMergeSetAll(m.OnMatch)
		var plan LogicalPlan = mp
		if m.Pattern.Variable != nil {
			plan = t.applyPathVar(m.Pattern, plan)
		}
		return plan, nil
	}
	// BoundVars carry node/relationship variables only. The path variable
	// (m.Pattern.Variable) is handled separately by applyPathVar below — it
	// is NOT a node/rel slot the Merge operator should write into. Including
	// it in BoundVars would shift firstVar onto the path name and cause
	// op.combineRows to store the bound node at the wrong column, masking
	// the leading-node slot the NamedPath wrapper needs.
	rawBoundVars := patternVars(m.Pattern)
	boundVars := make([]string, 0, len(rawBoundVars))
	for _, v := range rawBoundVars {
		if m.Pattern != nil && m.Pattern.Variable != nil && v == *m.Pattern.Variable {
			continue
		}
		boundVars = append(boundVars, v)
	}
	var plan LogicalPlan
	{
		mergeOp := NewMerge(m.Pattern.String(), onCreate, onMatch, boundVars, child)
		// Surface the first node pattern's property-map AST so the physical
		// builder can install a per-row PropsEvalFn when the map contains
		// non-literal expressions (variable references, property accesses).
		// Without this MERGE patterns like
		//
		//   UNWIND $props AS prop MERGE (p:Person {login: prop.login})
		//
		// silently degrade to literal-only search/create, producing nodes
		// with null instead of the row-driven value.
		if m.Pattern != nil && m.Pattern.Head != nil && m.Pattern.Head.Node != nil {
			mergeOp.NodePropsAST = m.Pattern.Head.Node.Properties
			mergeOp.Labels = append([]string(nil), m.Pattern.Head.Node.Labels...)
		}
		mergeOp.OnCreateItems = extractMergeSetItems(m.OnCreate)
		mergeOp.OnMatchItems = extractMergeSetItems(m.OnMatch)
		// Carry the non-literal RHS expression ASTs so the physical builder
		// can evaluate `ON MATCH SET n.num = n.num + 1` per row instead of
		// dropping it as a literal-parse failure (fail-silent bug, #1965).
		mergeOp.OnCreateExprs = extractMergeSetExprs(m.OnCreate)
		mergeOp.OnMatchExprs = extractMergeSetExprs(m.OnMatch)
		// Whole-entity ON CREATE / ON MATCH SET items (`SET n = <expr>` /
		// `SET n += <expr>`), which the opaque-string action path drops (#2031).
		mergeOp.OnCreateSetAll = extractMergeSetAll(m.OnCreate)
		mergeOp.OnMatchSetAll = extractMergeSetAll(m.OnMatch)
		plan = mergeOp
	}
	// MERGE p = (...) binds a path variable just like MATCH p = (...). Wrap
	// the Merge with a NamedPath so the physical builder can reconstruct a
	// PathValue from the row's leading-node column. Without this `MERGE p
	// = (a {num: 1}) RETURN p` would surface only the bound node value
	// (Merge1 [13] / Merge5 [10]).
	if m.Pattern != nil && m.Pattern.Variable != nil {
		plan = t.applyPathVar(m.Pattern, plan)
	}
	return plan, nil
}

// extractRelKVActions converts ON CREATE / ON MATCH SET items into a
// [KVAction] slice when EVERY item is one of:
//
//   - Property-on-relVar form: `SET <relVar>.<key> = <value>` — each
//     produces a single KVAction.
//   - Literal-map form on relVar: `SET <relVar> = {…}` or
//     `SET <relVar> += {…}` where the RHS is a *ast.MapLiteral whose
//     keys are identifiers and values are themselves literals — each
//     map entry produces a KVAction. The `=` (replace) form additionally
//     prepends a Replace sentinel carrying the RHS key-set so the exec
//     layer clears the edge's existing properties absent from the map
//     before applying the writes (true openCypher REPLACE, #1687). The
//     `+=` (mutate) form is purely additive and emits no sentinel. Closes
//     Merge6 [7].
//   - Entity-copy form on relVar: `SET <relVar> = <otherVar>` or
//     `SET <relVar> += <otherVar>` — a single sentinel KVAction with
//     Key="" and Value="<otherVar>"; for the `=` form Replace=true so the
//     exec layer first clears keys absent from the source entity. Closes
//     Merge6 [6] / Merge7 [4].
//
// Returns ok=false when any item is on a different target (label
// assignment, entity copy from another bound entity, property on a
// different variable, etc.) so the caller falls back to the node-only
// Merge path. relVar="" returns ok=false unless items is empty.
func extractRelKVActions(items []*ast.SetItem, relVar string) ([]KVAction, bool) {
	if len(items) == 0 {
		return nil, true
	}
	if relVar == "" {
		return nil, false
	}
	out := make([]KVAction, 0, len(items))
	for ord, item := range items {
		if item == nil || len(item.Labels) > 0 || item.Value == nil {
			return nil, false
		}
		// Property-on-relVar form.
		if prop, isProp := item.Target.(*ast.Property); isProp {
			recv, isVar := prop.Receiver.(*ast.Variable)
			if !isVar || recv.Name != relVar {
				return nil, false
			}
			out = append(out, KVAction{Key: prop.Key, Value: item.Value.String(), Ord: ord})
			continue
		}
		// Whole-entity form on relVar: SET relVar = … or SET relVar += ….
		if v, isVar := item.Target.(*ast.Variable); isVar && v.Name == relVar {
			isReplace := item.Operator == "="
			// Entity-copy form: SET relVar = otherVar — copy every
			// property of otherVar (a bound node or relationship) onto
			// the relationship. Encoded as a single sentinel KVAction
			// with Key="" and Value="<otherVar>"; the exec layer
			// resolves the source variable from the row at write time.
			// For the `=` form Replace=true so the exec layer first
			// clears keys absent from the source entity (true REPLACE,
			// #1687). Closes Merge6 [6] / Merge7 [4].
			if src, isSrcVar := item.Value.(*ast.Variable); isSrcVar && src.Name != relVar {
				out = append(out, KVAction{Key: "", Value: src.Name, Replace: isReplace, Ord: ord})
				continue
			}
			ml, isMap := item.Value.(*ast.MapLiteral)
			if !isMap {
				return nil, false
			}
			// Every value must be a compile-time literal — variable
			// references or function calls would need per-row evaluation,
			// which MergeRelationship does not yet thread through.
			allLit, _ := allMapValuesLiteral(ml)
			if !allLit {
				return nil, false
			}
			// For the `=` (replace) form, prepend a sentinel carrying the
			// full RHS key-set so the exec layer drops every existing edge
			// property absent from the map before applying the per-key
			// writes. The `+=` (mutate) form is purely additive: no
			// sentinel, keys absent from the map are left untouched.
			if isReplace {
				retain := make([]string, 0, len(ml.Keys))
				for i := range ml.Keys {
					if i >= len(ml.Values) {
						break
					}
					retain = append(retain, ml.Keys[i])
				}
				out = append(out, KVAction{Key: "", Value: "", Replace: true, RetainKeys: retain, Ord: ord})
			}
			for i, key := range ml.Keys {
				if i >= len(ml.Values) {
					break
				}
				out = append(out, KVAction{Key: key, Value: ml.Values[i].String(), Ord: ord})
			}
			continue
		}
		return nil, false
	}
	return out, true
}

// extractMergeSetItems returns a [MergeSetItem] for every property item
// (`SET <var>.<key> = <expr>`) and label item (`SET <var>:<Label>…`) of an
// ON CREATE / ON MATCH list, with names taken from the AST (rmp #3780).
// Whole-entity items are carried by [extractMergeSetAll].
func extractMergeSetItems(items []*ast.SetItem) []MergeSetItem {
	var out []MergeSetItem
	for ord, si := range items {
		if si == nil {
			continue
		}
		if len(si.Labels) > 0 {
			if v, ok := si.Target.(*ast.Variable); ok {
				out = append(out, MergeSetItem{TargetVar: v.Name, Labels: append([]string(nil), si.Labels...), Ord: ord})
			}
			continue
		}
		prop, ok := si.Target.(*ast.Property)
		if !ok || si.Value == nil {
			continue
		}
		if v, ok := prop.Receiver.(*ast.Variable); ok {
			out = append(out, MergeSetItem{TargetVar: v.Name, Key: prop.Key, Value: si.Value.String(), Ord: ord})
		}
	}
	return out
}

// extractMergeSetExprs returns a [MergeSetExpr] for every ON CREATE / ON MATCH
// SET item of the form `SET <var>.<key> = <expr>` whose right-hand side is a
// non-literal expression (arithmetic, property access, function call, etc.).
//
// Literal RHS items (`SET n.k = 42`) are omitted: those are handled by the
// existing opaque-string fast path, which parses the literal at physical-build
// time. Only the non-literal items need a per-row evaluator, so this keeps the
// evaluator set minimal and the literal path byte-identical. Label-set items,
// whole-entity forms (`SET n = {…}` / `SET n += {…}`), and any item whose
// target is not a simple `<var>.<key>` property access are skipped — those are
// not property-write expressions the evaluator applies to.
func extractMergeSetExprs(items []*ast.SetItem) []MergeSetExpr {
	var out []MergeSetExpr
	for ord, si := range items {
		if si == nil || len(si.Labels) > 0 || si.Value == nil {
			continue
		}
		prop, isProp := si.Target.(*ast.Property)
		if !isProp {
			continue
		}
		recv, isVar := prop.Receiver.(*ast.Variable)
		if !isVar {
			continue
		}
		if isLiteralExpr(si.Value) {
			continue
		}
		out = append(out, MergeSetExpr{TargetVar: recv.Name, Key: prop.Key, Value: si.Value, Ord: ord})
	}
	return out
}

// extractMergeSetAll returns a [MergeSetAll] for every ON CREATE / ON MATCH SET
// item of the whole-entity form `SET <var> = <expr>` / `SET <var> += <expr>`
// whose target is a bare variable (not a property access) and which carries no
// label set. The per-property opaque-string path drops such keyless items, so
// the physical builder needs the RHS AST to install a per-row evaluator (#2031).
// Property-write items and label-set items are skipped (handled elsewhere).
func extractMergeSetAll(items []*ast.SetItem) []MergeSetAll {
	var out []MergeSetAll
	for ord, si := range items {
		if si == nil || len(si.Labels) > 0 || si.Value == nil {
			continue
		}
		v, isVar := si.Target.(*ast.Variable)
		if !isVar {
			continue
		}
		out = append(out, MergeSetAll{TargetVar: v.Name, IsReplace: si.Operator == "=", Value: si.Value, Ord: ord})
	}
	return out
}

// singleHopRel describes the canonical single-hop relationship pattern that
// mergeSingleHopRel recognises (two named endpoints, exactly one relationship
// type, no re-asserted labels/properties on the endpoints).
type singleHopRel struct {
	// relPropsAST is the inline relationship property-map AST, retained so the
	// physical builder can install a per-row evaluator when the map carries a
	// non-literal value (e.g. `{kind: r.pk}`). nil when the relationship has no
	// inline property map.
	relPropsAST                     ast.Expression
	srcVar, dstVar, relVar, relType string
	undirected                      bool
}

// mergeSingleHopRel returns a populated [singleHopRel] and true when pp is a
// single-hop directed/undirected
// relationship pattern with two named endpoints and at most one type
// label. relPropsAST carries the inline relationship property-map AST when
// present, or nil when absent. undirected is true for the
// `(a)-[r:T]-(b)` pattern. Returns ok=false for any other shape (zero
// hops, multi-hop, anonymous endpoint, zero or multiple types). The
// check is intentionally narrow: only the canonical Merge5-style shape
// qualifies.
func mergeSingleHopRel(pp *ast.PathPattern) (singleHopRel, bool) {
	if pp == nil || pp.Head == nil {
		return singleHopRel{}, false
	}
	head := pp.Head
	if head.Node == nil || head.Node.Variable == nil {
		return singleHopRel{}, false
	}
	step := head.Next
	if step == nil || step.Relationship == nil || step.Node == nil || step.Node.Variable == nil {
		return singleHopRel{}, false
	}
	if step.Next != nil {
		// Multi-hop — handled by the node-only Merge path for now.
		return singleHopRel{}, false
	}
	if len(step.Relationship.Types) != 1 {
		return singleHopRel{}, false
	}
	if head.Node.Properties != nil || step.Node.Properties != nil ||
		len(head.Node.Labels) != 0 || len(step.Node.Labels) != 0 {
		// sema's checkMergeNoRebind already rejects (at compile time,
		// before translation reaches here) any endpoint that is BOTH
		// already bound AND carries new labels/properties. So an endpoint
		// with labels/properties at this point is necessarily fresh — this
		// fast path requires both endpoints pre-bound, so it does not
		// apply; the caller falls through to buildMergePatternChain, which
		// searches for and, if absent, creates the fresh endpoint(s).
		return singleHopRel{}, false
	}
	rv := ""
	if step.Relationship.Variable != nil {
		rv = *step.Relationship.Variable
	}
	src := *head.Node.Variable
	dst := *step.Node.Variable
	// For outgoing direction the source is head, dst is step; for
	// incoming we swap so the edge is stored in the canonical direction.
	if step.Relationship.Direction == ast.RelDirectionIncoming {
		src, dst = dst, src
	}
	und := step.Relationship.Direction != ast.RelDirectionOutgoing &&
		step.Relationship.Direction != ast.RelDirectionIncoming
	return singleHopRel{
		srcVar:      src,
		dstVar:      dst,
		relVar:      rv,
		relType:     step.Relationship.Types[0],
		relPropsAST: step.Relationship.Properties,
		undirected:  und,
	}, true
}

// readsRightward reports whether the property maps of mp read variables bound to
// their right and none bound to their left. [exec.MergePattern] binds the pattern from
// left to right and a map reads what is bound (rmp #2024), so such a pattern is
// planned from its other end (rmp #3849). A hop may read either of its own ends.
func readsRightward(mp *MergePattern) bool {
	places := make(map[string]int, len(mp.Nodes))
	for i, n := range mp.Nodes {
		if _, seen := places[n.Var]; !seen && !n.Bound && n.Var != "" {
			places[n.Var] = i
		}
	}
	left, right := false, false
	look := func(props ast.Expression, from, to int) {
		if props == nil {
			return
		}
		readsName(props, func(name string) bool {
			if p, ok := places[name]; ok {
				left, right = left || p < from, right || p > to
			}
			return false
		})
	}
	for i, n := range mp.Nodes {
		look(n.PropsAST, i, i)
	}
	for i, h := range mp.Hops {
		look(h.RelPropsAST, i, i+1)
	}
	return right && !left
}

// reverseMergePattern writes the chain of mp from its other end. Every hop keeps its
// stored direction, an undirected one the direction it would be created in.
func reverseMergePattern(mp *MergePattern) {
	slices.Reverse(mp.Nodes)
	slices.Reverse(mp.Hops)
	for i := range mp.Hops {
		mp.Hops[i].Reversed = !mp.Hops[i].Reversed
	}
}

// buildMergePatternChain translates a MERGE path pattern containing at
// least one relationship hop into a [MergePattern] IR node — the general
// case for any shape [mergeSingleHopRel] does not already handle more
// efficiently: one or more fresh (not-yet-bound) endpoints, a chain of two
// or more hops, or ON CREATE/ON MATCH actions that target a node variable
// rather than only the relationship.
//
// outer is the set of variables already bound before this MERGE clause (from
// a leading MATCH/WITH/earlier clause); a node naming one of these is a
// bound chain position, pinned to its existing value and never
// independently searched for or created. Every other named or anonymous
// node position is fresh. A bound position's Labels/Properties are always
// empty by the time translation reaches here: sema's checkMergeNoRebind
// rejects (at compile time) any pattern that re-asserts new labels or
// properties on an already-bound MERGE variable.
//
// A cyclic pattern that reuses the SAME freshly-introduced variable at a
// later chain position — e.g. `MERGE (a)-[:R1]->(b)-[:R2]->(a)` — is a fresh
// endpoint again, carrying the same Var. The physical operator recognises the
// repeat (exec.MergePattern.AddFreshNode) and requires that position to be
// the node bound at the first occurrence when searching, and reuses that node
// when creating, so the whole pattern is matched or created as one unit, as
// openCypher MERGE requires (rmp #3209; it used to be refused here).
//
// Every relationship in the chain is guaranteed by sema to have exactly one
// type, fixed length (never variable-length), and — when a property map is
// present — never a bare parameter reference (checkPathPatternRelTypes /
// checkPathPatternParameterProps), so this function only needs to defend
// against those shapes, never actually route around them.
func buildMergePatternChain(pp *ast.PathPattern, outer nameView, onCreate, onMatch []string, child LogicalPlan) (*MergePattern, error) {
	if pp == nil || pp.Head == nil || pp.Head.Node == nil {
		return nil, fmt.Errorf("cypher: ir: MERGE pattern has no leading node")
	}

	toEndpoint := func(np *ast.NodePattern) MergePatternEndpoint {
		v := ""
		if np.Variable != nil {
			v = *np.Variable
		}
		bound := outer.has(v)
		ep := MergePatternEndpoint{Var: v, Bound: bound}
		if !bound {
			ep.Labels = append([]string(nil), np.Labels...)
			if np.Properties != nil {
				ep.Props = np.Properties
				if _, isLiteral := allMapValuesLiteral(np.Properties); !isLiteral {
					ep.PropsAST = np.Properties
				}
			}
		}
		return ep
	}

	nodes := []MergePatternEndpoint{toEndpoint(pp.Head.Node)}
	var hops []MergePatternHop
	for el := pp.Head.Next; el != nil; el = el.Next {
		if el.Relationship == nil || el.Node == nil {
			return nil, fmt.Errorf("cypher: ir: malformed MERGE pattern: relationship hop missing a node")
		}
		rp := el.Relationship
		if len(rp.Types) != 1 {
			// Defensive: unreachable post-sema (checkPathPatternRelTypes
			// rejects any other count as NoSingleRelationshipType at
			// compile time). Fail loudly rather than silently create an
			// untyped/multi-typed relationship if that guarantee ever
			// regresses.
			return nil, fmt.Errorf("cypher: ir: MERGE relationship must have exactly one type, got %d", len(rp.Types))
		}
		hop := MergePatternHop{
			RelType:    rp.Types[0],
			Undirected: rp.Direction != ast.RelDirectionOutgoing && rp.Direction != ast.RelDirectionIncoming,
			Reversed:   rp.Direction == ast.RelDirectionIncoming,
		}
		if rp.Variable != nil {
			hop.RelVar = *rp.Variable
		}
		if rp.Properties != nil {
			hop.RelProps = rp.Properties
			if _, isLiteral := allMapValuesLiteral(rp.Properties); !isLiteral {
				hop.RelPropsAST = rp.Properties
			}
		}
		nodes = append(nodes, toEndpoint(el.Node))
		hops = append(hops, hop)
	}

	return NewMergePattern(nodes, hops, onCreate, onMatch, child), nil
}

// setClause translates a SET clause. Each SetItem becomes one of:
//   - [SetLabels] for the `SET n:Label` form.
//   - [SetProperty] for the single-property form `SET n.prop = expr`.
//   - [SetAllProperties] for the whole-entity forms `SET n = …` and
//     `SET n += …`, where the right-hand side may be another bound entity, a
//     literal map, or a parameter reference.
func (t *translator) setClause(s *ast.Set, child LogicalPlan) (LogicalPlan, error) {
	plan := child
	for _, item := range s.Items {
		if err := t.stopped(); err != nil {
			return nil, err
		}
		if len(item.Labels) > 0 {
			entityVar := item.Target.String()
			labels := make([]string, len(item.Labels))
			copy(labels, item.Labels)
			plan = NewSetLabels(entityVar, labels, plan)
			continue
		}
		if prop, ok := item.Target.(*ast.Property); ok {
			var entityVar string
			entityVar, plan = t.bindWriteReceiver(prop.Receiver, plan)
			plan = NewSetPropertyExpr(entityVar, prop.Key, item.Value.String(), item.Value, plan)
			continue
		}
		if sub, ok := item.Target.(*ast.SubscriptExpr); ok {
			// SET e[key] = value (rmp #3223): merge the one-entry map
			// {key: value}, a null value removing the property as SET e.k =
			// null does.
			var entityVar string
			entityVar, plan = t.bindWriteReceiver(sub.Expr, plan)
			plan = NewSetAllPropertiesFromExpr(entityVar, dynamicPropertyEntry(sub.Index, item.Value), false, plan)
			continue
		}
		// Whole-entity assignment: `SET n = …` (replace) or `SET n += …` (merge).
		entityVar := item.Target.String()
		isReplace := item.Operator == "="
		plan = newSetAllForValue(entityVar, item.Value, isReplace, plan)
	}
	return plan, nil
}

// bindWriteReceiver returns the variable a SET or REMOVE property item writes
// through, and the plan that binds it.
//
// openCypher admits any expression before the property key of a SET or REMOVE
// item: <set property item> is `<postfix expression> = <value expression>` and
// <remove property item> is `<postfix expression>` (opencypher/openCypher
// 677cbafa, grammar/openCypher.bnf; oC_PropertyExpression in openCypher 9).
// The write operators address their target by variable, so a receiver that is
// not a bare variable — `null`, `(CASE … END)`, `m.k`, a function call — is
// bound first to a synthetic variable with `UNWIND [receiver] AS __anon_N`,
// which yields exactly one row per input row and appends one column. Before rmp
// #3208 the receiver's source text was looked up as a variable name and the
// statement failed with `variable "null" not in schema`. A null receiver makes
// the write a no-op, as it is for a null variable (TCK Set1 [8], Remove1 [5]);
// a non-entity one raises InvalidArgumentType at run time (guardWriteTarget in
// cypher/api.go, the UNWIND element being a scalar column).
func (t *translator) bindWriteReceiver(receiver ast.Expression, plan LogicalPlan) (string, LogicalPlan) {
	if v, ok := receiver.(*ast.Variable); ok {
		return v.Name, plan
	}
	name := t.freshAnonVar()
	list := &ast.ListLiteral{Elements: []ast.Expression{receiver}}
	return name, NewUnwindExpr(list.String(), list, name, plan)
}

// dynamicPropertyEntryFunction is the name of the internal function call the
// translator emits for a dynamic-key SET or REMOVE target, `SET n[key] = value`
// / `REMOVE n[key]` (rmp #3223, the Neo4j 5.24 extension: "the dynamically
// calculated key must evaluate to a STRING value", Neo4j Cypher Manual 5, SET
// and REMOVE). The call's two arguments are the key and the value; the physical
// builder evaluates it per row to the one-entry map {key: value}, raising
// InvalidArgumentType for a key that is not a STRING, and the map is merged
// into the target as `SET n += {…}` merges, a null value removing the key. It
// is not a registered function: the scope analyser rejects it in a query, so
// only the translator can produce it.
const dynamicPropertyEntryFunction = "__dynamic_property_entry"

// dynamicPropertyEntry builds the [dynamicPropertyEntryFunction] call for key
// and value.
func dynamicPropertyEntry(key, value ast.Expression) ast.Expression {
	return &ast.FunctionInvocation{Name: dynamicPropertyEntryFunction, Args: []ast.Expression{key, value}}
}

// newSetAllForValue produces the correct SetAllProperties shape for the given
// RHS expression. Variable references become entity-copy operators (which also
// apply a map-valued variable per row); map literals become literal-map
// operators; parameter references become parameter-source operators. Any other
// expression form — a map-returning function such as properties(m), a map
// projection, coalesce, a subscript — becomes an expression-source operator
// evaluated per row, so the openCypher-valid `SET n = <expr yielding a map>`
// form is supported rather than rejected by the literal-map parser.
func newSetAllForValue(entityVar string, value ast.Expression, isReplace bool, child LogicalPlan) *SetAllProperties {
	switch v := value.(type) {
	case *ast.Variable:
		return NewSetAllPropertiesFromEntity(entityVar, v.Name, isReplace, child)
	case *ast.Parameter:
		return NewSetAllPropertiesFromParam(entityVar, v.Name, isReplace, child)
	case *ast.MapLiteral:
		sap := NewSetAllPropertiesFromMap(entityVar, v, isReplace, child)
		// Retain the map AST so the physical builder can install a per-row
		// evaluator when the map carries a non-literal value (e.g.
		// `SET n += {x: row.y}`); without it such a value is silently dropped.
		sap.MapAST = v
		return sap
	case *ast.NullLiteral:
		// `SET n = null` clears all properties (equivalent to `SET n = {}`);
		// `SET n += null` is a no-op. Routing through an empty map literal
		// gives both behaviours: isReplace=true clears, isReplace=false
		// writes nothing. (Non-null, non-map literals are rejected earlier as
		// a TypeError in the semantic-analysis pass.)
		return NewSetAllPropertiesFromMap(entityVar, &ast.MapLiteral{}, isReplace, child)
	default:
		// A map-valued expression (properties(m), a map projection, coalesce,
		// a subscript, …). Evaluated per row; the exec operator dispatches on
		// the value's runtime kind (map → write entries, node/relationship →
		// copy, null → clear/no-op, other → TypeError). #2027.
		return NewSetAllPropertiesFromExpr(entityVar, value, isReplace, child)
	}
}

// removeClause translates a REMOVE clause. Each RemoveItem becomes either
// RemoveLabels or RemoveProperty.
func (t *translator) removeClause(r *ast.Remove, child LogicalPlan) (LogicalPlan, error) {
	plan := child
	for _, item := range r.Items {
		if len(item.Labels) > 0 {
			entityVar := item.Target.String()
			labels := make([]string, len(item.Labels))
			copy(labels, item.Labels)
			plan = NewRemoveLabels(entityVar, labels, plan)
			continue
		}
		switch tgt := item.Target.(type) {
		case *ast.Property:
			var entityVar string
			entityVar, plan = t.bindWriteReceiver(tgt.Receiver, plan)
			plan = NewRemoveProperty(entityVar, tgt.Key, plan)
		case *ast.SubscriptExpr:
			// REMOVE e[key] (rmp #3223): merging {key: null} removes the
			// property, as REMOVE e.k does.
			var entityVar string
			entityVar, plan = t.bindWriteReceiver(tgt.Expr, plan)
			plan = NewSetAllPropertiesFromExpr(entityVar, dynamicPropertyEntry(tgt.Index, &ast.NullLiteral{}), false, plan)
		default:
			plan = NewRemoveProperty(item.Target.String(), "", plan)
		}
	}
	return plan, nil
}

// deleteClause translates a DELETE clause. Each expression becomes a DeleteNode
// operator stacked on top of the previous plan. The parsed AST is carried
// forward so the exec layer can evaluate non-variable targets (subscripts,
// property access, etc.) per row.
func (t *translator) deleteClause(d *ast.Delete, child LogicalPlan) (LogicalPlan, error) {
	plan := child
	for _, e := range d.Expressions {
		plan = NewDeleteNodeExpr(e.String(), e, plan)
	}
	return plan, nil
}

// detachDeleteClause translates a DETACH DELETE clause.
func (t *translator) detachDeleteClause(d *ast.DetachDelete, child LogicalPlan) (LogicalPlan, error) {
	plan := child
	for _, e := range d.Expressions {
		plan = NewDetachDeleteExpr(e.String(), e, plan)
	}
	return plan, nil
}

// allMapValuesLiteral reports whether every value expression in e is a
// compile-time literal (IntLiteral, FloatLiteral, StringLiteral,
// BoolLiteral, NullLiteral, or a nested MapLiteral/ListLiteral whose
// elements are also all literals). When the answer is true the property
// map can be fully parsed at plan-construction time without a row context.
// Returns (true, true) when e is nil or not a *ast.MapLiteral.
//
// The second return value mirrors the first and is exposed for symmetry
// with callers that read both values with a single declaration.
func allMapValuesLiteral(e ast.Expression) (allLiteral, _ bool) {
	ml, ok := e.(*ast.MapLiteral)
	if !ok {
		return true, true
	}
	for _, v := range ml.Values {
		if !isLiteralExpr(v) {
			return false, false
		}
	}
	return true, true
}

// isLiteralExpr reports whether e is a compile-time Cypher literal.
func isLiteralExpr(e ast.Expression) bool {
	switch v := e.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
		*ast.BoolLiteral, *ast.NullLiteral:
		return true
	case *ast.ListLiteral:
		for _, el := range v.Elements {
			if !isLiteralExpr(el) {
				return false
			}
		}
		return true
	case *ast.MapLiteral:
		for _, mv := range v.Values {
			if !isLiteralExpr(mv) {
				return false
			}
		}
		return true
	default:
		return false
	}
}
