package cyphertck_test

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// variant is what a rewrite makes of the last statement of a scenario.
type variant struct {
	queries []string // the rows of several statements are taken together
	params  map[string]any
	// back maps the names and parameters the rewrite wrote to the text they stand
	// for, to compare column headers.
	back map[string]string
	// strict: the rows come exactly in the order of the table, ties included.
	strict bool
	// truth marks one more column, last, that keeps a row only when it is true.
	truth bool
	// from and count are the rows a SKIP and LIMIT keep, when sliced.
	sliced      bool
	from, count int
	// indexes are created on the graph, before its data when early.
	indexes []string
	early   bool
	// inTx runs the scenario inside one transaction, which commits or rolls back.
	inTx, commit bool
}

// source is a statement a rewrite starts from.
type source struct {
	r  *rand.Rand
	s  *scenario
	q  string
	cs []clause // nil when the statement has a UNION or a CALL
}

func newSource(r *rand.Rand, s *scenario) *source {
	q := s.last().query
	return &source{r: r, s: s, q: q, cs: clauses(q)}
}

// clauses returns a copy the rewrite may edit.
func (src *source) clauses() []clause {
	out := slices.Clone(src.cs)
	for i := range out {
		out[i].ts = slices.Clone(out[i].ts)
	}
	return out
}

// rewrite builds a variant that must return the rows the scenario expects, or nil when
// the statement has no place for it.
type rewrite struct {
	name  string
	build func(src *source) *variant
}

// rewrites are equivalences of openCypher 9; each holds under the conditions its
// function checks. The first says the battery reads the scenario as the TCK does.
var rewrites = []rewrite{
	{"identity", func(src *source) *variant { v := one(src.q); v.strict = true; return v }},
	{"rename", rename},
	{"reuse-name", reuseName},
	{"bound-relationship", boundRelationship},
	{"property-map", propertyMap},
	{"fixed-lengths", fixedLengths},
	{"reverse", reversePath},
	{"comma-order", commaOrder},
	{"barrier", barrier},
	{"where-barrier", whereBarrier},
	{"where-truth", whereTruth},
	{"null-test", nullTest},
	{"parameters", parameters},
	{"slice", sliceRows},
	{"index", addIndexes},
	{"transaction", inTransaction},
}

func one(q string) *variant { return &variant{queries: []string{q}} }

func onClauses(cs []clause) *variant { return one(write(cs)) }

// choose runs one of the edits; nil when there is none.
func choose(src *source, cs []clause, edits []func()) *variant {
	if len(edits) == 0 {
		return nil
	}
	testfw.Pick(src.r, edits)()
	return onClauses(cs)
}

// taken reports the names a statement uses for anything, so that a fresh one is none.
func (src *source) fresh(base string) string {
	used := map[string]bool{}
	for _, t := range lex(src.q) {
		used[t.name()] = true
	}
	for i := 0; ; i++ {
		if n := base + strconv.Itoa(i); !used[n] {
			return n
		}
	}
}

// hasStar: a * takes every variable, so a new one would show.
func (src *source) hasStar() bool {
	return slices.ContainsFunc(src.cs, func(c clause) bool {
		if c.name != "WITH" && c.name != "RETURN" {
			return false
		}
		p := c.projection()
		return p.star
	})
}

// rename gives every variable another name: a fresh one, that of another variable, or
// that of a property key. Each occurrence of one name takes the same new one and no
// two names meet, so the scopes stay as they were.
func rename(src *source) *variant {
	ts := lex(src.q)
	vars := variables(ts)
	if len(vars) == 0 || slices.ContainsFunc(ts, func(t token) bool { return t.kind == word && t.is("CALL") }) {
		return nil
	}
	pool := slices.Clone(vars)
	for _, t := range ts {
		if t.kind == word && !isKeyword(t.s) && !slices.Contains(pool, t.name()) {
			pool = append(pool, t.name())
		}
	}
	for i := range vars {
		pool = append(pool, src.fresh("v"+strconv.Itoa(i)+"_"))
	}
	src.r.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	to, v := map[string]string{}, &variant{back: map[string]string{}}
	for i, n := range vars {
		to[n], v.back[pool[i]] = pool[i], n
	}
	for i, t := range ts {
		if t.kind == variable {
			ts[i].s = quote(to[t.name()])
		}
	}
	v.queries = []string{join(ts)}
	return v
}

// reuseName gives a variable that a WITH drops another life: its name goes to a
// variable that the WITH, or a clause after it, introduces.
func reuseName(src *source) *variant {
	cs := src.clauses()
	seen := map[string]bool{} // the names of the clauses so far
	var edits []func()
	back := map[string]string{}
	for k, c := range cs {
		if c.name != "WITH" {
			for _, n := range variables(c.ts) {
				seen[n] = true
			}
			continue
		}
		p := c.projection()
		later := map[string]bool{}
		for _, d := range cs[k+1:] {
			for _, n := range variables(d.ts) {
				later[n] = true
			}
		}
		if p.star {
			continue
		}
		read, kept := map[string]bool{}, map[string]bool{} // by the items; afterwards
		for _, it := range p.items {
			for _, n := range variables(lex(it.expr)) {
				read[n] = true
			}
			kept[it.alias] = true
		}
		for _, n := range variables(p.tail) {
			read[n], later[n] = true, true
		}
		for _, dropped := range slices.Sorted(maps.Keys(seen)) {
			if kept[dropped] || later[dropped] {
				continue
			}
			for _, n := range slices.Sorted(maps.Keys(later)) {
				if seen[n] || read[n] && !kept[n] {
					continue
				}
				from := k + 1
				if kept[n] {
					if slices.ContainsFunc(p.items, func(it item) bool { return slices.Contains(variables(lex(it.expr)), n) }) {
						continue
					}
					from = k
				}
				edits = append(edits, func() {
					back[dropped] = n
					for j := from; j < len(cs); j++ {
						for i, t := range cs[j].ts {
							if t.kind == variable && t.name() == n {
								cs[j].ts[i].s = quote(dropped)
							}
						}
					}
				})
			}
		}
		for n := range read {
			seen[n] = true
		}
		for n := range kept {
			seen[n] = true
		}
	}
	v := choose(src, cs, edits)
	if v != nil {
		v.back = back
	}
	return v
}

func isMatch(c clause) bool { return c.name == "MATCH" || c.name == "OPTIONAL MATCH" }

// onPatterns collects the edits f offers for the MATCH at each index; an edit changes
// its parts, or adds to its predicate.
func onPatterns(cs []clause, f func(i int, ps []*part) []func()) []func() {
	var edits []func()
	for i := range cs {
		if c := &cs[i]; isMatch(*c) {
			ps := c.pattern()
			for _, e := range f(i, ps) {
				edits = append(edits, func() {
					e()
					pattern, pred := ps, ""
					if _, w := c.where(); w != nil {
						pred = strings.TrimSpace(join(w))
					}
					c.setPattern(pattern)
					c.setWhere(pred)
				})
			}
		}
	}
	return edits
}

// scopes returns, for each clause, the names the clauses before it pass on.
func scopes(cs []clause) [][]string {
	out := make([][]string, len(cs))
	var now []string
	for i, c := range cs {
		out[i] = slices.Clone(now)
		if p := c.projection(); c.name == "WITH" && !p.star {
			now = nil
			for _, it := range p.items {
				now = append(now, it.alias)
			}
			continue
		}
		now = append(now, variables(c.ts)...)
	}
	return out
}

// boundRelationship: a pattern over a relationship that an earlier clause bound matches
// what the pattern over a fresh one does WHERE the two are equal.
func boundRelationship(src *source) *variant {
	if src.hasStar() {
		return nil
	}
	cs := src.clauses()
	before := scopes(cs)
	edits := onPatterns(cs, func(at int, ps []*part) []func() {
		var out []func()
		for _, p := range ps {
			for i, e := range p.elems {
				if i%2 == 1 && e.name != "" && !e.varlen && slices.Contains(before[at], e.name) {
					out = append(out, func() {
						old, fresh := e.name, src.fresh("r")
						e.name = fresh
						cs[at].and(quote(fresh) + " = " + quote(old))
					})
				}
			}
		}
		return out
	})
	return choose(src, cs, edits)
}

// propertyMap: a property map is a WHERE on the properties, beside the pattern; that of
// a variable-length pattern holds for each relationship.
func propertyMap(src *source) *variant {
	cs, star := src.clauses(), src.hasStar()
	edits := onPatterns(cs, func(at int, ps []*part) []func() {
		var out []func()
		for _, p := range ps {
			for _, e := range p.elems {
				if len(e.props) < 3 || e.name == "" && star {
					continue
				}
				out = append(out, func() {
					if e.name == "" {
						e.name = src.fresh("n")
					}
					var conds []string
					of := quote(e.name)
					if e.varlen {
						of = src.fresh("x")
					}
					for _, kv := range split(e.props[1 : len(e.props)-1]) {
						conds = append(conds, of+"."+kv[0].s+" = ("+spaced(kv[2:])+")")
					}
					cond := strings.Join(conds, " AND ")
					if e.varlen {
						cond = "all(" + of + " IN " + quote(e.name) + " WHERE " + cond + ")"
					}
					e.props = nil
					cs[at].and(cond)
				})
			}
		}
		return out
	})
	return choose(src, cs, edits)
}

// fixedLengths: a variable-length pattern gives the rows of each of its lengths, taken
// together, when nothing after it depends on all rows at once.
func fixedLengths(src *source) *variant {
	const longest = 4
	var out []*variant
	for i, c := range src.cs {
		if c.name != "MATCH" || slices.ContainsFunc(src.cs[i:], func(c clause) bool { return !linearClause(c) }) {
			continue
		}
		for j, p := range c.pattern() {
			for k, e := range p.elems {
				if !e.varlen || e.name != "" || e.hi < e.lo || e.hi > longest {
					continue
				}
				v := &variant{}
				for n := e.lo; n <= e.hi; n++ {
					cs := src.clauses()
					ps := cs[i].pattern()
					rel := ps[j].elems[k]
					if n == 0 {
						rel.length = "*0..0" // both ends are one node: no fixed pattern says so
					} else {
						one := *rel
						one.varlen, one.length = false, ""
						var chain []*element
						for m := range n {
							if m > 0 {
								chain = append(chain, &element{})
							}
							chain = append(chain, new(one))
						}
						ps[j].elems = slices.Replace(ps[j].elems, k, k+1, chain...)
					}
					cs[i].setPattern(ps)
					v.queries = append(v.queries, write(cs))
				}
				out = append(out, v)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return testfw.Pick(src.r, out)
}

func linearClause(c clause) bool {
	switch c.name {
	case "MATCH", "UNWIND":
		return true
	case "WITH", "RETURN":
		p := c.projection()
		return p.linear()
	}
	return false // an OPTIONAL MATCH after it is linear too, but a write is not
}

// reversePath: a pattern read from its other end matches the same. A path or a list of
// relationships would come out reversed.
func reversePath(src *source) *variant {
	cs := src.clauses()
	edits := onPatterns(cs, func(_ int, ps []*part) []func() {
		var out []func()
		for _, p := range ps {
			list := slices.ContainsFunc(p.elems, func(e *element) bool { return e.varlen && e.name != "" })
			if len(p.elems) < 3 || p.name != "" || list {
				continue
			}
			out = append(out, func() {
				slices.Reverse(p.elems)
				for _, e := range p.elems {
					e.in, e.out = e.out, e.in
				}
			})
		}
		return out
	})
	return choose(src, cs, edits)
}

// commaOrder: the parts of one MATCH may come in any order.
func commaOrder(src *source) *variant {
	cs := src.clauses()
	edits := onPatterns(cs, func(_ int, ps []*part) []func() {
		if len(ps) < 2 {
			return nil
		}
		return []func(){func() { slices.Reverse(ps) }}
	})
	return choose(src, cs, edits)
}

// barrier: WITH * between two clauses passes every row and variable on.
func barrier(src *source) *variant {
	cs := src.clauses()
	var places []int
	for i := 1; i < len(cs); i++ {
		// WITH * needs a variable in scope.
		if c := cs[i-1]; len(variables(c.ts)) > 0 {
			places = append(places, i)
		}
	}
	if len(places) == 0 {
		return nil
	}
	return onClauses(slices.Insert(cs, testfw.Pick(src.r, places), clause{name: "WITH", ts: lex("WITH *")}))
}

// readsOnly reports whether the predicate of a WITH reads no variable it drops.
func readsOnly(p *projection, pred []token) bool {
	if p.star {
		return true
	}
	kept := map[string]bool{}
	for _, it := range p.items {
		kept[it.alias] = true
	}
	for _, n := range variables(pred) {
		if !kept[n] {
			return false
		}
	}
	return true
}

// whereBarrier: the WHERE of a WITH filters the rows the WITH passes on, so it may stand
// behind a WITH * when it reads no variable the WITH drops.
func whereBarrier(src *source) *variant {
	cs := src.clauses()
	var edits []func()
	for i := range cs {
		_, pred := cs[i].where()
		if cs[i].name != "WITH" || pred == nil {
			continue
		}
		if p := cs[i].projection(); !readsOnly(&p, pred) {
			continue
		}
		edits = append(edits, func() {
			b := clause{name: "WITH", ts: lex("WITH *\nWHERE " + join(pred))}
			cs[i].setWhere("")
			cs = slices.Insert(cs, i+1, b)
		})
	}
	if choose(src, cs, edits) == nil {
		return nil
	}
	return onClauses(cs)
}

// whereTruth: the rows of a WHERE are those for which the same predicate, returned as a
// column, is true. An OPTIONAL MATCH keeps its row instead.
func whereTruth(src *source) *variant {
	cs := src.clauses()
	if len(cs) < 2 || cs[len(cs)-1].name != "RETURN" {
		return nil
	}
	ret, c := &cs[len(cs)-1], &cs[len(cs)-2]
	_, pred := c.where()
	p := ret.projection()
	if pred == nil || c.name != "MATCH" && c.name != "WITH" || p.star || !p.linear() || holdsPattern(pred) {
		return nil
	}
	if c.name == "WITH" {
		if w := c.projection(); !readsOnly(&w, pred) {
			return nil
		}
	}
	at := len(ret.ts) - len(p.tail)
	ret.ts = lex(strings.TrimSpace(join(ret.ts[:at])) + ", (" + strings.TrimSpace(join(pred)) + "\n) AS " + src.fresh("truth") + "\n" + join(ret.ts[at:]))
	c.setWhere("")
	v := onClauses(cs)
	v.truth = true
	return v
}

// holdsPattern: a pattern is a predicate, but no value a RETURN may have.
func holdsPattern(ts []token) bool {
	for i, t := range ts {
		if t.s == "-" && (next(ts, i).s == "-" || next(ts, i).s == "[") {
			return true
		}
	}
	return false
}

// nullTest: a property of a node or relationship is null when the entity has no such
// key, or is null itself.
func nullTest(src *source) *variant {
	cs := src.clauses()
	entities, other := map[string]bool{}, map[string]bool{}
	for _, c := range cs {
		if isMatch(c) {
			for _, p := range c.pattern() {
				other[p.name] = true
				for _, e := range p.elems {
					if e.varlen {
						other[e.name] = true
					} else {
						entities[e.name] = true
					}
				}
			}
		}
		for i, t := range c.ts {
			if before := prev(c.ts, i); t.kind == variable && (before.is("AS") || next(c.ts, i).is("IN")) {
				other[t.name()] = true // may hold a map, or another value
			}
		}
	}
	n := 0
	for i := range cs {
		head, pred := cs[i].where()
		var out strings.Builder
		for j := 0; j < len(pred); j++ {
			rest := slices.DeleteFunc(slices.Clone(pred[j:]), func(t token) bool { return t.kind == space })
			v := pred[j]
			if v.kind != variable || !entities[v.name()] || other[v.name()] || len(rest) < 5 || rest[1].s != "." || !rest[3].is("IS") {
				out.WriteString(v.s)
				continue
			}
			key, not := rest[2].name(), rest[4].is("NOT")
			has := "'" + key + "' IN keys(" + v.s + ")"
			if not {
				fmt.Fprintf(&out, "(%s IS NOT NULL AND %s)", v.s, has)
			} else {
				fmt.Fprintf(&out, "(%s IS NULL OR NOT %s)", v.s, has)
			}
			for !pred[j].is("NULL") {
				j++
			}
			n++
		}
		if pred != nil {
			cs[i].ts = head
			cs[i].setWhere(out.String())
		}
	}
	if n == 0 {
		return nil
	}
	return onClauses(cs)
}

// parameters: a literal may come as a parameter. Equal literals take one parameter: an
// expression that repeats a grouping key must still repeat it.
func parameters(src *source) *variant {
	ts := lex(src.q)
	v := &variant{params: maps.Clone(src.s.last().params), back: map[string]string{}}
	if v.params == nil {
		v.params = map[string]any{}
	}
	names := map[string]string{}
	all := src.r.IntN(2) == 0
	for i, t := range ts {
		val, ok := literal(ts, i)
		if !ok {
			continue
		}
		name, known := names[t.s]
		if !known {
			if !all && src.r.IntN(2) == 0 && len(names) > 0 {
				names[t.s] = ""
				continue
			}
			name = src.fresh("lit" + strconv.Itoa(len(names)) + "_")
			names[t.s] = name
			v.params[name] = val
			v.back["$"+name] = t.s
		}
		if name != "" {
			ts[i].s = "$" + name
		}
	}
	if len(names) == 0 {
		return nil
	}
	v.queries = []string{join(ts)}
	return v
}

// literal returns the value of the literal at i, if a parameter may stand there.
func literal(ts []token, i int) (any, bool) {
	t := ts[i]
	switch t.kind {
	case number:
		if t.rel {
			return nil, false // the length of a pattern
		}
		if n, err := strconv.ParseInt(t.s, 0, 64); err == nil && (t.s == "0" || t.s[0] != '0' || strings.ContainsAny(t.s, "xXoO")) {
			return n, true
		}
		if !strings.ContainsAny(t.s, ".eE") || strings.ContainsAny(t.s, "xX") {
			return nil, false // out of range, or a notation of its own
		}
		f, err := strconv.ParseFloat(t.s, 64)
		return f, err == nil
	case text:
		return unescape(t.s[1 : len(t.s)-1])
	case word:
		before := prev(ts, i)
		if before.s == "." || next(ts, i).s == ":" {
			return nil, false
		}
		switch {
		case t.is("TRUE"), t.is("FALSE"):
			return t.is("TRUE"), true
		case t.is("NULL"):
			return nil, !before.is("IS") && !before.is("NOT")
		}
	}
	return nil, false
}

func unescape(s string) (any, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch at := strings.IndexByte(`\'"bfnrt`, s[i]); {
		case at >= 0:
			b.WriteByte("\\'\"\b\f\n\r\t"[at])
		case s[i] == 'u' && i+4 < len(s):
			n, err := strconv.ParseUint(s[i+1:i+5], 16, 16)
			if err != nil {
				return nil, false
			}
			b.WriteRune(rune(n))
			i += 4
		default:
			return nil, false
		}
	}
	return b.String(), true
}

// ties returns the tie group of each expected row under the ORDER BY of the final
// RETURN: rows of one group may come in any order. It is nil when a key is no column of
// the table.
func (src *source) ties() []int {
	if len(src.cs) == 0 || src.cs[len(src.cs)-1].name != "RETURN" {
		return nil
	}
	w := src.s.last().want
	p := src.cs[len(src.cs)-1].projection()
	if len(p.order) == 0 {
		return nil
	}
	var cols []int
	for _, k := range p.order {
		k = slices.DeleteFunc(slices.Clone(k), func(t token) bool {
			return t.kind == word && (t.is("ASC") || t.is("DESC") || t.is("ASCENDING") || t.is("DESCENDING"))
		})
		expr := strings.TrimSpace(join(k))
		i := slices.IndexFunc(p.items, func(it item) bool { return it.alias == expr || it.expr == expr })
		if i < 0 || p.star || len(p.items) != len(w.cols) {
			return nil
		}
		cols = append(cols, i)
	}
	out := make([]int, len(w.rows))
	for i := 1; i < len(out); i++ {
		out[i] = out[i-1]
		if slices.ContainsFunc(cols, func(c int) bool { return w.rows[i][c] != w.rows[i-1][c] }) {
			out[i]++
		}
	}
	return out
}

// sliceRows: SKIP and LIMIT after an ORDER BY keep a run of the rows.
func sliceRows(src *source) *variant {
	w := src.s.last().want
	if !w.ordered || src.ties() == nil || len(w.rows) == 0 {
		return nil
	}
	if p := src.cs[len(src.cs)-1].projection(); p.cut {
		return nil
	}
	from := src.r.IntN(len(w.rows) + 1)
	count := src.r.IntN(len(w.rows) - from + 2)
	v := one(fmt.Sprintf("%s\nSKIP %d LIMIT %d", write(src.cs), from, count))
	v.sliced, v.from, v.count = true, from, count
	return v
}

// addIndexes puts an index on every property key the scenario uses, for every label and
// relationship type it uses.
func addIndexes(src *source) *variant {
	const most = 16
	var labels, types, keys []string
	add := func(to *[]string, n string) {
		if !slices.Contains(*to, n) {
			*to = append(*to, n)
		}
	}
	for _, q := range []string{src.s.before(), src.q} {
		ts := lex(q)
		for i, t := range ts {
			before, after := prev(ts, i).s, next(ts, i).s
			switch {
			case t.kind == typeName && t.rel:
				add(&types, quote(t.name()))
			case t.kind == typeName:
				add(&labels, quote(t.name()))
			case t.kind == word && (before == "." && after != "(" && after != "." || (before == "{" || before == ",") && after == ":"):
				add(&keys, quote(t.name()))
			}
		}
	}
	v := one(src.q)
	for _, k := range keys {
		for _, l := range labels {
			v.indexes = append(v.indexes, fmt.Sprintf("CREATE INDEX FOR (n:%s) ON (n.%s)", l, k))
		}
		for _, t := range types {
			v.indexes = append(v.indexes, fmt.Sprintf("CREATE INDEX FOR ()-[r:%s]-() ON (r.%s)", t, k))
		}
	}
	if len(v.indexes) == 0 {
		return nil
	}
	src.r.Shuffle(len(v.indexes), func(i, j int) { v.indexes[i], v.indexes[j] = v.indexes[j], v.indexes[i] })
	v.indexes = v.indexes[:min(len(v.indexes), most)]
	for i := range v.indexes {
		if src.r.IntN(2) == 0 {
			v.indexes[i] += " OPTIONS {indexType: 'btree'}"
		}
	}
	v.early = src.r.IntN(2) == 0
	return v
}

// inTransaction: a transaction reads its own writes, so the whole scenario may run in
// one that is still open when the last statement returns its rows.
func inTransaction(src *source) *variant {
	v := one(src.q)
	v.inTx, v.commit = true, src.r.IntN(2) == 0
	return v
}
