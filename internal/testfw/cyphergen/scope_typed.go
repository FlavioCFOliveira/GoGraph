package cyphergen

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// scope_typed.go — values of every kind in the scope profile, and the expressions and
// aggregates that refuse some of them (rmp #3916, #3919, #3920, #3921). The rules are
// those of the tasks and of docs/cypher.md; none is taken from what the engine returns.

type (
	// xLit is a string, a float, a boolean or a map literal.
	xLit struct {
		text string
		v    any
	}
	// xNeg is the unary minus.
	xNeg struct{ x scopeExpr }
)

func (x xLit) write(b *scopeWriter) { b.put(x.text) }

func (x *xNeg) write(b *scopeWriter) {
	b.put("-")
	operand(b, x.x)
}

func strLit(s string) xLit { return xLit{text: "'" + s + "'", v: s} }

// typedErr is the error of an expression that a row has reached. alias names the
// variable that would hold the value, when nothing has used it yet: an engine may
// prune an expression whose value nothing uses, with its error (rmp #3920). forced
// marks an error that a SKIP, a LIMIT or a WHERE after it cannot avoid, because a sort
// or an aggregate takes every row.
type typedErr struct {
	text, alias string
	forced      bool
}

func (e *typedErr) Error() string { return errScopeFails.Error() + ": " + e.text }
func (e *typedErr) Unwrap() error { return errScopeFails }

func typed(format string, args ...any) error { return &typedErr{text: fmt.Sprintf(format, args...)} }

// openIfTyped returns err, or that the answer is open when err is that of an
// expression which an engine need not reach.
func openIfTyped(err error) error {
	var te *typedErr
	if errors.As(err, &te) {
		return fmt.Errorf("%w: an error that need not be reached: %s", ErrUnsupported, te.text)
	}
	if errors.Is(err, errNumberEntity) {
		return fmt.Errorf("%w: an error that need not be reached: %s", ErrUnsupported, err.Error())
	}
	return err
}

// errNumberEntity is the error of a pattern whose variable holds a number. Unlike a
// typedErr it counts also where an engine could prune the value.
var errNumberEntity = fmt.Errorf("%w: a pattern names a number", errScopeFails)

// held returns err as that of the value of alias.
func held(err error, alias string, forced bool) error {
	var te *typedErr
	if !errors.As(err, &te) {
		return err
	}
	return &typedErr{text: te.text, alias: alias, forced: forced}
}

// reach decides whether the error of clause i of cs ends the statement whatever the
// engine: rest are the clauses that take its rows.
func (e *scopeEval) reach(cs []scopeClause, i int, rest []scopeClause, err error) error {
	var te *typedErr
	if !errors.As(err, &te) {
		return err
	}
	out := *te
	switch c := cs[i].(type) {
	case *cUnwind:
		out.alias = c.v
	case *cForeach:
		if !slices.ContainsFunc(c.body, func(u scopeClause) bool { return mentions(u, c.v) }) {
			return openIfTyped(err)
		}
	}
	forced := out.forced || isUpdate(cs[i])
	for _, c := range rest {
		if p, ok := c.(*cProj); ok {
			// A value goes with its row, which these clauses may drop before it is read.
			drops := p.where != nil || p.limit >= 0 || p.skip >= 0
			if p.limit == 0 || drops && (!forced || out.alias != "") {
				return openIfTyped(err)
			}
			forced = forced || p.sorts() || p.aggregates()
		}
		forced = forced || isUpdate(c)
	}
	if out.alias != "" && !live(out.alias, rest) {
		return openIfTyped(err)
	}
	out.alias, out.forced = "", false
	return &out
}

// sorts reports an ORDER BY that has to take every row: not one by constants.
func (p *cProj) sorts() bool {
	return slices.ContainsFunc(p.order, func(s scopeSort) bool { return !constant(s.x) })
}

// valueErr returns the error of the value of alias in p. The value of a row that a
// SKIP, a LIMIT or a WHERE of p drops need not be computed, unless p sorts by it.
func (p *cProj) valueErr(err error, alias string, forced bool) error {
	sorted := slices.ContainsFunc(p.order, func(s scopeSort) bool { return slices.Contains(names(s.x), alias) })
	switch {
	case sorted && p.where == nil:
		return held(err, "", true)
	case p.where != nil || p.limit >= 0 || p.skip >= 0:
		return openIfTyped(err)
	case p.distinct:
		return held(err, "", forced)
	}
	return held(err, alias, forced)
}

func mentions(c scopeClause, v string) bool {
	var b scopeWriter
	c.write(&b)
	return regexp.MustCompile(`\b` + regexp.QuoteMeta(v) + `\b`).MatchString(b.String())
}

// live reports whether what the statement does or returns uses the variable v, which
// the clauses cs can see.
func live(v string, cs []scopeClause) bool {
	for i, c := range cs {
		switch c := c.(type) {
		case *cProj:
			for _, s := range c.order {
				if slices.Contains(names(s.x), v) {
					return true
				}
			}
			if c.where != nil && slices.Contains(names(c.where), v) || c.ret && c.star {
				return true
			}
			for _, it := range c.items {
				if slices.Contains(names(it.x), v) && (c.ret || c.distinct || c.aggregates() || live(it.alias, cs[i+1:])) {
					return true
				}
			}
			if !c.star {
				return false
			}
		case *cCall:
			if !slices.Contains(c.imports, v) {
				continue
			}
			for j, in := range c.body {
				p, ok := in.(*cProj)
				if !ok || !p.ret {
					continue
				}
				// The body uses v when one of its results that is used later reads it.
				body := slices.Clone(c.body[:j])
				ret := *p
				ret.items = slices.DeleteFunc(slices.Clone(p.items), func(it scopeItem) bool { return !live(it.alias, cs[i+1:]) })
				if live(v, append(body, &ret)) {
					return true
				}
			}
			if isUpdate(c.body[len(c.body)-1]) && live(v, c.body) {
				return true
			}
		default:
			if mentions(c, v) {
				return true
			}
		}
	}
	return false
}

// Durations are whole days, so that their arithmetic is exact.
func durationOf(days int64) any {
	return Other{Kind: "Duration", Text: "P" + strconv.FormatInt(days, 10) + "D"}
}

func daysOf(v any) (days int64, ok bool) {
	o, isOther := v.(Other)
	if !isOther || o.Kind != "Duration" {
		return 0, false
	}
	days, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(o.Text, "P"), "D"), 10, 64)
	return days, err == nil && days != 0
}

func isTemporal(v any) bool { _, ok := v.(Other); return ok }

// temporalKind returns the kind of a temporal value, or "".
func temporalKind(v any) string {
	o, _ := v.(Other)
	return o.Kind
}

// asFloat returns a number as a float.
func asFloat(v any) float64 {
	if i, ok := v.(int64); ok {
		return float64(i)
	}
	f, _ := v.(float64)
	return f
}

// textOf is what a value adds to a string.
func textOf(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		s := strconv.FormatFloat(v, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	case bool:
		return strconv.FormatBool(v)
	case Other:
		return v.Text
	}
	return ""
}

var errOpenValue = fmt.Errorf("%w: a value that the rules leave open", ErrUnsupported)

// arithmetic applies an operator to values of any kind (rmp #3920). A null operand
// gives null.
func arithmetic(op string, a, b any) (any, error) {
	if a == nil || b == nil {
		return nil, nil
	}
	for _, v := range []any{a, b} {
		if _, bag := v.(scopeBag); bag {
			return nil, errOpenValue
		}
	}
	refuse := typed("%s %s %s", Render(a), op, Render(b))
	la, isListA := a.([]any)
	lb, isListB := b.([]any)
	_, isStrA := a.(string)
	_, isStrB := b.(string)
	_, isMapA := a.(map[string]any)
	_, isMapB := b.(map[string]any)
	switch {
	case op == "+" && isListA && isListB:
		return slices.Concat(la, lb), nil
	case op == "+" && isListA:
		return append(slices.Clone(la), b), nil
	case op == "+" && isListB:
		return slices.Concat([]any{a}, lb), nil
	case op == "+" && (isStrA || isStrB) && !isMapA && !isMapB:
		return textOf(a) + textOf(b), nil
	case isNumber(a) && isNumber(b):
		return numeric(op, a, b)
	case !isTemporal(a) && !isTemporal(b) || op == "%" || op == "^":
		return nil, refuse
	}
	da, durA := daysOf(a)
	db, durB := daysOf(b)
	switch {
	case durA && durB && (op == "+" || op == "-"):
		if op == "-" {
			db = -db
		}
		if da+db == 0 {
			return nil, errOpenValue
		}
		return durationOf(da + db), nil
	case op == "*" && (durA && isNumber(b) || durB && isNumber(a)), op == "/" && durA && isNumber(b):
		n, ok := b.(int64)
		if durB {
			n, ok = a.(int64)
			da = db
		}
		if !ok || n == 0 || op == "/" && da%n != 0 {
			return nil, errOpenValue
		}
		if op == "/" {
			return durationOf(da / n), nil
		}
		return durationOf(da * n), nil
	case durB && isTemporal(a) && (op == "+" || op == "-"), durA && isTemporal(b) && op == "+":
		return nil, errOpenValue // a date and a duration: valid, and not modelled
	case op == "-" && temporalKind(a) == temporalKind(b):
		return nil, errOpenValue // two dates: a duration here, an error in Neo4j (rmp #3920)
	}
	return nil, refuse
}

func numeric(op string, a, b any) (any, error) {
	i, intA := a.(int64)
	j, intB := b.(int64)
	if intA && intB && op != "^" {
		switch op {
		case "+":
			return i + j, nil
		case "-":
			return i - j, nil
		case "*":
			return i * j, nil
		}
		if j == 0 {
			return nil, typed("%d %s 0", i, op)
		}
		if op == "/" {
			return i / j, nil
		}
		return i % j, nil
	}
	x, y := asFloat(a), asFloat(b)
	var f float64
	switch op {
	case "+":
		f = x + y
	case "-":
		f = x - y
	case "*":
		f = x * y
	case "/":
		f = x / y // 1.0 / 0 is Infinity
	case "%":
		f = math.Mod(x, y)
	case "^":
		if y != math.Trunc(y) || math.Abs(y) > 4 {
			return nil, errOpenValue // the last digit depends on the library
		}
		f = math.Pow(x, y)
	}
	if math.IsNaN(f) {
		return nil, errOpenValue
	}
	return f, nil
}

// matches is the operator =~, which matches the whole string.
func matches(a, b any) (any, error) {
	if b == nil {
		return nil, nil
	}
	p, ok := b.(string)
	if !ok {
		if s, isStr := a.(string); isStr {
			return nil, typed("'%s' =~ %s", s, Render(b))
		}
		return nil, errOpenValue
	}
	re, err := regexp.Compile("^(?:" + p + ")$")
	s, isStr := a.(string)
	switch {
	case err != nil && isStr:
		return nil, typed("the pattern '%s'", p)
	case err != nil:
		return nil, errOpenValue // the pattern need not be compiled
	case !isStr:
		return nil, nil
	}
	return re.MatchString(s), nil
}

// property reads a key of a value that is no node and no relationship.
func property(v any, key string) (any, error) {
	if m, ok := v.(map[string]any); ok {
		return m[key], nil
	}
	return nil, typed("the property %s of %s", key, Render(v))
}

// temporals holds, for each temporal function, strings that ISO 8601 and the rules of
// rmp #3921 accept, with the value, and strings that they refuse, with "".
var temporals = map[string]struct {
	kind string
	of   map[string]string
}{
	"date": {"Date", map[string]string{
		"2020-02-29": "2020-02-29", "20200229": "2020-02-29", "2020-02": "2020-02-01", "2020-366": "2020-12-31", "2020-W53-1": "2020-12-28",
		"2019-02-29": "", "2020-13-01": "", "2020-04-31": "", "2019-W53-1": "", "2019-366": "", "2019-000": "", "q": "", "": "",
	}},
	"localtime": {"LocalTime", map[string]string{
		"12:30": "12:30", "12:30:15.123": "12:30:15.123", "1230": "12:30",
		"24:00": "", "23:59:60": "", "12:60": "", "99:99": "", "q": "", "": "",
	}},
	"time": {"Time", map[string]string{
		"12:00+01:00": "12:00+01:00", "12:00Z": "12:00Z", "12:00+18:00": "12:00+18:00",
		"12:00+19:00": "", "12:00+01:60": "", "25:00Z": "", "24:00": "", "q": "",
	}},
	"localdatetime": {"LocalDateTime", map[string]string{
		"2020-02-29T10:00": "2020-02-29T10:00", "2020-366T10:00": "2020-12-31T10:00",
		"2019-02-29T10:00": "", "2020-01-01T24:00": "", "2020-01-01T12:60": "", "2020-01-01T": "", "q": "",
	}},
	"datetime": {"DateTime", map[string]string{
		"2020-01-01T12:00+01:00": "2020-01-01T12:00+01:00", "2020-01-01T12:00Z": "2020-01-01T12:00Z",
		"2020-01-01T12:00+19:00": "", "2019-02-29T12:00Z": "", "2020-01-01T25:00Z": "", "q": "",
	}},
	"duration": {"Duration", map[string]string{
		"P1D": "P1D", "P2D": "P2D", "P3D": "P3D", "P1W": "P7D", "P": "", "PT": "", "P1DT": "", "1D": "", "P1M1Y": "", "q": "", "": "",
	}},
}

func temporal(name string, v any) (any, error) {
	f := temporals[name]
	switch v := v.(type) {
	case nil:
		return nil, nil
	case string:
		text, known := f.of[v]
		if !known {
			return nil, errOpenValue
		}
		if text == "" {
			return nil, typed("%s('%s')", name, v)
		}
		return Other{Kind: f.kind, Text: text}, nil
	case int64, float64, bool, []any:
		return nil, typed("%s(%s)", name, Render(v))
	}
	return nil, errOpenValue
}

// typedAggregates take a value of any kind; the others are in aggResult.
var typedAggregates = map[string]bool{"sum": true, "avg": true, "stdev": true, "stdevp": true, "percentilecont": true, "percentiledisc": true}

// aggregateTyped returns an aggregate over values of any kind (rmp #3919): null is
// skipped, sum and avg accept numbers or durations, the others numbers.
func aggregateTyped(name string, distinct bool, vals []any) (any, error) {
	var in []any
	seen := map[string]any{}
	for _, v := range vals {
		if v == nil {
			continue
		}
		if distinct {
			k := equivKey(v)
			if was, dup := seen[k]; dup {
				if Render(was) != Render(v) {
					return nil, errOpenValue // 1 and 1.0: which one is kept
				}
				continue
			}
			seen[k] = v
		}
		in = append(in, v)
	}
	numbers, durations, floats, days, total := 0, 0, false, int64(0), 0.0
	for _, v := range in {
		if d, ok := daysOf(v); ok {
			durations++
			days += d
		} else if isNumber(v) {
			numbers++
			total += asFloat(v)
			_, f := v.(float64)
			floats = floats || f
		}
	}
	adds := name == "sum" || name == "avg"
	if numbers != len(in) && (!adds || durations != len(in)) {
		return nil, typed("%s over %s", name, Render(in))
	}
	n := int64(len(in))
	switch {
	case n == 0 && name == "sum":
		return int64(0), nil
	case n == 0 && (name == "avg" || strings.HasPrefix(name, "percentile")):
		return nil, nil
	case math.IsInf(total, 0) || math.IsNaN(total):
		return nil, errOpenValue
	case durations > 0 && name == "avg":
		if days%n != 0 {
			return nil, errOpenValue
		}
		return durationOf(days / n), nil
	case durations > 0:
		return durationOf(days), nil
	case name == "sum" && !floats:
		return int64(total), nil
	case name == "sum":
		return total, nil
	case name == "avg":
		return total / float64(n), nil
	case strings.HasPrefix(name, "stdev") && n > 0 && !slices.ContainsFunc(in, func(v any) bool { return asFloat(v) != asFloat(in[0]) }):
		return 0.0, nil
	}
	return nil, errOpenValue
}

// sortable reports whether the profile orders v: numbers, null and booleans.
func sortable(v any) bool {
	_, b := v.(bool)
	return v == nil || b || isNumber(v)
}

// constant reports an expression without a variable.
func constant(x scopeExpr) bool { return len(names(x)) == 0 }

// refuses reports an expression that can refuse a value.
func refuses(x scopeExpr) bool {
	switch x := x.(type) {
	case *xNeg:
		return true
	case *xBin:
		return slices.Contains([]string{"+", "-", "*", "/", "%", "^", "=~"}, x.op)
	case *xFn:
		_, ok := temporals[x.name]
		return ok
	case *xAgg:
		return x.arg != nil && typedAggregates[x.name]
	case xProp:
		return true
	}
	return false
}

// refusesUnreached reports whether the statement holds values of several kinds and an
// expression that can refuse one but is not in reached.
func (q *ScopeQuery) refusesUnreached(reached map[string]bool) bool {
	shapes, _, _ := q.check()
	if !slices.ContainsFunc([]string{"typed-op", "typed-property", "typed-aggregate", "temporal", "regex"}, func(s string) bool { return shapes[s] }) {
		return false
	}
	return anyExpr(q, func(x scopeExpr) bool { return refuses(x) && !reached[exprText(x)] })
}

// ---- checker

// typedOperand reports a type whose values an operator takes.
func typedOperand(t scopeType) bool {
	return t == tyInt || t == tyVal || t == tyString || t == tyInts || t == tyVals
}

// typedBinary checks an arithmetic operator or =~ between values of any kind.
func (c *scopeChecker) typedBinary(x *xBin, l, r scopeType) scopeType {
	if !typedOperand(l) || !typedOperand(r) || constant(x) {
		return c.bad() // an engine may refuse a constant without a row
	}
	c.typedNames = append(c.typedNames, names(x)...)
	if x.op == "=~" {
		c.tag("regex")
		return tyBool
	}
	c.tag("typed-op")
	return tyVal
}

func (c *scopeChecker) temporalFunction(x *xFn, args []scopeType) scopeType {
	if len(args) != 1 || !typedOperand(args[0]) {
		return c.bad()
	}
	if l, ok := x.args[0].(xLit); ok {
		if s, isStr := l.v.(string); !isStr || temporals[x.name].of[s] == "" {
			return c.bad()
		}
		return tyVal
	}
	if constant(x) {
		return c.bad()
	}
	c.typedNames = append(c.typedNames, names(x)...)
	c.tag("temporal")
	return tyVal
}

func (c *scopeChecker) typedAggregate(a *xAgg, t scopeType) scopeType {
	if !typedOperand(t) || constant(a.arg) || a.distinct && a.name != "sum" && a.name != "avg" {
		return c.bad()
	}
	c.tag("typed-aggregate")
	if a.name == "sum" && t == tyInt {
		return tyInt
	}
	return tyVal
}

// ---- generator

// typedValues are lists of values: what an UNWIND gives the expressions to refuse.
var typedValues = []string{
	"[1, 'a']", "['a', 2, null]", "[2, true]", "[1, [1]]", "[{foo: 2}, 3]", "[{foo: 2}, null, {foo: 5}]", "[duration('P1D'), duration('P2D')]", "[duration('P2D'), 1]",
	"[1.5, 2]", "[2, 0]", "['a', '(']", "['a', 'ab', 'q']", "[1.5, 'q', null]", "['2020-02-29', '2019-02-29']", "['P1D', 'P']", "['12:30', '99:99']", "[date('2020-02-29'), 1]",
}

func (g *scopeGen) mixedList() scopeExpr {
	x, err := parseScopeExpr(pickOf(g.r, typedValues...))
	if err != nil {
		panic(err) // the list above is read by a test
	}
	return x
}

// typedExpr draws an expression over a value of any kind, or nil without one.
func (g *scopeGen) typedExpr() scopeExpr {
	vs := g.named(tyVal)
	if len(vs) == 0 {
		return nil
	}
	name := pickOf(g.r, vs...)
	v := scopeExpr(xVar(name))
	other := pickOf[scopeExpr](g.r, xInt(1), xInt(2), xLit{text: "1.5", v: 1.5}, strLit("a"), v, v)
	if ints := g.named(tyInt); len(ints) > 0 && g.chance(30) {
		other = xVar(pickOf(g.r, ints...))
	}
	switch g.r.IntN(8) {
	case 0:
		return &xNeg{x: v}
	case 1:
		return xProp{v: name, key: "foo"}
	case 2:
		return &xFn{name: pickOf(g.r, "date", "localtime", "time", "localdatetime", "datetime", "duration"), args: []scopeExpr{v}}
	case 3:
		return v
	}
	x := &xBin{op: pickOf(g.r, "+", "-", "*", "/", "%", "^"), l: v, r: other}
	if g.chance(40) {
		x.l, x.r = x.r, x.l
	}
	return x
}

// typedItems adds to a projection an expression, and in an aggregating one an
// aggregate, over values of any kind. It reports whether it has added an aggregate.
func (g *scopeGen) typedItems(aggregates bool, add func(x scopeExpr, alias string, t scopeType)) bool {
	vs := g.named(tyVal)
	if len(vs) == 0 {
		return false
	}
	if g.chance(55) {
		add(g.typedExpr(), g.fresh(tyVal), tyVal)
	}
	if !aggregates || !g.chance(60) {
		return false
	}
	a := &xAgg{name: pickOf(g.r, "sum", "avg", "sum", "avg", "stdev", "percentilecont"), arg: xVar(pickOf(g.r, vs...))}
	a.distinct = a.name != "stdev" && a.name != "percentilecont" && g.chance(25)
	if g.chance(30) {
		a.arg = g.typedExpr()
	}
	add(a, g.fresh(tyVal), tyVal)
	return true
}

// typedBoolean draws a condition over a value of any kind, or nil without one.
func (g *scopeGen) typedBoolean() scopeExpr {
	x := g.typedExpr()
	if x == nil {
		return nil
	}
	v := xVar(pickOf(g.r, g.named(tyVal)...))
	switch g.r.IntN(4) {
	case 0:
		return &xBin{op: "=~", l: v, r: strLit(pickOf(g.r, "a", "a.*", "("))}
	case 1:
		return &xBin{op: "=~", l: strLit("a"), r: v}
	case 2:
		return &xBin{op: "=", l: x, r: xInt(1)}
	}
	return &xIsNull{x: x, not: g.chance(50)}
}
