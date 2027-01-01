package cyphergen

import (
	"math"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Profile selects the grammar subset and the value ranges of a generated query.
type Profile uint8

// The profiles.
const (
	// Fragment is the subset a model evaluator implements: MATCH of node and
	// relationship patterns (fixed length and variable length with an upper
	// bound) with comma-separated paths; WHERE with comparisons, AND, OR, XOR,
	// NOT, IS [NOT] NULL and IN; RETURN with DISTINCT, the aggregates count,
	// sum, min, max, avg and collect, an ORDER BY over every orderable column
	// with id() of every entity variable projected, SKIP and LIMIT (only after
	// an ORDER BY, so the rows they keep are determined); single-pattern
	// CREATE and MERGE; SET, REMOVE, DELETE of a relationship and DETACH DELETE
	// of a node after a MATCH; and parameters. No other function, clause or
	// operator appears.
	Fragment Profile = iota + 1
	// Full is every openCypher 9 clause GoGraph supports, on top of Fragment:
	// OPTIONAL MATCH, WITH (DISTINCT, aggregation, WHERE, ORDER BY, SKIP,
	// LIMIT), UNWIND, UNION and UNION ALL, CASE, arithmetic, string and regular
	// expression operators, label predicates, list indexing and slicing, list
	// and pattern comprehensions, quantifiers, reduce, calls of the list, map,
	// string, numeric, temporal and spatial functions of cypher/funcs, named
	// paths, shortestPath and allShortestPaths, MERGE with ON CREATE and ON
	// MATCH, and CALL of db.labels, db.relationshipTypes, db.propertyKeys,
	// db.indexes and db.constraints, standalone or with YIELD.
	Full
	// Adversarial is the Full grammar with every variable and alias a long
	// Unicode name in backticks, every schema token in backticks, integers
	// and floats over their whole range (NaN and the infinities as divisions),
	// strings of up to 2 KiB of mixed-width code points, and expressions
	// nested up to 100 levels deep, while staying inside the parser's guards
	// (bracket depth 256, 256 CASE keywords, 512 operators).
	Adversarial
)

// String returns the profile's name.
func (p Profile) String() string {
	switch p {
	case Fragment:
		return "Fragment"
	case Full:
		return "Full"
	case Adversarial:
		return "Adversarial"
	}
	return "Profile(" + strconv.Itoa(int(p)) + ")"
}

// Gen returns a random statement of profile p over schema s and the
// parameters it references (values of type int64, float64, string, bool,
// []any or nil). The statement always parses; it may still fail at run time
// with a Cypher error, for instance a type error between values the schema
// does not constrain. It panics on an unknown profile.
//
//nolint:gocritic // hugeParam: s is taken by value on purpose, the caller's Schema is never retained or modified; one 96-byte copy per statement is negligible next to generating it.
func Gen(r *rand.Rand, s Schema, p Profile) (query string, params map[string]any) {
	g := newGen(r, &s, p)
	switch p {
	case Fragment:
		query = g.fragment()
	case Full, Adversarial:
		query = g.full()
	default:
		panic("cyphergen: unknown profile " + p.String())
	}
	return query, g.params
}

// kind is the static type the generator tracks for an expression.
type kind uint8

const (
	kAny kind = iota
	kBool
	kInt
	kFloat
	kString
	kList
	kMap
	kTemporal
	kPoint
	kNode
	kRel
	kPath
)

// entity reports whether k is a graph entity, which only a variable yields.
func (k kind) entity() bool { return k == kNode || k == kRel || k == kPath }

// orderable reports whether a column of kind k joins a total ORDER BY: every
// value kind but list and map, whose order is defined but rarely useful, and
// no entity, which the id() column of the same variable orders.
func (k kind) orderable() bool { return !k.entity() && k != kList && k != kMap }

// kindOf maps a stored property kind to the expression kind it reads as.
// PropTime and PropBytes have no Cypher literal and read as kAny.
func kindOf(pk value.PropertyKind) kind {
	switch pk {
	case value.PropString:
		return kString
	case value.PropInt64:
		return kInt
	case value.PropFloat64:
		return kFloat
	case value.PropBool:
		return kBool
	case value.PropList:
		return kList
	case value.PropTemporal:
		return kTemporal
	case value.PropPoint:
		return kPoint
	}
	return kAny
}

// binding is one variable in scope.
type binding struct {
	name string // Cypher text, backticks included
	k    kind
}

// Budgets that keep every generated query inside the parser's guards and its
// result small enough to run in milliseconds on a graph of a few nodes.
const (
	maxFresh = 4   // fresh node patterns per single query (cartesian bound)
	maxOps   = 300 // operator tokens per query (guard: 512)
	maxCases = 200 // CASE keywords per query (guard: 256)
	maxDeep  = 100 // extra nesting of one Adversarial expression (guard: 256)
)

type gen struct {
	r      *rand.Rand
	s      Schema
	p      Profile
	params map[string]any
	nParam int
	nName  int
	fresh  int
	ops    int
	cases  int
	scope  []binding
}

func newGen(r *rand.Rand, s *Schema, p Profile) *gen {
	g := &gen{r: r, s: *s, p: p, params: map[string]any{}}
	g.s.applyDefaults()
	return g
}

func (g *gen) chance(pct int) bool { return g.r.IntN(100) < pct }

// rich reports a profile beyond Fragment.
func (g *gen) rich() bool { return g.p != Fragment }

func (g *gen) adv() bool { return g.p == Adversarial }

func (g *gen) depth() int {
	switch g.p {
	case Fragment:
		return 2
	case Full:
		return 3
	}
	return 4
}

// name returns a fresh variable or alias name: prefix and a counter, or in
// Adversarial a long Unicode name in backticks ending in the counter, which
// keeps every name distinct.
func (g *gen) name(prefix string) string {
	n := g.nName
	g.nName++
	if !g.adv() {
		return prefix + strconv.Itoa(n)
	}
	sk := randgen.UTF8
	if g.chance(50) {
		sk = randgen.RealisticBlock
	}
	return quoteName(printable(randgen.String(g.r, sk, 200)) + "_" + strconv.Itoa(n))
}

func (g *gen) tok(s string) string { return ident(s, g.adv()) }

func (g *gen) label() string   { return g.tok(g.s.Labels[g.r.IntN(len(g.s.Labels))]) }
func (g *gen) relType() string { return g.tok(g.s.RelTypes[g.r.IntN(len(g.s.RelTypes))]) }
func (g *gen) propKey() PropKey {
	return g.s.PropKeys[g.r.IntN(len(g.s.PropKeys))]
}

// keyKind returns one of the kinds key holds, kAny when it holds none.
func (g *gen) keyKind(pk PropKey) kind {
	if len(pk.Kinds) == 0 {
		return kAny
	}
	return kindOf(pk.Kinds[g.r.IntN(len(pk.Kinds))])
}

func (g *gen) bind(name string, k kind) { g.scope = append(g.scope, binding{name, k}) }

// vars returns the variables in scope of kind k; kAny selects every value
// variable.
func (g *gen) vars(k kind) []binding {
	var out []binding
	for _, b := range g.scope {
		if b.k == k || (k == kAny && !b.k.entity()) {
			out = append(out, b)
		}
	}
	return out
}

func (g *gen) pickVar(k kind) (binding, bool) {
	vs := g.vars(k)
	if len(vs) == 0 {
		return binding{}, false
	}
	return vs[g.r.IntN(len(vs))], true
}

// entityVar returns a node or relationship variable in scope.
func (g *gen) entityVar() (binding, bool) {
	vs := append(g.vars(kNode), g.vars(kRel)...)
	if len(vs) == 0 {
		return binding{}, false
	}
	return vs[g.r.IntN(len(vs))], true
}

// unbind removes the variable called name from the scope.
func (g *gen) unbind(name string) {
	out := g.scope[:0]
	for _, b := range g.scope {
		if b.name != name {
			out = append(out, b)
		}
	}
	g.scope = out
}

// ─── literals and parameters ────────────────────────────────────────────────

func (g *gen) scalarKind() kind {
	return []kind{kInt, kFloat, kString, kBool}[g.r.IntN(4)]
}

func (g *gen) intValue() int64 {
	if g.adv() {
		return randgen.Int64(g.r, math.MinInt64, math.MaxInt64)
	}
	if !g.rich() && g.r.IntN(edgeOneIn) == 0 {
		return edgeInt(g.r)
	}
	return randgen.Int64(g.r, -1000, 1000)
}

func (g *gen) floatValue() float64 {
	if g.adv() {
		return randgen.Float64(g.r, math.Inf(-1), math.Inf(1))
	}
	if !g.rich() && g.r.IntN(edgeOneIn) == 0 {
		return edgeFloat(g.r)
	}
	return randgen.Float64(g.r, -1000, 1000)
}

func (g *gen) stringValue() string {
	if g.adv() {
		sk := randgen.UTF8
		if g.chance(30) {
			sk = randgen.RealisticBlock
		}
		return randgen.String(g.r, sk, 2048)
	}
	sk := randgen.ASCII
	if g.chance(30) {
		sk = randgen.UTF8
	}
	return randgen.String(g.r, sk, 12)
}

func (g *gen) intLit() string {
	i := g.intValue()
	if i < 0 {
		g.ops++
	}
	return intLit(i)
}

func (g *gen) floatLit() string {
	f := g.floatValue()
	if math.IsNaN(f) || math.IsInf(f, 0) || math.Signbit(f) {
		g.ops++
	}
	return floatLit(f)
}

// smallInt returns a non-negative integer literal in [0, n].
func (g *gen) smallInt(n int) string { return strconv.Itoa(g.r.IntN(n + 1)) }

func (g *gen) lit(k kind) string {
	switch k {
	case kBool:
		if g.r.IntN(2) == 0 {
			return "true"
		}
		return "false"
	case kInt:
		return g.intLit()
	case kFloat:
		return g.floatLit()
	case kString:
		return quoteString(g.stringValue())
	case kList:
		ek := g.scalarKind()
		n := g.r.IntN(4)
		items := make([]string, n)
		for i := range items {
			items[i] = g.lit(ek)
		}
		return "[" + strings.Join(items, ", ") + "]"
	case kMap:
		return g.mapLit(func(pk PropKey) string { return g.lit(g.litKind(g.keyKind(pk))) })
	case kTemporal:
		return g.temporalLit()
	case kPoint:
		return g.pointLit()
	case kAny:
		if g.chance(10) {
			return "null"
		}
		return g.lit(g.scalarKind())
	}
	return "null"
}

// litKind narrows k to a kind with a literal in the profile: Fragment has no
// temporal, spatial or map literal and writes kAny as a scalar.
func (g *gen) litKind(k kind) kind {
	switch {
	case k == kAny, k.entity():
		return g.scalarKind()
	case !g.rich() && (k == kTemporal || k == kPoint || k == kMap):
		return g.scalarKind()
	}
	return k
}

// mapLit returns a map literal over distinct property keys, valued by val.
func (g *gen) mapLit(val func(PropKey) string) string {
	n := 1 + g.r.IntN(min(3, len(g.s.PropKeys)))
	perm := g.r.Perm(len(g.s.PropKeys))[:n]
	items := make([]string, n)
	for i, j := range perm {
		pk := g.s.PropKeys[j]
		items[i] = g.tok(pk.Name) + ": " + val(pk)
	}
	return "{" + strings.Join(items, ", ") + "}"
}

func (g *gen) temporalLit() string {
	y, mo, d := 1+g.r.IntN(9999), 1+g.r.IntN(12), 1+g.r.IntN(28)
	h, mi, s := g.r.IntN(24), g.r.IntN(60), g.r.IntN(60)
	pad := func(v, w int) string {
		t := strconv.Itoa(v)
		return strings.Repeat("0", max(0, w-len(t))) + t
	}
	date := pad(y, 4) + "-" + pad(mo, 2) + "-" + pad(d, 2)
	tm := pad(h, 2) + ":" + pad(mi, 2) + ":" + pad(s, 2)
	switch g.r.IntN(7) {
	case 0:
		return g.call("date", quoteString(date))
	case 1:
		return g.call("localtime", quoteString(tm))
	case 2:
		return g.call("time", quoteString(tm+"+01:00"))
	case 3:
		return g.call("localdatetime", quoteString(date+"T"+tm))
	case 4:
		return g.call("datetime", quoteString(date+"T"+tm+"Z"))
	case 5:
		return g.call("date", "{year: "+strconv.Itoa(y)+", month: "+strconv.Itoa(mo)+", day: "+strconv.Itoa(d)+"}")
	}
	return g.call("duration", quoteString("P"+strconv.Itoa(g.r.IntN(5))+"DT"+strconv.Itoa(g.r.IntN(30))+"M"))
}

func (g *gen) pointLit() string {
	f := func(lo, hi float64) string {
		v := randgen.Float64(g.r, lo, hi)
		if math.Signbit(v) {
			g.ops++
		}
		return floatLit(v)
	}
	switch g.r.IntN(3) {
	case 0:
		return g.call("point", "{x: "+f(-1e6, 1e6)+", y: "+f(-1e6, 1e6)+"}")
	case 1:
		return g.call("point", "{x: "+f(-1e6, 1e6)+", y: "+f(-1e6, 1e6)+", z: "+f(-1e6, 1e6)+"}")
	}
	return g.call("point", "{longitude: "+f(-180, 180)+", latitude: "+f(-90, 90)+"}")
}

// param registers a parameter of kind k and returns its reference.
func (g *gen) param(k kind) string {
	name := "p" + strconv.Itoa(g.nParam)
	g.nParam++
	g.params[name] = g.paramValue(k)
	return "$" + name
}

func (g *gen) paramValue(k kind) any {
	switch k {
	case kBool:
		return g.r.IntN(2) == 0
	case kInt:
		return g.intValue()
	case kFloat:
		f := g.floatValue()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			f = 0.5
		}
		return f
	case kString:
		return g.stringValue()
	case kList:
		n := g.r.IntN(4)
		out := make([]any, n)
		ek := []kind{kInt, kString}[g.r.IntN(2)]
		for i := range out {
			out[i] = g.paramValue(ek)
		}
		return out
	}
	if g.chance(10) {
		return nil
	}
	return g.paramValue(g.scalarKind())
}

func paramable(k kind) bool {
	return k == kAny || k == kBool || k == kInt || k == kFloat || k == kString || k == kList
}

// call returns a function invocation. Every function name the generator
// emits passes through here, so a test can check them against the registry.
func (g *gen) call(name string, args ...string) string {
	return name + "(" + strings.Join(args, ", ") + ")"
}

// ─── expressions ────────────────────────────────────────────────────────────

// expr returns an expression of kind k with at most d further levels.
func (g *gen) expr(k kind, d int) string {
	if k.entity() {
		if b, ok := g.pickVar(k); ok {
			return b.name
		}
		return "null"
	}
	if d <= 0 || g.ops >= maxOps {
		return g.leaf(k)
	}
	if g.rich() && g.cases < maxCases && g.chance(6) {
		return g.caseExpr(k, d)
	}
	switch k {
	case kBool:
		return g.boolExpr(d)
	case kInt:
		return g.intExpr(d)
	}
	if !g.rich() {
		return g.leaf(k)
	}
	switch k {
	case kFloat:
		return g.floatExpr(d)
	case kString:
		return g.stringExpr(d)
	case kList:
		return g.listExpr(d)
	case kMap:
		if b, ok := g.entityVar(); ok && g.chance(30) {
			return g.call("properties", b.name)
		}
		return g.mapLit(func(pk PropKey) string { return g.expr(g.keyKind(pk), d-1) })
	case kTemporal:
		if g.chance(20) {
			g.ops++
			return "(" + g.temporalLit() + " + " + g.call("duration", quoteString("P1D")) + ")"
		}
		return g.temporalLit()
	case kPoint:
		return g.pointLit()
	}
	// kAny
	switch g.r.IntN(10) {
	case 0:
		return g.call("coalesce", g.expr(kAny, d-1), g.expr(kAny, d-1))
	case 1:
		return g.call([]string{"head", "last"}[g.r.IntN(2)], g.expr(kList, d-1))
	case 2:
		return g.expr(kList, d-1) + "[" + g.smallInt(3) + "]"
	}
	return g.expr([]kind{kBool, kInt, kFloat, kString, kList, kMap, kTemporal, kPoint}[g.r.IntN(8)], d)
}

// leaf returns a variable, a property, a parameter or a literal of kind k.
func (g *gen) leaf(k kind) string {
	if b, ok := g.pickVar(k); ok && g.chance(35) {
		return b.name
	}
	if e, ok := g.entityVar(); ok && g.chance(45) {
		if prop, ok := g.prop(e, k); ok {
			return prop
		}
	}
	if paramable(k) && g.chance(15) {
		return g.param(k)
	}
	return g.lit(g.litKind(k))
}

// prop returns a property of e whose key holds values of kind k (any key for
// kAny), and false when no key does.
func (g *gen) prop(e binding, k kind) (string, bool) {
	var keys []PropKey
	for _, pk := range g.s.PropKeys {
		if k == kAny {
			keys = append(keys, pk)
			continue
		}
		for _, pkk := range pk.Kinds {
			if kindOf(pkk) == k {
				keys = append(keys, pk)
				break
			}
		}
	}
	if len(keys) == 0 {
		return "", false
	}
	return e.name + "." + g.tok(keys[g.r.IntN(len(keys))].Name), true
}

func (g *gen) binary(l, op, r string) string {
	g.ops++
	return "(" + l + " " + op + " " + r + ")"
}

// nearStored returns a comparison of a property with a value stored under its key or the
// next one to it, of the same kind of number or of the other: the boundary at which two
// implementations of one comparison differ, if they do.
func (g *gen) nearStored() (string, bool) {
	e, ok := g.entityVar()
	if !ok {
		return "", false
	}
	pk := g.propKey()
	if len(pk.Samples) == 0 {
		return "", false
	}
	l, ok := g.nearLit(pk.Samples[g.r.IntN(len(pk.Samples))])
	if !ok {
		return "", false
	}
	p := e.name + "." + g.tok(pk.Name)
	switch g.r.IntN(8) {
	case 0:
		return g.binary(p, "IN", "["+l+"]"), true
	case 1:
		return g.binary(l, compareOps[g.r.IntN(len(compareOps))], p), true
	}
	return g.binary(p, compareOps[g.r.IntN(len(compareOps))], l), true
}

// nearLit returns the literal of v or of a neighbour of v, and false for a value that
// has none.
func (g *gen) nearLit(v value.PropertyValue) (string, bool) {
	number := func(i int64, f float64, isInt bool) string {
		if isInt {
			if i < 0 {
				g.ops++
			}
			return intLit(i)
		}
		if math.Signbit(f) {
			g.ops++
		}
		return floatLit(f)
	}
	d := int64(g.r.IntN(3) - 1)
	switch v.Kind() {
	case value.PropInt64:
		i, _ := v.Int64()
		if g.chance(50) {
			return number(0, float64(i)+float64(d), false), true
		}
		if d > 0 && i == math.MaxInt64 || d < 0 && i == math.MinInt64 {
			d = 0
		}
		return number(i+d, 0, true), true
	case value.PropFloat64:
		f, _ := v.Float64()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", false // no literal: Fragment has no division
		}
		if g.chance(50) && f >= -(1<<62) && f <= 1<<62 {
			return number(int64(f)+d, 0, true), true
		}
		return number(0, math.Nextafter(f, f+float64(d)), false), true
	case value.PropString:
		s, _ := v.String()
		if d > 0 {
			s += "a"
		}
		return quoteString(s), true
	case value.PropBool:
		b, _ := v.Bool()
		return strconv.FormatBool(b), true
	}
	return "", false
}

var compareOps = []string{"=", "<>", "<", "<=", ">", ">="}

func (g *gen) boolExpr(d int) string {
	if g.chance(25) {
		if e, ok := g.nearStored(); ok {
			return e
		}
	}
	n := 5
	if g.rich() {
		n = 9
	}
	switch g.r.IntN(n) {
	case 0, 1:
		kc := g.scalarKind()
		if g.rich() && g.chance(10) {
			kc = kTemporal
		}
		other := kc
		if g.chance(40) { // a number against one of the other kind
			switch kc {
			case kInt:
				other = kFloat
			case kFloat:
				other = kInt
			}
		}
		return g.binary(g.expr(kc, d-1), compareOps[g.r.IntN(len(compareOps))], g.expr(other, d-1))
	case 2:
		return g.binary(g.expr(kBool, d-1), []string{"AND", "OR", "XOR"}[g.r.IntN(3)], g.expr(kBool, d-1))
	case 3:
		switch g.r.IntN(3) {
		case 0:
			g.ops++
			return "(NOT " + g.expr(kBool, d-1) + ")"
		case 1:
			g.ops++
			return "(" + g.expr(kAny, d-1) + " IS NULL)"
		}
		g.ops += 2
		return "(" + g.expr(kAny, d-1) + " IS NOT NULL)"
	case 4:
		kc := g.scalarKind()
		rhs := g.lit(kList)
		switch {
		case g.chance(30):
			rhs = g.param(kList)
		case g.chance(60):
			items := make([]string, 1+g.r.IntN(3))
			for i := range items {
				items[i] = g.lit(kc)
			}
			rhs = "[" + strings.Join(items, ", ") + "]"
		}
		return g.binary(g.expr(kc, d-1), "IN", rhs)
	case 5:
		op := []string{"STARTS WITH", "ENDS WITH", "CONTAINS"}[g.r.IntN(3)]
		return g.binary(g.expr(kString, d-1), op, g.expr(kString, d-1))
	case 6:
		if b, ok := g.pickVar(kNode); ok {
			return b.name + ":" + g.label()
		}
		re := []string{".*", "a.*", "[0-9]+", "(?i)b.*", ""}[g.r.IntN(5)]
		return g.binary(g.expr(kString, d-1), "=~", quoteString(re))
	case 7:
		q := []string{"any", "all", "none", "single"}[g.r.IntN(4)]
		x, ek := g.name("x"), g.scalarKind()
		src := g.listOf(ek, d-1)
		mark := len(g.scope)
		g.bind(x, ek)
		pred := g.expr(kBool, d-1)
		g.scope = g.scope[:mark]
		return q + "(" + x + " IN " + src + " WHERE " + pred + ")"
	}
	return g.expr(kBool, d-1)
}

// listOf returns a list expression whose elements are of kind ek.
func (g *gen) listOf(ek kind, d int) string {
	if ek == kInt && g.chance(30) {
		return g.call("range", g.smallInt(2), g.smallInt(5))
	}
	items := make([]string, g.r.IntN(4))
	for i := range items {
		items[i] = g.expr(ek, d-1)
	}
	return "[" + strings.Join(items, ", ") + "]"
}

func (g *gen) intExpr(d int) string {
	if !g.rich() {
		if b, ok := g.entityVar(); ok && g.chance(40) {
			return g.call("id", b.name)
		}
		return g.leaf(kInt)
	}
	switch g.r.IntN(9) {
	case 0, 1:
		return g.binary(g.expr(kInt, d-1), []string{"+", "-", "*", "%"}[g.r.IntN(4)], g.expr(kInt, d-1))
	case 2:
		g.ops++
		return "(-" + g.expr(kInt, d-1) + ")"
	case 3:
		return g.call([]string{"abs", "sign"}[g.r.IntN(2)], g.expr(kInt, d-1))
	case 4:
		if g.chance(50) {
			return g.call("size", g.expr(kList, d-1))
		}
		return g.call("size", g.expr(kString, d-1))
	case 5:
		if b, ok := g.pickVar(kPath); ok {
			return g.call("length", b.name)
		}
		if b, ok := g.entityVar(); ok {
			return g.call("id", b.name)
		}
	case 6:
		return g.call("toInteger", g.expr([]kind{kString, kFloat, kInt}[g.r.IntN(3)], d-1))
	case 7:
		return "reduce(" + g.reduceBody(d) + ")"
	}
	return g.leaf(kInt)
}

// reduceBody returns the arguments of an integer reduce over a list.
func (g *gen) reduceBody(d int) string {
	acc, x := g.name("a"), g.name("x")
	src := g.listOf(kInt, d-1)
	mark := len(g.scope)
	g.bind(acc, kInt)
	g.bind(x, kInt)
	body := g.binary(acc, "+", x)
	g.scope = g.scope[:mark]
	return acc + " = " + g.smallInt(3) + ", " + x + " IN " + src + " | " + body
}

func (g *gen) floatExpr(d int) string {
	switch g.r.IntN(6) {
	case 0, 1:
		return g.binary(g.expr(kFloat, d-1), []string{"+", "-", "*", "/"}[g.r.IntN(4)], g.expr(kFloat, d-1))
	case 2:
		fn := []string{"sqrt", "abs", "floor", "ceil", "round", "sin", "cos", "exp", "log", "log10", "atan"}[g.r.IntN(11)]
		return g.call(fn, g.expr(kFloat, d-1))
	case 3:
		return g.call("toFloat", g.expr([]kind{kString, kInt}[g.r.IntN(2)], d-1))
	case 4:
		return g.call([]string{"pi", "e"}[g.r.IntN(2)])
	}
	return g.leaf(kFloat)
}

func (g *gen) stringExpr(d int) string {
	switch g.r.IntN(8) {
	case 0:
		return g.binary(g.expr(kString, d-1), "+", g.expr(kString, d-1))
	case 1:
		fn := []string{"toUpper", "toLower", "trim", "ltrim", "rtrim", "reverse"}[g.r.IntN(6)]
		return g.call(fn, g.expr(kString, d-1))
	case 2:
		if g.chance(50) {
			return g.call("substring", g.expr(kString, d-1), g.smallInt(4))
		}
		return g.call("substring", g.expr(kString, d-1), g.smallInt(4), g.smallInt(4))
	case 3:
		return g.call([]string{"left", "right"}[g.r.IntN(2)], g.expr(kString, d-1), g.smallInt(4))
	case 4:
		return g.call("replace", g.expr(kString, d-1), g.expr(kString, d-1), g.expr(kString, d-1))
	case 5:
		return g.call("toString", g.expr(g.scalarKind(), d-1))
	case 6:
		if b, ok := g.pickVar(kRel); ok {
			return g.call("type", b.name)
		}
	}
	return g.leaf(kString)
}

func (g *gen) listExpr(d int) string {
	switch g.r.IntN(9) {
	case 0:
		return g.listOf(g.scalarKind(), d)
	case 1:
		if b, ok := g.entityVar(); ok {
			return g.call("keys", b.name)
		}
	case 2:
		if b, ok := g.pickVar(kNode); ok {
			return g.call("labels", b.name)
		}
	case 3:
		if b, ok := g.pickVar(kPath); ok {
			return g.call([]string{"nodes", "relationships"}[g.r.IntN(2)], b.name)
		}
	case 4:
		return g.call([]string{"tail", "reverse"}[g.r.IntN(2)], g.expr(kList, d-1))
	case 5:
		return g.call("split", g.expr(kString, d-1), quoteString(","))
	case 6:
		x, ek := g.name("x"), g.scalarKind()
		src := g.listOf(ek, d-1)
		mark := len(g.scope)
		g.bind(x, ek)
		var where, proj string
		if g.chance(50) {
			where = " WHERE " + g.expr(kBool, d-1)
		}
		if g.chance(60) {
			proj = " | " + g.expr(kAny, d-1)
		}
		g.scope = g.scope[:mark]
		return "[" + x + " IN " + src + where + proj + "]"
	case 7:
		if c, ok := g.patternComprehension(d); ok {
			return c
		}
	case 8:
		return g.expr(kList, d-1) + "[" + g.smallInt(2) + ".." + g.smallInt(4) + "]"
	}
	return g.leaf(kList)
}

// patternComprehension returns [path WHERE pred | projection] anchored on a
// bound node; the variables the path introduces are local to it.
func (g *gen) patternComprehension(d int) (string, bool) {
	if len(g.vars(kNode)) == 0 {
		return "", false
	}
	mark, fresh := len(g.scope), g.fresh
	path := g.path(patComp, false)
	var where string
	if g.chance(40) {
		where = " WHERE " + g.expr(kBool, d-1)
	}
	proj := g.expr(kAny, d-1)
	g.scope, g.fresh = g.scope[:mark], fresh
	return "[" + path + where + " | " + proj + "]", true
}

func (g *gen) caseExpr(k kind, d int) string {
	g.cases++
	var b strings.Builder
	b.WriteString("CASE")
	simple := g.chance(40)
	sk := g.scalarKind()
	if simple {
		b.WriteString(" " + g.expr(sk, d-1))
	}
	for range 1 + g.r.IntN(2) {
		if simple {
			b.WriteString(" WHEN " + g.lit(sk))
		} else {
			b.WriteString(" WHEN " + g.expr(kBool, d-1))
		}
		b.WriteString(" THEN " + g.expr(k, d-1))
	}
	if g.chance(70) {
		b.WriteString(" ELSE " + g.expr(k, d-1))
	}
	b.WriteString(" END")
	return b.String()
}

// deep wraps e in up to maxDeep levels of nesting: parentheses,
// singleton lists indexed back, or nested CASE expressions (Adversarial).
func (g *gen) deep(e string) string {
	switch g.r.IntN(3) {
	case 0:
		n := 1 + g.r.IntN(maxDeep)
		return strings.Repeat("(", n) + e + strings.Repeat(")", n)
	case 1:
		n := 1 + g.r.IntN(maxDeep/2)
		return strings.Repeat("[", n) + e + strings.Repeat("]", n) + strings.Repeat("[0]", n)
	}
	n := min(1+g.r.IntN(20), maxCases-g.cases)
	g.cases += n
	return strings.Repeat("CASE WHEN true THEN ", n) + e + strings.Repeat(" ELSE null END", n)
}

// ─── patterns ───────────────────────────────────────────────────────────────

type patMode uint8

const (
	patMatch patMode = iota
	patCreate
	patMerge
	patComp
)

// path returns one path pattern in mode m, binding its named variables.
// needRel forces at least one relationship with a variable.
func (g *gen) path(m patMode, needRel bool) string {
	n := 1 + g.r.IntN(3)
	if m == patMerge || m == patCreate {
		n = 1 + g.r.IntN(2)
	}
	if m == patComp || needRel {
		n = max(n, 2)
	}
	var b strings.Builder
	relNamed := false
	for i := range n {
		if i > 0 {
			wantVar := needRel && !relNamed && i == n-1
			b.WriteString(g.rel(m, wantVar, &relNamed))
		}
		b.WriteString(g.node(m, i == 0, n == 1))
	}
	return b.String()
}

// node returns one node pattern in mode m; first marks the head of the path
// and single a path of this node alone.
func (g *gen) node(m patMode, first, single bool) string {
	nodes := g.vars(kNode)
	if (m == patCreate || m == patMerge) && single {
		// CREATE (n) and MERGE (n) of a bound n are VariableAlreadyBound
		// errors: a bound node joins a CREATE or MERGE only as the endpoint
		// of a relationship.
		nodes = nil
	}
	reuse := len(nodes) > 0 && ((m == patComp && first) || g.fresh >= maxFresh || g.chance(30))
	if reuse {
		v := nodes[g.r.IntN(len(nodes))].name
		if m == patMatch && g.chance(20) {
			return "(" + v + ":" + g.label() + ")"
		}
		return "(" + v + ")"
	}
	if m == patMatch {
		g.fresh++
	}
	var b strings.Builder
	b.WriteByte('(')
	named := map[patMode]int{patMatch: 75, patCreate: 70, patMerge: 80, patComp: 50}[m]
	if g.chance(named) {
		v := g.name("n")
		b.WriteString(v)
		defer g.bind(v, kNode)
	}
	if m == patMatch && len(g.s.Indexes) > 0 && g.chance(25) {
		ix := g.s.Indexes[g.r.IntN(len(g.s.Indexes))]
		if ix.Entity == record.SchemaNodes {
			pk := PropKey{Name: ix.PropKey}
			for _, k := range g.s.PropKeys {
				if k.Name == ix.PropKey {
					pk = k
				}
			}
			b.WriteString(":" + g.tok(ix.Token) + " {" + g.tok(pk.Name) + ": " + g.patValue(pk) + "})")
			return b.String()
		}
	}
	nl := g.r.IntN(3)
	switch m {
	case patCreate:
		nl = 1 + g.r.IntN(2)
	case patMerge:
		nl = 1
	}
	for range nl {
		b.WriteString(":" + g.label())
	}
	props := map[patMode]int{patMatch: 15, patCreate: 60, patMerge: 70, patComp: 10}[m]
	if g.chance(props) {
		b.WriteString(" " + g.mapLit(g.patValue))
	}
	b.WriteByte(')')
	return b.String()
}

// patValue returns a literal or parameter for a pattern property map, of a
// kind the key holds.
func (g *gen) patValue(pk PropKey) string {
	if len(pk.Samples) > 0 && g.chance(40) {
		if l, ok := g.nearLit(pk.Samples[g.r.IntN(len(pk.Samples))]); ok {
			return l
		}
	}
	k := g.litKind(g.keyKind(pk))
	if paramable(k) && g.chance(25) {
		return g.param(k)
	}
	return g.lit(k)
}

func (g *gen) rel(m patMode, wantVar bool, named *bool) string {
	var b strings.Builder
	ntypes, varPct, propPct, rangePct := g.r.IntN(3), 45, 10, 20
	switch m {
	case patCreate:
		ntypes, varPct, propPct, rangePct = 1, 50, 40, 0
	case patMerge:
		ntypes, varPct, propPct, rangePct = 1, 50, 30, 0
	case patComp:
		ntypes, varPct, propPct, rangePct = g.r.IntN(2), 0, 0, 10
	}
	varLen := g.chance(rangePct) && !wantVar
	if (wantVar || g.chance(varPct)) && !varLen {
		v := g.name("r")
		b.WriteString(v)
		*named = true
		defer g.bind(v, kRel)
	}
	for i := range ntypes {
		if i == 0 {
			b.WriteString(":")
		} else {
			b.WriteString("|")
		}
		b.WriteString(g.relType())
	}
	if varLen {
		lo := g.r.IntN(3)
		hi := max(1, lo+g.r.IntN(3))
		hi = min(hi, 3)
		lo = min(lo, hi)
		switch {
		case lo == hi:
			b.WriteString("*" + strconv.Itoa(hi))
		case lo == 1 && g.chance(50):
			b.WriteString("*.." + strconv.Itoa(hi))
		default:
			b.WriteString("*" + strconv.Itoa(lo) + ".." + strconv.Itoa(hi))
		}
	}
	if g.chance(propPct) {
		b.WriteString(" " + g.mapLit(g.patValue))
	}
	inner := b.String()
	dir := g.r.IntN(3)
	if m == patCreate || m == patMerge {
		dir = g.r.IntN(2)
	}
	if inner == "" && g.chance(50) {
		return []string{"-->", "<--", "--"}[dir]
	}
	switch dir {
	case 0:
		return "-[" + inner + "]->"
	case 1:
		return "<-[" + inner + "]-"
	}
	return "-[" + inner + "]-"
}

// ─── clauses ────────────────────────────────────────────────────────────────

func (g *gen) where() string {
	if g.chance(50) {
		return " WHERE " + g.expr(kBool, g.depth())
	}
	return ""
}

// match returns a MATCH or OPTIONAL MATCH clause without its WHERE, which
// the caller appends once the clause's variables are bound.
func (g *gen) match(optional bool) string {
	var b strings.Builder
	if optional {
		b.WriteString("OPTIONAL ")
	}
	b.WriteString("MATCH ")
	if g.rich() && g.chance(8) {
		if sp, ok := g.shortest(); ok {
			b.WriteString(sp)
			return b.String()
		}
	}
	n := 1
	if g.chance(25) {
		n = 2
	}
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		var p string
		if g.rich() && g.chance(12) {
			p = g.name("p")
			b.WriteString(p + " = ")
		}
		b.WriteString(g.path(patMatch, false))
		if p != "" {
			// A path variable is bound after its own pattern, which may not
			// refer to it.
			g.bind(p, kPath)
		}
	}
	return b.String()
}

// shortest returns a named shortestPath or allShortestPaths pattern between
// two distinct bound nodes.
func (g *gen) shortest() (string, bool) {
	nodes := g.vars(kNode)
	if len(nodes) < 2 {
		return "", false
	}
	i := g.r.IntN(len(nodes))
	j := (i + 1 + g.r.IntN(len(nodes)-1)) % len(nodes)
	fn := []string{"shortestPath", "allShortestPaths"}[g.r.IntN(2)]
	types := ""
	if g.chance(60) {
		types = ":" + g.relType()
	}
	hops := "*.." + strconv.Itoa(1+g.r.IntN(3))
	arrow := []string{"-[" + types + hops + "]->", "-[" + types + hops + "]-"}[g.r.IntN(2)]
	// The path variable is always a plain name: GoGraph's parser rejects an
	// escaped one in front of shortestPath (rmp #3668 FINDING), and the
	// Adversarial profile would otherwise fail to parse on that alone.
	p := "sp" + strconv.Itoa(g.nName)
	g.nName++
	g.bind(p, kPath)
	return p + " = " + fn + "((" + nodes[i].name + ")" + arrow + "(" + nodes[j].name + "))", true
}

func (g *gen) unwind() string {
	v := g.name("v")
	ek := g.scalarKind()
	var src string
	switch g.r.IntN(4) {
	case 0:
		src = g.call("range", g.smallInt(2), g.smallInt(3))
		ek = kInt
	case 1:
		src = g.param(kList)
		ek = kAny
	default:
		src = g.listOf(ek, 1)
	}
	g.bind(v, ek)
	return "UNWIND " + src + " AS " + v
}

// procs are the db.* procedures GoGraph registers (cypher/procs builtin_db.go)
// with the YIELD columns the generator reads.
var procs = []struct {
	name string
	cols []string
}{
	{"db.labels", []string{"label"}},
	{"db.relationshipTypes", []string{"relationshipType"}},
	{"db.propertyKeys", []string{"propertyKey"}},
	{"db.indexes", []string{"name", "type"}},
	{"db.constraints", []string{"name", "type", "label", "property"}},
}

func (g *gen) callYield() string {
	pr := procs[g.r.IntN(len(procs))]
	var items []string
	for _, c := range pr.cols {
		if len(items) > 0 && g.chance(50) {
			continue
		}
		v := g.name("v")
		items = append(items, c+" AS "+v)
		g.bind(v, kString)
	}
	s := "CALL " + pr.name + "() YIELD " + strings.Join(items, ", ")
	if g.chance(15) {
		s += " WHERE " + g.expr(kBool, 1)
	}
	return s
}

// projItem is one item of a projection.
type projItem struct {
	text  string // the item as written
	alias string // the column name ORDER BY refers to
	k     kind
}

type projOpts struct {
	aliases []string // fixed column names (UNION parts); nil generates them
	agg     bool     // project one or two aggregates
	order   bool     // may add ORDER BY, SKIP and LIMIT
	with    bool     // a WITH: plain variables may pass through unaliased
}

// projection returns the body of a RETURN or WITH and the columns it binds.
func (g *gen) projection(o projOpts) (string, []projItem) {
	var items []projItem
	distinctPct, orderPct := 20, 60
	if g.rich() {
		distinctPct, orderPct = 15, 35
	}
	distinct := g.chance(distinctPct)
	add := func(text string, k kind) {
		var alias string
		if o.aliases != nil {
			alias = o.aliases[len(items)]
		} else {
			alias = g.name("c")
		}
		items = append(items, projItem{text + " AS " + alias, alias, k})
	}
	nItems := 1 + g.r.IntN(3)
	if o.aliases != nil {
		nItems = len(o.aliases)
	}
	nAgg := 0
	if o.agg {
		nAgg = min(nItems, 1+g.r.IntN(2))
	}
	for len(items) < nItems-nAgg {
		if o.aliases == nil {
			if b, ok := g.anyVar(); ok && (o.with || g.chance(40)) && g.chance(50) && !hasAlias(items, b.name) {
				items = append(items, projItem{b.name, b.name, b.k})
				continue
			}
		}
		k := []kind{kAny, kInt, kString, kBool, kFloat, kList}[g.r.IntN(6)]
		e := g.expr(k, g.depth())
		if g.adv() && g.chance(15) {
			e = g.deep(e)
		}
		add(e, k)
	}
	if !g.rich() && o.aliases == nil {
		// Fragment: id() of every entity a column carries joins the
		// projection, so the ORDER BY over every column is total.
		for _, it := range items {
			if it.k == kNode || it.k == kRel {
				add(g.call("id", it.text), kInt)
			}
		}
	}
	for range nAgg {
		add(g.aggregate(), kAny)
	}
	texts := make([]string, len(items))
	for i, it := range items {
		texts[i] = it.text
	}
	var b strings.Builder
	if distinct {
		b.WriteString("DISTINCT ")
	}
	b.WriteString(strings.Join(texts, ", "))
	if o.order && g.chance(orderPct) {
		var keys []string
		for _, i := range g.r.Perm(len(items)) {
			if !items[i].k.orderable() {
				continue
			}
			key := items[i].alias
			switch g.r.IntN(3) {
			case 0:
				key += " DESC"
			case 1:
				key += " ASC"
			}
			keys = append(keys, key)
		}
		if len(keys) > 0 {
			b.WriteString(" ORDER BY " + strings.Join(keys, ", "))
			if g.chance(30) {
				b.WriteString(" SKIP " + g.count())
			}
			if g.chance(40) {
				b.WriteString(" LIMIT " + g.count())
			}
		}
	}
	return b.String(), items
}

func hasAlias(items []projItem, name string) bool {
	for _, it := range items {
		if it.alias == name {
			return true
		}
	}
	return false
}

// anyVar returns any variable in scope.
func (g *gen) anyVar() (binding, bool) {
	if len(g.scope) == 0 {
		return binding{}, false
	}
	return g.scope[g.r.IntN(len(g.scope))], true
}

// count returns a SKIP or LIMIT operand: a small literal or an integer
// parameter in [0, 5].
func (g *gen) count() string {
	if g.chance(25) {
		name := "p" + strconv.Itoa(g.nParam)
		g.nParam++
		g.params[name] = int64(g.r.IntN(6))
		return "$" + name
	}
	return g.smallInt(5)
}

var fragmentAggs = []string{"count", "sum", "min", "max", "avg", "collect"}

func (g *gen) aggregate() string {
	if g.chance(15) {
		return "count(*)"
	}
	aggs := fragmentAggs
	if g.rich() {
		aggs = append(aggs[:len(aggs):len(aggs)], "stDev", "stDevP", "percentileCont", "percentileDisc")
	}
	fn := aggs[g.r.IntN(len(aggs))]
	argKind := kAny
	switch fn {
	case "sum", "avg", "stDev", "stDevP", "percentileCont", "percentileDisc":
		argKind = []kind{kInt, kFloat}[g.r.IntN(2)]
	}
	arg := g.expr(argKind, g.depth()-1)
	if g.rich() && g.chance(15) {
		arg = "DISTINCT " + arg
	}
	if fn == "percentileCont" || fn == "percentileDisc" {
		return fn + "(" + arg + ", " + floatLit(float64(g.r.IntN(11))/10) + ")"
	}
	return fn + "(" + arg + ")"
}

func (g *gen) ret(o projOpts) string {
	if g.rich() && o.aliases == nil && len(g.scope) > 0 && g.chance(5) {
		return "RETURN *"
	}
	body, _ := g.projection(o)
	return "RETURN " + body
}

func (g *gen) with() string {
	if len(g.scope) == 0 {
		v := g.name("v")
		k := g.scalarKind()
		e := g.lit(k)
		g.bind(v, k)
		return "WITH " + e + " AS " + v
	}
	body, items := g.projection(projOpts{agg: g.chance(20), order: true, with: true})
	g.scope = g.scope[:0]
	for _, it := range items {
		g.bind(it.alias, it.k)
	}
	return "WITH " + body + g.where()
}

// ─── updating clauses ───────────────────────────────────────────────────────

func (g *gen) create() string {
	s := "CREATE " + g.path(patCreate, false)
	if g.rich() && g.chance(25) {
		s += ", " + g.path(patCreate, false)
	}
	return s
}

func (g *gen) merge() string {
	s := "MERGE " + g.path(patMerge, false)
	if g.rich() {
		if g.chance(30) {
			if it, ok := g.setItem(); ok {
				s += " ON CREATE SET " + it
			}
		}
		if g.chance(30) {
			if it, ok := g.setItem(); ok {
				s += " ON MATCH SET " + it
			}
		}
	}
	return s
}

func (g *gen) setItem() (string, bool) {
	e, ok := g.entityVar()
	if !ok {
		return "", false
	}
	switch {
	case e.k == kNode && g.chance(25):
		return e.name + ":" + g.label(), true
	case g.rich() && g.chance(15):
		op := []string{" += ", " = "}[g.r.IntN(2)]
		return e.name + op + g.mapLit(func(pk PropKey) string { return g.expr(g.keyKind(pk), 1) }), true
	}
	pk := g.propKey()
	k := g.keyKind(pk)
	var v string
	if g.rich() {
		v = g.expr(g.litKind(k), g.depth()-1)
	} else {
		v = g.patValue(pk)
	}
	return e.name + "." + g.tok(pk.Name) + " = " + v, true
}

func (g *gen) set() (string, bool) {
	var items []string
	for range 1 + g.r.IntN(2) {
		it, ok := g.setItem()
		if !ok {
			return "", false
		}
		items = append(items, it)
	}
	return "SET " + strings.Join(items, ", "), true
}

func (g *gen) remove() (string, bool) {
	e, ok := g.entityVar()
	if !ok {
		return "", false
	}
	if e.k == kNode && g.chance(40) {
		return "REMOVE " + e.name + ":" + g.label(), true
	}
	return "REMOVE " + e.name + "." + g.tok(g.propKey().Name), true
}

func (g *gen) del(detach bool) (string, bool) {
	k := kRel
	if detach || (g.rich() && g.chance(30)) {
		k = kNode
	}
	b, ok := g.pickVar(k)
	if !ok {
		return "", false
	}
	g.unbind(b.name)
	if detach {
		return "DETACH DELETE " + b.name, true
	}
	return "DELETE " + b.name, true
}

// updating returns one updating clause on the current scope, a CREATE when
// the scope holds no variable the chosen clause needs.
func (g *gen) updating() string {
	var (
		s  string
		ok bool
	)
	switch g.r.IntN(6) {
	case 0:
		s, ok = g.set()
	case 1:
		s, ok = g.remove()
	case 2:
		s, ok = g.del(false)
	case 3:
		s, ok = g.del(true)
	case 4:
		s, ok = g.merge(), true
	}
	if !ok {
		s = g.create()
	}
	return s
}

// ─── statements ─────────────────────────────────────────────────────────────

func (g *gen) fragment() string {
	switch w := g.r.IntN(100); {
	case w < 45:
		return g.match(false) + g.where() + " " + g.ret(projOpts{order: true})
	case w < 65:
		return g.match(false) + g.where() + " " + g.ret(projOpts{agg: true, order: true})
	case w < 75:
		s := g.create()
		if g.chance(30) {
			s += " " + g.ret(projOpts{})
		}
		return s
	case w < 80:
		s := g.merge()
		if g.chance(30) {
			s += " " + g.ret(projOpts{})
		}
		return s
	}
	needRel := g.chance(25)
	m := "MATCH " + g.path(patMatch, needRel) + g.where()
	var (
		u  string
		ok bool
	)
	switch {
	case needRel:
		u, ok = g.del(false)
	case g.chance(45):
		u, ok = g.set()
	case g.chance(55):
		u, ok = g.remove()
	default:
		u, ok = g.del(true)
	}
	if !ok {
		// The pattern bound no entity variable the clause needs: read it
		// instead, keeping the parameters it references.
		return m + " " + g.ret(projOpts{order: true})
	}
	s := m + " " + u
	if strings.HasPrefix(u, "SET") || strings.HasPrefix(u, "REMOVE") {
		if g.chance(30) {
			s += " " + g.ret(projOpts{})
		}
	}
	return s
}

func (g *gen) full() string {
	switch w := g.r.IntN(100); {
	case w < 6:
		pr := procs[g.r.IntN(len(procs))]
		if g.chance(30) {
			return "CALL " + pr.name
		}
		return "CALL " + pr.name + "()"
	case w < 18:
		parts := 2 + g.r.IntN(2)
		aliases := make([]string, 1+g.r.IntN(2))
		for i := range aliases {
			aliases[i] = g.name("c")
		}
		op := " UNION "
		if g.chance(50) {
			op = " UNION ALL "
		}
		qs := make([]string, parts)
		for i := range qs {
			g.scope, g.fresh = nil, 0
			qs[i] = g.single(false, aliases)
		}
		return strings.Join(qs, op)
	}
	return g.single(true, nil)
}

// single returns one single-part or multi-part query: one to three reading
// clauses, optionally updating clauses, and a RETURN unless an updating
// clause ends it.
func (g *gen) single(update bool, aliases []string) string {
	var parts []string
	for i := range 1 + g.r.IntN(3) {
		parts = append(parts, g.reading(i == 0))
	}
	wrote := false
	if update && g.chance(30) {
		parts = append(parts, g.updating())
		if g.chance(20) {
			parts = append(parts, g.updating())
		}
		wrote = true
	}
	if !wrote || g.chance(40) {
		parts = append(parts, g.ret(projOpts{aliases: aliases, agg: g.chance(20), order: aliases == nil}))
	}
	return strings.Join(parts, " ")
}

func (g *gen) reading(first bool) string {
	w := g.r.IntN(100)
	if first {
		switch {
		case w < 60:
			return g.match(false) + g.where()
		case w < 75:
			return g.unwind()
		case w < 85:
			return g.callYield()
		case w < 90:
			return g.match(true) + g.where()
		}
		return g.with()
	}
	switch {
	case w < 30:
		return g.match(false) + g.where()
	case w < 50:
		return g.match(true) + g.where()
	case w < 65:
		return g.unwind()
	case w < 90:
		return g.with()
	}
	return g.callYield()
}
