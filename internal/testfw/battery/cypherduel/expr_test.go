package cypherduel_test

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
)

// kinds of values, the types of the generator.
const (
	kInt      = 'i'
	kBool     = 'b'
	kString   = 's'
	kDate     = 'd'
	kList     = 'l' // a list of integers
	kBag      = 'g' // a list of integers without a defined order
	kFloat    = 'f'
	kNode     = 'n'
	kRel      = 'r'
	kPath     = 'p'
	kShortest = 'q' // the path of a shortestPath, of which only the length is defined
	kNodes    = 'N' // a list of nodes without a defined order
)

// expression is a drawn expression: its text, and its meaning.
type expression struct {
	s     string
	k     byte
	reads bool // holds a pattern or a subquery
	gone  bool // the value is an entity that the statement may have deleted
	f     func(*run, row) any
}

// symbol is a variable in scope. gone says that the statement may have deleted what it holds.
type symbol struct {
	name string
	k    byte
	gone bool
}

type scope []symbol

// of returns the variables of the given kinds, those that may be deleted only with gone.
func (s scope) of(kinds string, gone bool) []symbol {
	var out []symbol
	for _, x := range s {
		if strings.IndexByte(kinds, x.k) >= 0 && (gone || !x.gone) {
			out = append(out, x)
		}
	}
	return out
}

func (s scope) with(xs ...symbol) scope { return append(slices.Clone(s), xs...) }

// run is one evaluation of a statement by the reference.
type run struct {
	g      *graph
	mode   int // the order of rows: 0 as found, 1 reversed, others shuffled
	rnd    *rand.Rand
	steps  int
	limit  int
	params row
}

// undecided is the panic that drops a statement the reference does not judge.
type undecided struct{ why string }

func drop(why string) { panic(undecided{why}) }

func (t *run) step() {
	t.steps++
	if t.steps > t.limit {
		drop("too many steps")
	}
}

func reorder[T any](t *run, xs []T) {
	switch t.mode {
	case 0:
	case 1:
		slices.Reverse(xs)
	default:
		t.rnd.Shuffle(len(xs), func(i, j int) { xs[i], xs[j] = xs[j], xs[i] })
	}
}

func with(w row, k string, v any) row {
	c := make(row, len(w)+1)
	for a, b := range w {
		c[a] = b
	}
	c[k] = v
	return c
}

// gen draws statements from a tape of choices. The least choice is always the simplest, and
// a tape that has ended gives it, so that cutting the tape makes a statement smaller
// ([duel.shrink]).
type gen struct {
	r     *rand.Rand // nil: the tape ends
	tape  []int
	pos   int
	names int
	wide  bool
	bulk  bool // a wide graph with long strings, which statements also write
	where bool // in a WHERE, where a pattern may stand as a predicate
	scans int  // the patterns so far that begin at an unbound node
	// deletes makes every second write a DELETE.
	deletes bool
	forms   bool // the statement brings one node in several forms to a grouping ([gen.overForms])
}

func (g *gen) draw(n int) int {
	if g.pos == len(g.tape) {
		if g.r == nil {
			return 0
		}
		g.tape = append(g.tape, g.r.IntN(1<<16))
	}
	g.pos++
	return g.tape[g.pos-1] % n
}

func (g *gen) chance(percent int) bool { return g.draw(100) >= 100-percent }

func (g *gen) name(k string) string {
	g.names++
	return k + strconv.Itoa(g.names)
}

func pick[T any](g *gen, xs ...T) T { return xs[g.draw(len(xs))] }

// choose prefers the youngest variable, so that what a clause binds is used by the next.
func (g *gen) choose(xs []symbol) symbol {
	if g.chance(50) {
		return xs[len(xs)-1]
	}
	return pick(g, xs...)
}

// keysOf are the properties of a kind; i, which tells entities apart, is never written.
func keysOf(k byte, node bool) []string {
	switch k {
	case kString:
		return []string{"s"}
	case kDate:
		return []string{"d"}
	case kList:
		return []string{"l"}
	}
	if node {
		return []string{"v", "v", "w", "i", uniqueKey}
	}
	return []string{"v", "v", "w", "i"}
}

func property(v any, k string) any {
	switch x := v.(type) {
	case *node:
		if x.gone {
			drop("a property of a deleted entity") // an error of the engine, if it is read at all
		}
		return x.props[k]
	case *rel:
		if x.gone {
			drop("a property of a deleted entity")
		}
		return x.props[k]
	}
	return nil
}

func constant(k byte, v any) expression {
	return expression{s: literal(v), k: k, f: func(*run, row) any { return v }}
}

func variable(x symbol) expression {
	return expression{s: x.name, k: x.k, gone: x.gone, f: func(_ *run, w row) any { return w[x.name] }}
}

// apply is a function of its arguments that is null when one of them is.
func apply(k byte, text string, f func(vs []any) any, args ...expression) expression {
	ss := make([]any, len(args))
	reads := false
	for i, a := range args {
		ss[i] = a.s
		reads = reads || a.reads
	}
	return expression{s: fmt.Sprintf(text, ss...), k: k, reads: reads, f: func(t *run, w row) any {
		vs := make([]any, len(args))
		for i, a := range args {
			if vs[i] = a.f(t, w); vs[i] == nil {
				return nil
			}
		}
		return f(vs)
	}}
}

// atom draws a variable or a property of kind k, or false when the scope has none.
func (g *gen) atom(k byte, sc scope) (expression, bool) {
	vars, entities := sc.of(string(k), false), sc.of("nr", false)
	if len(entities) > 0 && (len(vars) == 0 || g.chance(60)) {
		x := g.choose(entities)
		p := pick(g, keysOf(k, x.k == kNode)...)
		return expression{s: x.name + "." + p, k: k, f: func(_ *run, w row) any { return property(w[x.name], p) }}, true
	}
	if len(vars) > 0 {
		return variable(g.choose(vars)), true
	}
	return expression{}, false
}

// scalar draws an expression of kind k: an integer, a Boolean, a string or a date.
func (g *gen) scalar(k byte, sc scope, d int) expression {
	switch k {
	case kBool:
		return g.boolean(sc, d)
	case kString:
		return g.str(sc, d)
	case kDate:
		return g.date(sc, d)
	}
	return g.integer(sc, d)
}

func (g *gen) anyScalar(sc scope, d int) expression {
	return g.scalar(pick[byte](g, kInt, kInt, kInt, kInt, kString, kDate), sc, d)
}

func (g *gen) null(k byte) (expression, bool) {
	return constant(k, nil), g.chance(6)
}

func (g *gen) cases(k byte, sc scope, d int) expression {
	q, a, b := g.boolean(sc, d-1), g.scalar(k, sc, d-1), g.scalar(k, sc, d-1)
	return expression{s: "CASE WHEN " + q.s + " THEN " + a.s + " ELSE " + b.s + " END", k: k, reads: a.reads || b.reads || q.reads, f: func(t *run, w row) any {
		if q.f(t, w) == true {
			return a.f(t, w)
		}
		return b.f(t, w)
	}}
}

func (g *gen) coalesce(k byte, sc scope, d int) expression {
	a, b := g.scalar(k, sc, d-1), g.scalar(k, sc, d-1)
	return expression{s: "coalesce(" + a.s + ", " + b.s + ")", k: k, reads: a.reads || b.reads, f: func(t *run, w row) any {
		if x := a.f(t, w); x != nil {
			return x
		}
		return b.f(t, w)
	}}
}

func (g *gen) str(sc scope, d int) expression {
	if e, ok := g.null(kString); ok {
		return e
	}
	c := g.draw(12)
	if e, ok := g.atom(kString, sc); ok && c >= 3 && c < 9 {
		return e
	}
	switch {
	case d <= 0 || c < 9:
		return constant(kString, pick(g, "a", "b", "ab", ""))
	case c < 10:
		return apply(kString, "(%s + %s)", func(vs []any) any { return vs[0].(string) + vs[1].(string) }, g.str(sc, d-1), g.str(sc, d-1))
	case c < 11:
		return apply(kString, "toString(%s)", func(vs []any) any { return fmt.Sprint(vs[0]) }, g.integer(sc, d-1))
	}
	return g.cases(kString, sc, d)
}

func (g *gen) date(sc scope, d int) expression {
	if e, ok := g.null(kDate); ok {
		return e
	}
	c := g.draw(12)
	if e, ok := g.atom(kDate, sc); ok && c >= 3 && c < 10 {
		return e
	}
	if d <= 0 || c < 10 {
		return constant(kDate, date(g.draw(4)))
	}
	n := g.draw(4)
	return apply(kDate, "(%s + duration({days: "+strconv.Itoa(n)+"}))", func(vs []any) any { return vs[0].(date) + date(n) }, g.date(sc, d-1))
}

func (g *gen) integer(sc scope, d int) expression {
	if e, ok := g.null(kInt); ok {
		return e
	}
	c := g.draw(24)
	if e, ok := g.atom(kInt, sc); ok && c >= 3 && c < 12 {
		return e
	}
	if xs := sc.of("pq", true); len(xs) > 0 && c == 12 {
		x := g.choose(xs)
		return expression{s: "length(" + x.name + ")", k: kInt, f: func(_ *run, w row) any {
			if p, ok := w[x.name].(path); ok {
				return int64(len(p.rs))
			}
			return nil
		}}
	}
	if d <= 0 || c < 13 {
		if c == 1 {
			return expression{s: "$p", k: kInt, f: func(t *run, _ row) any { return t.params["p"] }}
		}
		return constant(kInt, int64(g.draw(4)))
	}
	switch {
	case c < 15:
		op := pick(g, "+", "-")
		return apply(kInt, "(%s "+op+" %s)", func(vs []any) any {
			a, b := vs[0].(int64), vs[1].(int64)
			if op == "+" {
				return a + b
			}
			return a - b
		}, g.integer(sc, d-1), g.integer(sc, d-1))
	case c < 16:
		return g.cases(kInt, sc, d)
	case c < 17:
		return g.coalesce(kInt, sc, d)
	case c < 18:
		return apply(kInt, "size(%s)", func(vs []any) any { l, _ := elements(vs[0]); return int64(len(l)) }, g.list(sc, d-1))
	case c < 19:
		return apply(kInt, "duration.inDays(%s, %s).days", func(vs []any) any { return int64(vs[1].(date) - vs[0].(date)) }, g.date(sc, d-1), g.date(sc, d-1))
	case c < 20:
		return apply(kInt, "size(%s)", func(vs []any) any { return int64(len(vs[0].(string))) }, g.str(sc, d-1))
	}
	return g.subquery(sc, d-1, "COUNT")
}

func elements(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case bag:
		return x, true
	}
	return nil, false
}

// plainList draws a list of integers without a null, which a property can hold.
func (g *gen) plainList() expression {
	a, n := g.draw(3), g.draw(4)
	l := make([]any, 0, n)
	for i := range n {
		l = append(l, int64(a+i))
	}
	return expression{s: fmt.Sprintf("range(%d, %d)", a, a+n-1), k: kList, f: func(*run, row) any { return l }}
}

// list draws a list or a bag of integers.
func (g *gen) list(sc scope, d int) expression {
	c := g.draw(16)
	if bags := sc.of("g", false); len(bags) > 0 && c == 3 {
		return variable(g.choose(bags))
	}
	if e, ok := g.atom(kList, sc); ok && c >= 3 && c < 6 {
		return e
	}
	if xs := sc.of("p", false); len(xs) > 0 && c == 6 {
		return g.elementsOf(g.choose(xs))
	}
	if xs := sc.of("N", false); len(xs) > 0 && c == 7 {
		x, z, p := g.choose(xs), g.name("z"), pick(g, "v", "i")
		return expression{s: "[" + z + " IN " + x.name + " | " + z + "." + p + "]", k: kBag, f: func(_ *run, w row) any {
			l, ok := elements(w[x.name])
			if !ok {
				return nil
			}
			out := bag{}
			for _, n := range l {
				out = append(out, property(n, p))
			}
			return out
		}}
	}
	if d <= 0 || c < 8 {
		if c == 2 {
			return g.plainList()
		}
		es := make([]expression, g.draw(4))
		ss := make([]string, len(es))
		for i := range es {
			es[i] = g.integer(sc, 0)
			ss[i] = es[i].s
		}
		return expression{s: "[" + strings.Join(ss, ", ") + "]", k: kList, f: func(t *run, w row) any {
			out := make([]any, len(es))
			for i, e := range es {
				out[i] = e.f(t, w)
			}
			return out
		}}
	}
	switch {
	case c < 10:
		a := g.list(sc, d-1)
		if a.k != kList {
			return a
		}
		lo, hi := g.draw(4)-1, g.draw(5)-1
		return apply(kList, fmt.Sprintf("%%s[%d..%d]", lo, hi), func(vs []any) any {
			l, _ := elements(vs[0])
			at := func(i int) int {
				if i < 0 {
					i += len(l)
				}
				return max(0, min(i, len(l)))
			}
			if at(lo) >= at(hi) {
				return []any{}
			}
			return slices.Clone(l[at(lo):at(hi)])
		}, a)
	case c < 12:
		return g.comprehension(sc, d)
	case c < 14:
		return g.subquery(sc, d-1, "COLLECT")
	}
	return g.patternComprehension(sc, d)
}

func (g *gen) elementsOf(x symbol) expression {
	z, fn := g.name("z"), pick(g, "nodes", "relationships")
	return expression{s: "[" + z + " IN " + fn + "(" + x.name + ") | " + z + ".i]", k: kList, f: func(_ *run, w row) any {
		p, ok := w[x.name].(path)
		if !ok {
			return nil
		}
		out := []any{}
		if fn == "nodes" {
			for _, n := range p.ns {
				out = append(out, property(n, "i"))
			}
			return out
		}
		for _, r := range p.rs {
			out = append(out, property(r, "i"))
		}
		return out
	}}
}

func (g *gen) comprehension(sc scope, d int) expression {
	src, x := g.list(sc, d-1), symbol{name: g.name("x"), k: kInt}
	q, e := g.boolean(sc.with(x), d-1), g.integer(sc.with(x), d-1)
	return expression{s: "[" + x.name + " IN " + src.s + " WHERE " + q.s + " | " + e.s + "]", k: src.k, reads: src.reads || q.reads || e.reads, f: func(t *run, w row) any {
		v := src.f(t, w)
		l, ok := elements(v)
		if !ok {
			return nil
		}
		out := []any{}
		for _, el := range l {
			if in := with(w, x.name, el); q.f(t, in) == true {
				out = append(out, e.f(t, in))
			}
		}
		if _, unordered := v.(bag); unordered {
			return bag(out)
		}
		return out
	}}
}

func (g *gen) patternComprehension(sc scope, d int) expression {
	xs := sc.of("n", true)
	if len(xs) == 0 {
		return g.list(sc, 0)
	}
	x := g.choose(xs)
	pp, in := g.pattern(sc, sc, patternOptions{start: &x, hops: 1 + g.draw(2), name: g.chance(20)})
	e, q := g.integer(in, d-1), g.boolean(in, d-1)
	return expression{s: "[" + pp.s + " WHERE " + q.s + " | " + e.s + "]", k: kBag, reads: true, f: func(t *run, w row) any {
		if w[x.name] == nil {
			drop("a pattern comprehension over null")
		}
		out := make(bag, 0, 4)
		for _, m := range match(t, w, []*pattern{pp}, &q) {
			out = append(out, e.f(t, m))
		}
		reorder(t, out)
		return out
	}}
}

// and is the conjunction of two three-valued truths, or their disjunction.
func and(a, b any, conjunction bool) any {
	if a == !conjunction || b == !conjunction {
		return !conjunction
	}
	if a == nil || b == nil {
		return nil
	}
	return conjunction
}

func not(v any) any {
	if b, ok := v.(bool); ok {
		return !b
	}
	return nil
}

// compare orders two values of one kind that are not null.
func compare(a, b any) int {
	switch x := a.(type) {
	case int64:
		return cmp.Compare(x, b.(int64))
	case date:
		return cmp.Compare(x, b.(date))
	case string:
		return cmp.Compare(x, b.(string))
	case bool:
		if a == b {
			return 0
		}
		if x {
			return 1
		}
		return -1
	}
	panic(fmt.Sprintf("cypherduel: no order for %T", a))
}

func (g *gen) comparison(sc scope, d int) expression {
	k := pick[byte](g, kInt, kInt, kInt, kInt, kString, kDate)
	ops := []string{"=", "<>", "<", ">", "<=", ">="}
	if k == kString {
		ops = append(ops, "STARTS WITH", "CONTAINS")
	}
	op := pick(g, ops...)
	return apply(kBool, "(%s "+op+" %s)", func(vs []any) any {
		switch op {
		case "STARTS WITH":
			return strings.HasPrefix(vs[0].(string), vs[1].(string))
		case "CONTAINS":
			return strings.Contains(vs[0].(string), vs[1].(string))
		}
		c := compare(vs[0], vs[1])
		switch op {
		case "=":
			return c == 0
		case "<>":
			return c != 0
		case "<":
			return c < 0
		case ">":
			return c > 0
		case "<=":
			return c <= 0
		}
		return c >= 0
	}, g.scalar(k, sc, d-1), g.scalar(k, sc, d-1))
}

func (p path) nodes() []any {
	out := make([]any, len(p.ns))
	for i, n := range p.ns {
		out[i] = n
	}
	return out
}

// entity draws an expression of kind k, a node or a relationship, that is no plain variable: the
// engine holds an entity in several forms, and these bring them together.
func (g *gen) entity(k byte, sc scope, d int) (expression, bool) {
	xs, ps := sc.of(string(k), true), sc.of("p", true)
	if k == kNode && len(ps) > 0 && g.chance(30) {
		p := g.choose(ps)
		return expression{s: "nodes(" + p.name + ")[0]", k: k, gone: p.gone, f: func(_ *run, w row) any {
			if v, ok := w[p.name].(path); ok {
				return v.ns[0]
			}
			return nil
		}}, true
	}
	if rs := sc.of("r", true); k == kNode && len(rs) > 0 && g.chance(30) {
		r, end := g.choose(rs), g.chance(50)
		fn := "startNode("
		if end {
			fn = "endNode("
		}
		return expression{s: fn + r.name + ")", k: k, gone: r.gone, f: func(_ *run, w row) any {
			v, ok := w[r.name].(*rel)
			switch {
			case !ok:
				return nil
			case end:
				return v.b
			}
			return v.a
		}}, true
	}
	if len(xs) == 0 {
		return expression{}, false
	}
	a, b := g.choose(xs), pick(g, xs...)
	first := func(_ *run, w row) any { return w[a.name] }
	switch g.draw(6) {
	case 0:
		return expression{s: "head([" + a.name + "])", k: k, gone: a.gone, f: first}, true
	case 1:
		return expression{s: "{k: " + a.name + "}.k", k: k, gone: a.gone, f: first}, true
	case 2:
		return expression{s: "[" + b.name + ", " + a.name + "][1]", k: k, gone: a.gone, f: first}, true
	case 3:
		q := g.boolean(sc, d-1)
		return expression{s: "CASE WHEN " + q.s + " THEN " + a.name + " ELSE " + b.name + " END", k: k, reads: q.reads, gone: a.gone || b.gone, f: func(t *run, w row) any {
			if q.f(t, w) == true {
				return w[a.name]
			}
			return w[b.name]
		}}, true
	}
	return expression{s: "coalesce(" + a.name + ", " + b.name + ")", k: k, gone: a.gone || b.gone, f: func(_ *run, w row) any {
		if w[a.name] != nil {
			return w[a.name]
		}
		return w[b.name]
	}}, true
}

// identity draws a comparison of two entities, which a deleted one answers too.
func (g *gen) identity(sc scope) (expression, bool) {
	ns, rs := sc.of("n", true), sc.of("r", true)
	switch lists := sc.of("Np", true); {
	case len(ns) > 0 && len(lists) > 0 && g.chance(30):
		x, l := g.choose(ns), g.choose(lists)
		text := "(" + x.name + " IN " + l.name + ")"
		if l.k == kPath {
			text = "(" + x.name + " IN nodes(" + l.name + "))"
		}
		return expression{s: text, k: kBool, f: func(_ *run, w row) any {
			es, ok := elements(w[l.name])
			if p, isPath := w[l.name].(path); isPath {
				es, ok = p.nodes(), true
			}
			if !ok {
				return nil
			}
			return isIn(w[x.name], es)
		}}, true
	case len(ns) > 1 && g.chance(10):
		return apply(kBool, "([%s] = [%s])", func(vs []any) any { return vs[0] == vs[1] }, variable(g.choose(ns)), variable(pick(g, ns...))), true
	case len(ns) > 1 && g.chance(20):
		x, y, z := g.choose(ns).name, pick(g, ns...).name, pick(g, ns...).name
		return expression{s: "(" + x + " IN [" + y + ", " + z + "])", k: kBool, f: func(_ *run, w row) any { return isIn(w[x], []any{w[y], w[z]}) }}, true
	case len(ns) > 1 && (len(rs) < 2 || g.chance(60)):
		x, y := g.choose(ns), pick(g, ns...)
		return apply(kBool, pick(g, "(%s = %s)", "(id(%s) = id(%s))", "(NOT %s <> %s)"), func(vs []any) any { return vs[0] == vs[1] }, variable(x), variable(y)), true
	case len(rs) > 1:
		return apply(kBool, "(%s = %s)", func(vs []any) any { return vs[0] == vs[1] }, variable(g.choose(rs)), variable(pick(g, rs...))), true
	case len(rs) > 0 && len(ns) > 0:
		return apply(kBool, "(startNode(%s) = %s)", func(vs []any) any { return any(vs[0].(*rel).a) == vs[1] }, variable(g.choose(rs)), variable(g.choose(ns))), true
	}
	return expression{}, false
}

// afterDelete draws, now and then, a comparison of two entities of which one may be deleted.
func (g *gen) afterDelete(sc scope) (expression, bool) {
	if len(sc.of("n", true)) < 2 || len(sc.of("n", true)) == len(sc.of("n", false)) || !g.chance(20) {
		return expression{}, false
	}
	return g.identity(sc)
}

func (g *gen) boolean(sc scope, d int) expression {
	if e, ok := g.afterDelete(sc); ok {
		return e
	}
	c := g.draw(24)
	if c >= 9 && c < 12 {
		if e, ok := g.identity(sc); ok {
			return e
		}
	}
	if xs := sc.of("n", true); len(xs) > 0 && c == 12 {
		l := pick(g, labels...)
		return apply(kBool, "%s:"+l, func(vs []any) any { n := vs[0].(*node); return !n.gone && n.labels[l] }, variable(g.choose(xs)))
	}
	if c == 13 || c == 14 {
		negated, text := g.chance(60), "(%s IS NULL)"
		if negated {
			text = "(%s IS NOT NULL)"
		}
		var a expression
		if xs := sc.of("nrpqglN", true); len(xs) > 0 && g.chance(50) {
			a = variable(g.choose(xs))
		} else {
			a = g.anyScalar(sc, d-1)
		}
		return expression{s: fmt.Sprintf(text, a.s), k: kBool, reads: a.reads, f: func(t *run, w row) any { return (a.f(t, w) == nil) != negated }}
	}
	if d <= 0 || c < 13 {
		return g.comparison(sc, d)
	}
	switch {
	case c < 17:
		a, b, op := g.boolean(sc, d-1), g.boolean(sc, d-1), pick(g, "AND", "OR")
		return expression{s: "(" + a.s + " " + op + " " + b.s + ")", k: kBool, reads: a.reads || b.reads, f: func(t *run, w row) any {
			return and(a.f(t, w), b.f(t, w), op == "AND")
		}}
	case c < 18:
		a := g.boolean(sc, d-1)
		return expression{s: "(NOT " + a.s + ")", k: kBool, reads: a.reads, f: func(t *run, w row) any { return not(a.f(t, w)) }}
	case c < 19:
		return g.in(sc, d)
	case c < 20:
		return g.quantifier(sc, d)
	case c < 22:
		if e, ok := g.patternPredicate(sc); ok {
			return e
		}
	}
	return g.subquery(sc, d-1, "EXISTS")
}

func (g *gen) in(sc scope, d int) expression {
	a, l := g.integer(sc, d-1), g.list(sc, d-1)
	return expression{s: "(" + a.s + " IN " + l.s + ")", k: kBool, reads: a.reads || l.reads, f: func(t *run, w row) any {
		es, ok := elements(l.f(t, w))
		if !ok {
			return nil
		}
		return isIn(a.f(t, w), es)
	}}
}

// isIn is the operator IN: a null among the elements leaves open what no other decides.
func isIn(x any, es []any) any {
	if len(es) == 0 {
		return false
	}
	null := x == nil
	for _, e := range es {
		switch e {
		case nil:
			null = true
		case x:
			return true
		}
	}
	if null {
		return nil
	}
	return false
}

func (g *gen) quantifier(sc scope, d int) expression {
	fn, l, x := pick(g, "all", "any", "none"), g.list(sc, d-1), symbol{name: g.name("q"), k: kInt}
	q := g.boolean(sc.with(x), d-1)
	return expression{s: fn + "(" + x.name + " IN " + l.s + " WHERE " + q.s + ")", k: kBool, reads: l.reads || q.reads, f: func(t *run, w row) any {
		es, ok := elements(l.f(t, w))
		if !ok {
			return nil
		}
		var r any = fn == "all"
		for _, e := range es {
			r = and(r, q.f(t, with(w, x.name, e)), fn == "all")
		}
		if fn == "none" {
			return not(r)
		}
		return r
	}}
}

func (g *gen) patternPredicate(sc scope) (expression, bool) {
	xs := sc.of("n", true)
	if len(xs) == 0 || !g.where {
		return expression{}, false
	}
	x := g.choose(xs)
	pp, _ := g.pattern(sc, sc, patternOptions{start: &x, hops: 1 + g.draw(2), closed: true})
	return expression{s: "(" + pp.s + ")", k: kBool, reads: true, f: func(t *run, w row) any {
		for _, n := range pp.nodes {
			if n.v != "" && w[n.v] == nil {
				drop("a pattern predicate over null")
			}
		}
		return len(match(t, w, []*pattern{pp}, nil)) > 0
	}}, true
}

// subquery draws EXISTS, COUNT or COLLECT with a pattern or a body of clauses.
func (g *gen) subquery(sc scope, d int, what string) expression {
	k := map[string]byte{"EXISTS": kBool, "COUNT": kInt, "COLLECT": kBag}[what]
	var body clause
	col := ""
	var text string
	if what != "COLLECT" && g.chance(50) {
		scans := g.scans
		body, _ = g.match(sc, max(d, 0), false)
		g.scans = scans
		text = body.s
		if g.chance(50) {
			text = strings.TrimPrefix(text, "MATCH ")
		}
	} else {
		col = g.name("c")
		body, _ = g.body(sc, max(d, 0), []string{col}, kInt)
		text = body.s
	}
	return expression{s: what + " { " + text + " }", k: k, reads: true, f: func(t *run, w row) any {
		rows := body.run(t, []row{w})
		switch what {
		case "EXISTS":
			return len(rows) > 0
		case "COUNT":
			return int64(len(rows))
		}
		out := bag{}
		for _, r := range rows {
			out = append(out, r[col])
		}
		return out
	}}
}
