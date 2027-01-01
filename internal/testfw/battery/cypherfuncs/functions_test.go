package cypherfuncs_test

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// fcase is one call of a function and its expected outcome.
type fcase struct {
	args    []expr.Value
	want    expr.Value // ignored when wantErr or check is set
	wantErr bool
	tol     float64                // relative tolerance of a float result; 0 is exact
	check   func(expr.Value) error // a property the result must satisfy instead of want
	sorted  bool                   // compare a list result as a bag
}

// known is a departure of GoGraph from the specification, recorded as a
// FINDING: the cases it matches are checked only under testfw.AwaitsFix.
type known struct {
	ref   string
	match func(args []expr.Value) bool
}

// fnRow is the test of one registered function.
type fnRow struct {
	// cases draws calls and their expected outcomes from r.
	cases func(r *rand.Rand) []fcase
	// nullPos lists the argument positions at which a null must return null,
	// tried on the arguments of the first successful case.
	nullPos []int
	// wrong lists argument lists that must fail with a typed Cypher error.
	wrong [][]expr.Value
	known []known
}

// iterations of random cases per row.
const fnIterations = 60

func ints(v ...int64) []expr.Value {
	out := make([]expr.Value, len(v))
	for i, x := range v {
		out[i] = expr.IntegerValue(x)
	}
	return out
}

func strs(v ...string) expr.ListValue {
	out := make(expr.ListValue, len(v))
	for i, s := range v {
		out[i] = expr.StringValue(s)
	}
	return out
}

func args(v ...expr.Value) []expr.Value { return v }

func repeat(r *rand.Rand, n int, f func(r *rand.Rand) fcase) []fcase {
	out := make([]fcase, n)
	for i := range out {
		out[i] = f(r)
	}
	return out
}

func toF(v expr.Value) float64 {
	switch x := v.(type) {
	case expr.IntegerValue:
		return float64(int64(x))
	case expr.FloatValue:
		return float64(x)
	}
	panic(fmt.Sprintf("toF(%T)", v))
}

// mathUnary is the row of a float function of one number, which Go's math
// package computes as the reference.
func mathUnary(f func(float64) float64, tol float64) fnRow {
	return fnRow{
		cases: func(r *rand.Rand) []fcase {
			return repeat(r, fnIterations, func(r *rand.Rand) fcase {
				x := genNumber(r)
				return fcase{args: args(x), want: expr.FloatValue(f(toF(x))), tol: tol}
			})
		},
		nullPos: []int{0},
		wrong:   [][]expr.Value{{expr.StringValue("1")}, {expr.BoolValue(true)}},
	}
}

// specFloat is the openCypher 9 result of ceil, floor and round: "Returns: A
// Float" for any numeric argument.
func specFloat(f func(float64) float64) func(r *rand.Rand) []fcase {
	return func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			x := genNumber(r)
			v := toF(x)
			if fv, ok := x.(expr.FloatValue); ok && math.Abs(float64(fv)-math.Trunc(float64(fv))) == 0.5 {
				// Ties: openCypher 9 does not say which way round() goes.
				v = math.Trunc(float64(fv))
				x = expr.FloatValue(v)
			}
			return fcase{args: args(x), want: expr.FloatValue(f(v))}
		})
	}
}

// isSpace is openCypher's "whitespace" for trim, lTrim and rTrim: the same
// definition for all three (openCypher 9 §String functions).
func isSpace(r rune) bool { return unicode.IsSpace(r) }

// spaced draws a string with whitespace of every Unicode kind around it.
func spaced(r *rand.Rand) string {
	ws := []string{" ", "\t", "\n", "\r", "\v", "\f", "\u00a0", "\u2003", "\u3000", ""}
	return ws[r.IntN(len(ws))] + genString(r) + ws[r.IntN(len(ws))]
}

func runes(s string) []rune { return []rune(s) }

// plusMonths adds n months to a date, clamping the day to the last day of
// the month (java.time.LocalDate.plusMonths, the semantics Neo4j's temporal
// arithmetic follows).
func plusMonths(t time.Time, n int) time.Time {
	m := t.Year()*12 + int(t.Month()) - 1 + n
	y, mo := m/12, time.Month(m%12+1)
	if m < 0 {
		y, mo = (m-11)/12, time.Month((m%12+12)%12+1)
	}
	last := time.Date(y, mo+1, 0, 0, 0, 0, 0, time.UTC).Day()
	return time.Date(y, mo, min(t.Day(), last), 0, 0, 0, 0, time.UTC)
}

func dateTime(d expr.DateValue) time.Time {
	return time.Date(d.Year, time.Month(d.Month), d.Day, 0, 0, 0, 0, time.UTC)
}

func dateOf(t time.Time) expr.DateValue {
	return expr.DateValue{Year: t.Year(), Month: int(t.Month()), Day: t.Day()}
}

func epochDays(d expr.DateValue) int64 { return dateTime(d).Unix() / 86400 }

// truncateDate is date.truncate's reference for the date units.
func truncateDate(unit string, t time.Time) time.Time {
	y, m := t.Year(), t.Month()
	switch unit {
	case "millennium":
		return time.Date(y/1000*1000, 1, 1, 0, 0, 0, 0, time.UTC)
	case "century":
		return time.Date(y/100*100, 1, 1, 0, 0, 0, 0, time.UTC)
	case "decade":
		return time.Date(y/10*10, 1, 1, 0, 0, 0, 0, time.UTC)
	case "year":
		return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC)
	case "quarter":
		return time.Date(y, (m-1)/3*3+1, 1, 0, 0, 0, 0, time.UTC)
	case "month":
		return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	case "week":
		wd := (int(t.Weekday()) + 6) % 7 // Monday = 0
		d := time.Date(y, m, t.Day(), 0, 0, 0, 0, time.UTC)
		return d.AddDate(0, 0, -wd)
	}
	return time.Date(y, m, t.Day(), 0, 0, 0, 0, time.UTC)
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// nowCheck accepts a temporal value of kind k (the clock functions).
func nowCheck(k expr.Kind) func(expr.Value) error {
	return func(v expr.Value) error {
		if v.Kind() != k {
			return fmt.Errorf("kind %v, want %v", v.Kind(), k)
		}
		if d, ok := v.(expr.DateValue); ok {
			if diff := time.Since(dateTime(d)); diff < -48*time.Hour || diff > 48*time.Hour {
				return fmt.Errorf("date %v is not today", d)
			}
		}
		if dt, ok := v.(expr.DateTimeValue); ok {
			if diff := time.Since(dt.T); diff < -time.Minute || diff > 5*time.Minute {
				return fmt.Errorf("datetime %v is not now", dt)
			}
		}
		return nil
	}
}

// clockRow tests a clock function: no argument, or a timezone map.
func clockRow(k expr.Kind) fnRow {
	return fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{
			{args: nil, check: nowCheck(k)},
			{args: args(expr.MapValue{"timezone": expr.StringValue("UTC")}), check: nowCheck(k)},
		}
	}}
}

func pathOf(n int) expr.PathValue {
	p := expr.PathValue{}
	for i := range n + 1 {
		p.Nodes = append(p.Nodes, expr.NodeValue{ID: uint64(10 + i)})
		if i > 0 {
			p.Relationships = append(p.Relationships, expr.RelationshipValue{ID: uint64(100 + i), Type: "T", StartID: uint64(10 + i - 1), EndID: uint64(10 + i)})
		}
	}
	return p
}

// functionTable returns the row of every function of the registry, keyed by
// its registered (lower-case) name.
func functionTable() map[string]fnRow {
	t := map[string]fnRow{}
	addAccessors(t)
	addCollections(t)
	addConversions(t)
	addUtilities(t)
	addMath(t)
	addStrings(t)
	addTemporal(t)
	addSpatial(t)
	return t
}

// addAccessors adds the rows of the graph accessors.
func addAccessors(t map[string]fnRow) {
	node := expr.NodeValue{ID: 7, Labels: []string{"A", "B"}, Properties: expr.MapValue{"k": expr.IntegerValue(1), "s": expr.StringValue("x")}}
	rel := expr.RelationshipValue{ID: 9, Type: "T", StartID: 3, EndID: 4, Properties: expr.MapValue{"w": expr.FloatValue(1.5)}}
	t["id"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: args(node), want: expr.IntegerValue(7)}, {args: args(rel), want: expr.IntegerValue(9)}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("x")}}}
	t["elementid"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: args(node), want: expr.StringValue("7")}, {args: args(rel), want: expr.StringValue("9")}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	t["labels"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: args(node), want: strs("A", "B"), sorted: true}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{rel}}}
	t["type"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: args(rel), want: expr.StringValue("T")}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{node}}}
	t["startnode"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: args(rel), want: expr.NodeValue{ID: 3}}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{node}}}
	t["endnode"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: args(rel), want: expr.NodeValue{ID: 4}}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{node}}}
	t["nodes"] = fnRow{cases: func(r *rand.Rand) []fcase {
		p := pathOf(r.IntN(4))
		want := make(expr.ListValue, len(p.Nodes))
		for i, n := range p.Nodes {
			want[i] = n
		}
		return []fcase{{args: args(p), want: want}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	t["relationships"] = fnRow{cases: func(r *rand.Rand) []fcase {
		p := pathOf(r.IntN(4))
		want := make(expr.ListValue, len(p.Relationships))
		for i, x := range p.Relationships {
			want[i] = x
		}
		return []fcase{{args: args(p), want: want}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	t["length"] = fnRow{cases: func(r *rand.Rand) []fcase {
		n := r.IntN(5)
		return []fcase{{args: args(pathOf(n)), want: expr.IntegerValue(n)}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}}}
	t["keys"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return []fcase{
			{args: args(node), want: strs("k", "s"), sorted: true},
			{args: args(rel), want: strs("w"), sorted: true},
			{args: args(expr.MapValue{"a": expr.Null, "b": expr.IntegerValue(1)}), want: strs("a", "b"), sorted: true},
		}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	t["properties"] = fnRow{cases: func(*rand.Rand) []fcase {
		m := expr.MapValue{"a": expr.IntegerValue(1)}
		return []fcase{{args: args(node), want: node.Properties}, {args: args(rel), want: rel.Properties}, {args: args(m), want: m}}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}

}

// addCollections adds the rows of the collections.
func addCollections(t map[string]fnRow) {
	t["size"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			switch r.IntN(3) {
			case 0:
				l := listOf(r)
				return fcase{args: args(l), want: expr.IntegerValue(len(l))}
			case 1:
				s := genString(r)
				return fcase{args: args(expr.StringValue(s)), want: expr.IntegerValue(len(runes(s)))}
			}
			return fcase{args: args(expr.MapValue{"a": expr.Null}), want: expr.IntegerValue(1)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	t["head"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			l := listOf(r)
			if len(l) == 0 {
				return fcase{args: args(l), want: expr.Null}
			}
			return fcase{args: args(l), want: l[0]}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("ab")}}}
	t["last"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			l := listOf(r)
			if len(l) == 0 {
				return fcase{args: args(l), want: expr.Null}
			}
			return fcase{args: args(l), want: l[len(l)-1]}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("ab")}}}
	t["tail"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			l := listOf(r)
			if len(l) == 0 {
				return fcase{args: args(l), want: expr.ListValue{}}
			}
			return fcase{args: args(l), want: slices.Clone(l[1:])}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("ab")}}}
	t["range"] = fnRow{cases: func(r *rand.Rand) []fcase {
		out := repeat(r, fnIterations, func(r *rand.Rand) fcase {
			a, b := int64(r.IntN(41)-20), int64(r.IntN(41)-20)
			step := int64(r.IntN(11) - 5)
			if step == 0 {
				step = 1
			}
			want := expr.ListValue{}
			for x := a; (step > 0 && x <= b) || (step < 0 && x >= b); x += step {
				want = append(want, expr.IntegerValue(x))
			}
			if r.IntN(3) == 0 && step == 1 {
				return fcase{args: ints(a, b), want: want}
			}
			return fcase{args: ints(a, b, step), want: want}
		})
		return append(out, fcase{args: ints(1, 5, 0), wantErr: true})
	}, nullPos: []int{0, 1}, wrong: [][]expr.Value{{expr.FloatValue(1), expr.IntegerValue(2)}, {expr.IntegerValue(1), expr.StringValue("2")}}}
	t["reverse"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			if r.IntN(2) == 0 {
				rs := runes(genString(r))
				w := slices.Clone(rs)
				slices.Reverse(w)
				return fcase{args: args(expr.StringValue(string(rs))), want: expr.StringValue(string(w))}
			}
			l := listOf(r)
			w := slices.Clone(l)
			slices.Reverse(w)
			return fcase{args: args(l), want: w}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	t["coalesce"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			a := make([]expr.Value, 1+r.IntN(4))
			want := expr.Value(expr.Null)
			for i := range a {
				if r.IntN(2) == 0 {
					a[i] = expr.Null
					continue
				}
				a[i] = genScalar(r)
				if expr.IsNull(want) {
					want = a[i]
				}
			}
			return fcase{args: a, want: want}
		})
	}}
	t["sort"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			l := make(expr.ListValue, r.IntN(6))
			for i := range l {
				switch r.IntN(4) {
				case 0:
					l[i] = expr.IntegerValue(r.IntN(10))
				case 1:
					l[i] = expr.FloatValue(float64(r.IntN(10)) + 0.5)
				case 2:
					l[i] = expr.StringValue(randgen.String(r, randgen.ASCII, 3))
				default:
					l[i] = expr.BoolValue(r.IntN(2) == 0)
				}
			}
			w := slices.Clone(l)
			slices.SortStableFunc(w, func(a, b expr.Value) int {
				return cyphergen.Order(cyphergen.FromEngine(a), cyphergen.FromEngine(b))
			})
			return fcase{args: args(l), want: w}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	t["extract"] = fnRow{cases: func(r *rand.Rand) []fcase {
		l := listOf(r)
		return []fcase{{args: args(l), want: l}}
	}}
	t["filter"] = fnRow{cases: func(r *rand.Rand) []fcase {
		l := listOf(r)
		return []fcase{{args: args(l), want: l}}
	}}
	t["count"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return []fcase{{args: args(expr.IntegerValue(1)), want: expr.IntegerValue(1)}, {args: args(expr.Null), want: expr.IntegerValue(0)}}
	}}

}

// addConversions adds the rows of the type conversions.
func addConversions(t map[string]fnRow) {
	t["tostring"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			switch r.IntN(4) {
			case 0:
				i := genInt(r)
				return fcase{args: ints(i), want: expr.StringValue(strconv.FormatInt(i, 10))}
			case 1:
				f := float64(r.IntN(401)-200) * 0.25
				s := strconv.FormatFloat(f, 'f', -1, 64)
				if !strings.Contains(s, ".") {
					s += ".0"
				}
				if f == 0 {
					s = "0.0"
				}
				return fcase{args: args(expr.FloatValue(f)), want: expr.StringValue(s)}
			case 2:
				b := r.IntN(2) == 0
				return fcase{args: args(expr.BoolValue(b)), want: expr.StringValue(strconv.FormatBool(b))}
			}
			s := genString(r)
			return fcase{args: args(expr.StringValue(s)), want: expr.StringValue(s)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.ListValue{}}, {expr.MapValue{}}}}
	t["tointeger"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			switch r.IntN(4) {
			case 0:
				i := genInt(r)
				return fcase{args: ints(i), want: expr.IntegerValue(i)}
			case 1:
				f := randgen.Float64(r, -1e15, 1e15)
				return fcase{args: args(expr.FloatValue(f)), want: expr.IntegerValue(int64(math.Trunc(f)))}
			case 2:
				f := float64(r.IntN(2001)-1000) / 8
				return fcase{args: args(expr.StringValue(" " + strconv.FormatFloat(f, 'f', -1, 64) + " ")), want: expr.IntegerValue(int64(math.Trunc(f)))}
			}
			return fcase{args: args(expr.StringValue("x" + randgen.String(r, randgen.ASCII, 4))), want: expr.Null}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.ListValue{}}}}
	t["tofloat"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			switch r.IntN(4) {
			case 0:
				i := genInt(r)
				return fcase{args: ints(i), want: expr.FloatValue(float64(i))}
			case 1:
				f := genFloat(r)
				return fcase{args: args(expr.FloatValue(f)), want: expr.FloatValue(f)}
			case 2:
				f := float64(r.IntN(2001)-1000) / 8
				return fcase{args: args(expr.StringValue(strconv.FormatFloat(f, 'f', -1, 64))), want: expr.FloatValue(f)}
			}
			return fcase{args: args(expr.StringValue("x" + randgen.String(r, randgen.ASCII, 4))), want: expr.Null}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}, {expr.ListValue{}}}}
	t["toboolean"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return []fcase{
			{args: args(expr.BoolValue(true)), want: expr.BoolValue(true)},
			{args: args(expr.StringValue(" TRUE ")), want: expr.BoolValue(true)},
			{args: args(expr.StringValue("false")), want: expr.BoolValue(false)},
			{args: args(expr.StringValue("yes")), want: expr.Null},
		}
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.ListValue{}}}}
	listConv := func(conv string) fnRow {
		return fnRow{cases: func(r *rand.Rand) []fcase {
			return repeat(r, fnIterations/4, func(r *rand.Rand) fcase {
				l := listOf(r)
				fn, _ := funcs.DefaultRegistry.Resolve(conv)
				want := make(expr.ListValue, len(l))
				for i, e := range l {
					v, err := fn([]expr.Value{e})
					if err != nil {
						v = expr.Null
					}
					want[i] = v
				}
				return fcase{args: args(l), want: want}
			})
		}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	}
	t["tostringlist"] = listConv("tostring")
	t["tointegerlist"] = listConv("tointeger")
	t["tofloatlist"] = listConv("tofloat")
	t["tobooleanlist"] = listConv("toboolean")

}

// addUtilities adds the rows of the predicates and utilities.
func addUtilities(t map[string]fnRow) {
	t["isnan"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			x := genNumber(r)
			f, isF := x.(expr.FloatValue)
			return fcase{args: args(x), want: expr.BoolValue(isF && math.IsNaN(float64(f)))}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("NaN")}}}
	t["timestamp"] = fnRow{cases: func(*rand.Rand) []fcase {
		before := time.Now().UnixMilli()
		return []fcase{{args: nil, check: func(v expr.Value) error {
			i, ok := v.(expr.IntegerValue)
			if !ok || int64(i) < before-1 || int64(i) > time.Now().UnixMilli()+1 {
				return fmt.Errorf("timestamp() = %v, outside [%d, now]", v, before)
			}
			return nil
		}}}
	}}
	t["randomuuid"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: nil, check: func(v expr.Value) error {
			s, ok := v.(expr.StringValue)
			if !ok || !uuidV4.MatchString(string(s)) {
				return fmt.Errorf("randomUUID() = %v, not a version-4 UUID", v)
			}
			return nil
		}}}
	}}
	t["rand"] = fnRow{cases: func(*rand.Rand) []fcase {
		return []fcase{{args: nil, check: func(v expr.Value) error {
			f, ok := v.(expr.FloatValue)
			if !ok || f < 0 || f >= 1 {
				return fmt.Errorf("rand() = %v, outside [0, 1)", v)
			}
			return nil
		}}}
	}}

}

// addMath adds the rows of the mathematical functions.
func addMath(t map[string]fnRow) {
	t["abs"] = fnRow{cases: func(r *rand.Rand) []fcase {
		out := repeat(r, fnIterations, func(r *rand.Rand) fcase {
			x := genNumber(r)
			if i, ok := x.(expr.IntegerValue); ok {
				if i == math.MinInt64 {
					return fcase{args: args(x), wantErr: true}
				}
				return fcase{args: args(x), want: expr.IntegerValue(max(i, -i))}
			}
			return fcase{args: args(x), want: expr.FloatValue(math.Abs(toF(x)))}
		})
		return append(out, fcase{args: ints(math.MinInt64), wantErr: true})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("1")}}}
	t["ceil"] = fnRow{cases: specFloat(math.Ceil), nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("1")}}}
	t["floor"] = fnRow{cases: specFloat(math.Floor), nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("1")}}}
	t["round"] = fnRow{cases: specFloat(math.Round), nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("1")}}}
	t["sqrt"] = mathUnary(math.Sqrt, 0)
	t["sign"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			x := genNumber(r)
			// openCypher 9: "0 if the number is 0, -1 for any negative
			// number, and 1 for any positive number. Returns: An Integer."
			// NaN is none of them; GoGraph and Neo4j give 0.
			f := toF(x)
			var s int64
			switch {
			case f > 0:
				s = 1
			case f < 0:
				s = -1
			}
			return fcase{args: args(x), want: expr.IntegerValue(s)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("1")}}}
	t["exp"] = mathUnary(math.Exp, 0)
	t["log"] = mathUnary(math.Log, 0)
	t["log10"] = mathUnary(math.Log10, 0)
	t["sin"] = mathUnary(math.Sin, 0)
	t["cos"] = mathUnary(math.Cos, 0)
	t["tan"] = mathUnary(math.Tan, 0)
	t["asin"] = mathUnary(math.Asin, 0)
	t["acos"] = mathUnary(math.Acos, 0)
	t["atan"] = mathUnary(math.Atan, 0)
	t["degrees"] = mathUnary(func(x float64) float64 { return x * 180 / math.Pi }, 1e-15)
	t["radians"] = mathUnary(func(x float64) float64 { return x * math.Pi / 180 }, 1e-15)
	t["atan2"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			y, x := genNumber(r), genNumber(r)
			return fcase{args: args(y, x), want: expr.FloatValue(math.Atan2(toF(y), toF(x)))}
		})
	}, nullPos: []int{0, 1}, wrong: [][]expr.Value{{expr.StringValue("1"), expr.IntegerValue(1)}}}
	t["pi"] = fnRow{cases: func(*rand.Rand) []fcase { return []fcase{{args: nil, want: expr.FloatValue(math.Pi)}} }}
	t["e"] = fnRow{cases: func(*rand.Rand) []fcase { return []fcase{{args: nil, want: expr.FloatValue(math.E)}} }}

}

// addStrings adds the rows of the string functions.
func addStrings(t map[string]fnRow) {
	strRow := func(f func(string) string) fnRow {
		return fnRow{cases: func(r *rand.Rand) []fcase {
			return repeat(r, fnIterations, func(r *rand.Rand) fcase {
				s := spaced(r)
				return fcase{args: args(expr.StringValue(s)), want: expr.StringValue(f(s))}
			})
		}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	}
	t["trim"] = strRow(func(s string) string { return strings.TrimFunc(s, isSpace) })
	t["ltrim"] = strRow(func(s string) string { return strings.TrimLeftFunc(s, isSpace) })
	t["rtrim"] = strRow(func(s string) string { return strings.TrimRightFunc(s, isSpace) })
	t["toupper"] = strRow(strings.ToUpper)
	t["tolower"] = strRow(strings.ToLower)
	t["substring"] = fnRow{cases: func(r *rand.Rand) []fcase {
		out := repeat(r, fnIterations, func(r *rand.Rand) fcase {
			rs := runes(genString(r))
			start := int64(r.IntN(len(rs) + 3))
			if r.IntN(10) == 0 {
				return fcase{args: args(expr.StringValue(string(rs)), expr.IntegerValue(-1)), wantErr: true}
			}
			from := min(int(start), len(rs))
			if r.IntN(2) == 0 {
				return fcase{args: args(expr.StringValue(string(rs)), expr.IntegerValue(start)), want: expr.StringValue(string(rs[from:]))}
			}
			n := int64(r.IntN(len(rs) + 3))
			to := min(from+int(n), len(rs))
			return fcase{args: args(expr.StringValue(string(rs)), expr.IntegerValue(start), expr.IntegerValue(n)), want: expr.StringValue(string(rs[from:to]))}
		})
		// openCypher 9: "If either start or length is null or a negative
		// integer, an error is raised."
		return append(out,
			fcase{args: args(expr.StringValue("abc"), expr.Null), wantErr: true},
			fcase{args: args(expr.StringValue("abc"), expr.IntegerValue(0), expr.Null), wantErr: true},
			fcase{args: args(expr.StringValue("abc"), expr.IntegerValue(0), expr.IntegerValue(-1)), wantErr: true},
			// The rule holds for a start past the end as well.
			fcase{args: args(expr.StringValue("abc"), expr.IntegerValue(5), expr.Null), wantErr: true},
			fcase{args: args(expr.StringValue("abc"), expr.IntegerValue(5), expr.IntegerValue(-1)), wantErr: true},
			fcase{args: args(expr.Null, expr.Null), want: expr.Null})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1), expr.IntegerValue(0)}, {expr.StringValue("a"), expr.StringValue("0")}}}
	t["replace"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			s := genString(r)
			search := ""
			if rs := runes(s); len(rs) > 0 && r.IntN(4) != 0 {
				i := r.IntN(len(rs))
				search = string(rs[i:min(len(rs), i+1+r.IntN(2))])
			}
			repl := randgen.String(r, randgen.ASCII, 3)
			return fcase{args: args(expr.StringValue(s), expr.StringValue(search), expr.StringValue(repl)), want: expr.StringValue(strings.ReplaceAll(s, search, repl))}
		})
	}, nullPos: []int{0, 1, 2}, wrong: [][]expr.Value{{expr.StringValue("a"), expr.IntegerValue(1), expr.StringValue("b")}}}
	t["split"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			parts := make([]string, 1+r.IntN(4))
			for i := range parts {
				parts[i] = randgen.String(r, randgen.ASCII, 4)
			}
			delim := []string{",", "::", " "}[r.IntN(3)]
			s := strings.Join(parts, delim)
			return fcase{args: args(expr.StringValue(s), expr.StringValue(delim)), want: strs(strings.Split(s, delim)...)}
		})
	}, nullPos: []int{0, 1}, wrong: [][]expr.Value{{expr.StringValue("a"), expr.IntegerValue(1)}}}
	leftRight := func(left bool) fnRow {
		return fnRow{cases: func(r *rand.Rand) []fcase {
			out := repeat(r, fnIterations, func(r *rand.Rand) fcase {
				rs := runes(genString(r))
				n := r.IntN(len(rs) + 3)
				k := min(n, len(rs))
				want := string(rs[:k])
				if !left {
					want = string(rs[len(rs)-k:])
				}
				return fcase{args: args(expr.StringValue(string(rs)), expr.IntegerValue(n)), want: expr.StringValue(want)}
			})
			// openCypher 9: "left(original, null) will raise an error. If
			// length is not a positive integer, an error is raised."
			return append(out,
				fcase{args: args(expr.StringValue("abc"), expr.Null), wantErr: true},
				fcase{args: args(expr.StringValue("abc"), expr.IntegerValue(-1)), wantErr: true},
				fcase{args: args(expr.Null, expr.Null), want: expr.Null})
		}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1), expr.IntegerValue(1)}, {expr.StringValue("a"), expr.StringValue("1")}}}
	}
	t["left"] = leftRight(true)
	t["right"] = leftRight(false)

}

// addTemporal adds the rows of the temporal functions.
func addTemporal(t map[string]fnRow) {
	pad := func(v, w int) string { return fmt.Sprintf("%0*d", w, v) }
	t["date"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			d := genDate(r)
			switch r.IntN(3) {
			case 0:
				return fcase{args: args(expr.StringValue(pad(d.Year, 4) + "-" + pad(d.Month, 2) + "-" + pad(d.Day, 2))), want: d}
			case 1:
				return fcase{args: args(expr.MapValue{"year": expr.IntegerValue(d.Year), "month": expr.IntegerValue(d.Month), "day": expr.IntegerValue(d.Day)}), want: d}
			}
			dt := genDateTime(r)
			return fcase{args: args(dt), want: dateOf(dt.T)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}}}
	t["localtime"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			h, m, s, ns := r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1000)*1_000_000
			text := pad(h, 2) + ":" + pad(m, 2) + ":" + pad(s, 2) + "." + pad(ns/1_000_000, 3)
			return fcase{args: args(expr.StringValue(text)), want: expr.NewLocalTime(h, m, s, ns)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}}}
	t["time"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			h, m, s := r.IntN(24), r.IntN(60), r.IntN(60)
			off := (r.IntN(29) - 14) * 3600
			sign, a := "+", off
			if off < 0 {
				sign, a = "-", -off
			}
			text := pad(h, 2) + ":" + pad(m, 2) + ":" + pad(s, 2) + sign + pad(a/3600, 2) + ":00"
			return fcase{args: args(expr.StringValue(text)), want: expr.NewTime(h, m, s, 0, off)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}}}
	t["localdatetime"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			d := genDate(r)
			h, m, s := r.IntN(24), r.IntN(60), r.IntN(60)
			text := pad(d.Year, 4) + "-" + pad(d.Month, 2) + "-" + pad(d.Day, 2) + "T" + pad(h, 2) + ":" + pad(m, 2) + ":" + pad(s, 2)
			return fcase{args: args(expr.StringValue(text)), want: expr.NewLocalDateTime(d.Year, d.Month, d.Day, h, m, s, 0)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}}}
	zones := []string{"UTC", "Europe/Lisbon", "America/New_York", "Asia/Tokyo", "Australia/Sydney"}
	t["datetime"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			d := genDate(r)
			if d.Year < 1900 {
				d.Year += 1900 // zone histories before standard time differ between databases
			}
			h, m, s := r.IntN(24), r.IntN(60), r.IntN(60)
			if r.IntN(2) == 0 {
				off := (r.IntN(29) - 14) * 3600
				sign, a := "+", off
				if off < 0 {
					sign, a = "-", -off
				}
				text := pad(d.Year, 4) + "-" + pad(d.Month, 2) + "-" + pad(d.Day, 2) + "T" + pad(h, 2) + ":" + pad(m, 2) + ":" + pad(s, 2) + sign + pad(a/3600, 2) + ":00"
				return fcase{args: args(expr.StringValue(text)), want: expr.NewDateTime(d.Year, d.Month, d.Day, h, m, s, 0, time.FixedZone("", off))}
			}
			zone := zones[r.IntN(len(zones))]
			loc, err := time.LoadLocation(zone)
			if err != nil {
				return fcase{args: args(expr.StringValue("x")), check: func(expr.Value) error { return fmt.Errorf("load %s: %w (ZONEINFO)", zone, err) }}
			}
			h = 12 // noon is never inside a daylight-saving transition
			m0 := expr.MapValue{"year": expr.IntegerValue(d.Year), "month": expr.IntegerValue(d.Month), "day": expr.IntegerValue(d.Day),
				"hour": expr.IntegerValue(h), "minute": expr.IntegerValue(m), "second": expr.IntegerValue(s), "timezone": expr.StringValue(zone)}
			return fcase{args: args(m0), want: expr.DateTimeValue{T: time.Date(d.Year, time.Month(d.Month), d.Day, h, m, s, 0, loc)}}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}}}
	t["duration"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			d, h, m, s := r.IntN(40), r.IntN(30), r.IntN(60), r.IntN(60)
			if r.IntN(2) == 0 {
				y, mo := r.IntN(5), r.IntN(12)
				text := fmt.Sprintf("P%dY%dM%dDT%dH%dM%dS", y, mo, d, h, m, s)
				return fcase{args: args(expr.StringValue(text)), want: expr.NewDuration(int64(y*12+mo), int64(d), int64(h*3600+m*60+s), 0)}
			}
			m0 := expr.MapValue{"days": expr.IntegerValue(d), "hours": expr.IntegerValue(h), "minutes": expr.IntegerValue(m), "seconds": expr.IntegerValue(s)}
			return fcase{args: args(m0), want: expr.NewDuration(0, int64(d), int64(h*3600+m*60+s), 0)}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.BoolValue(true)}}}
	nonTemporal := [][]expr.Value{
		{expr.IntegerValue(1), expr.IntegerValue(2)},
		{expr.StringValue("2018-01-01"), expr.DateValue{Year: 2018, Month: 1, Day: 1}},
		{expr.DateValue{Year: 2018, Month: 1, Day: 1}, expr.NewDuration(1, 0, 0, 0)},
		{expr.NewLocalTime(1, 0, 0, 0), expr.BoolValue(true)},
	}
	t["duration.between"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			a, b := anyDate(r), anyDate(r)
			return fcase{args: args(a, b), check: func(v expr.Value) error {
				d, ok := v.(expr.DurationValue)
				if !ok {
					return fmt.Errorf("kind %v", v.Kind())
				}
				// a plus the duration (months clamped, then days) is b; the
				// day part is under a month and agrees in sign with months.
				end := plusMonths(dateTime(a), int(d.Months)).AddDate(0, 0, int(d.Days))
				if dateOf(end) != b || d.Seconds != 0 || d.Nanos != 0 || d.Days <= -31 || d.Days >= 31 || (d.Months > 0 && d.Days < 0) || (d.Months < 0 && d.Days > 0) {
					return fmt.Errorf("duration.between(%v, %v) = %+v", a, b, d)
				}
				return nil
			}}
		})
	}, nullPos: []int{0, 1}, wrong: nonTemporal}
	t["duration.inmonths"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			a, b := genDate(r), genDate(r)
			between, _ := funcs.DefaultRegistry.Resolve("duration.between")
			bv, err := between([]expr.Value{a, b})
			if err != nil {
				return fcase{args: args(a, b), wantErr: true}
			}
			return fcase{args: args(a, b), want: expr.NewDuration(bv.(expr.DurationValue).Months, 0, 0, 0)}
		})
	}, nullPos: []int{0, 1}, wrong: nonTemporal}
	t["duration.indays"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			a, b := genDate(r), genDate(r)
			return fcase{args: args(a, b), want: expr.NewDuration(0, epochDays(b)-epochDays(a), 0, 0)}
		})
	}, nullPos: []int{0, 1}, wrong: nonTemporal}
	t["duration.inseconds"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			a, b := genDate(r), genDate(r)
			return fcase{args: args(a, b), want: expr.NewDuration(0, 0, (epochDays(b)-epochDays(a))*86400, 0)}
		})
	}, nullPos: []int{0, 1}, wrong: nonTemporal}
	dateUnits := []string{"millennium", "century", "decade", "year", "quarter", "month", "week", "day"}
	t["date.truncate"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			d := genDate(r)
			u := dateUnits[r.IntN(len(dateUnits))]
			return fcase{args: args(expr.StringValue(u), d), want: dateOf(truncateDate(u, dateTime(d)))}
		})
	}, nullPos: []int{1}, wrong: [][]expr.Value{{expr.StringValue("day"), expr.IntegerValue(1)}}}
	timeUnits := []struct {
		name string
		d    time.Duration
	}{{"hour", time.Hour}, {"minute", time.Minute}, {"second", time.Second}, {"millisecond", time.Millisecond}, {"microsecond", time.Microsecond}}
	t["datetime.truncate"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			dt := genDateTime(r)
			if r.IntN(2) == 0 {
				u := dateUnits[r.IntN(len(dateUnits))]
				day := truncateDate(u, time.Date(dt.T.Year(), dt.T.Month(), dt.T.Day(), 0, 0, 0, 0, time.UTC))
				return fcase{args: args(expr.StringValue(u), dt), want: expr.DateTimeValue{T: time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, dt.T.Location())}}
			}
			u := timeUnits[r.IntN(len(timeUnits))]
			wall := time.Date(dt.T.Year(), dt.T.Month(), dt.T.Day(), dt.T.Hour(), dt.T.Minute(), dt.T.Second(), dt.T.Nanosecond(), time.UTC).Truncate(u.d)
			return fcase{args: args(expr.StringValue(u.name), dt), want: expr.DateTimeValue{T: time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), dt.T.Location())}}
		})
	}, nullPos: []int{1}, wrong: [][]expr.Value{{expr.StringValue("day"), expr.IntegerValue(1)}}}
	t["localdatetime.truncate"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			ldt := genLocalDateTime(r)
			u := timeUnits[r.IntN(len(timeUnits))]
			w := ldt.T.Truncate(u.d)
			return fcase{args: args(expr.StringValue(u.name), ldt), want: expr.NewLocalDateTime(w.Year(), int(w.Month()), w.Day(), w.Hour(), w.Minute(), w.Second(), w.Nanosecond())}
		})
	}, nullPos: []int{1}, wrong: [][]expr.Value{{expr.StringValue("day"), expr.IntegerValue(1)}}}
	t["localtime.truncate"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			lt := genLocalTime(r)
			u := timeUnits[r.IntN(len(timeUnits))]
			return fcase{args: args(expr.StringValue(u.name), lt), want: expr.LocalTimeValue{Nanos: lt.Nanos - lt.Nanos%int64(u.d)}}
		})
	}, nullPos: []int{1}, wrong: [][]expr.Value{{expr.StringValue("hour"), expr.IntegerValue(1)}}}
	t["time.truncate"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			tv := genTime(r)
			u := timeUnits[r.IntN(len(timeUnits))]
			return fcase{args: args(expr.StringValue(u.name), tv), want: expr.TimeValue{Nanos: tv.Nanos - tv.Nanos%int64(u.d), OffsetSec: tv.OffsetSec}}
		})
	}, nullPos: []int{1}, wrong: [][]expr.Value{{expr.StringValue("hour"), expr.IntegerValue(1)}}}
	t["datetime.fromepoch"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			s, ns := randgen.Int64(r, -1e10, 1e10), int64(r.IntN(1_000_000_000))
			return fcase{args: ints(s, ns), want: expr.DateTimeValue{T: time.Unix(s, ns).UTC()}}
		})
	}, nullPos: []int{0, 1}, wrong: [][]expr.Value{{expr.StringValue("1"), expr.IntegerValue(0)}}}
	t["datetime.fromepochmillis"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			ms := randgen.Int64(r, -1e13, 1e13)
			return fcase{args: ints(ms), want: expr.DateTimeValue{T: time.UnixMilli(ms).UTC()}}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.StringValue("1")}}}
	for _, base := range []struct {
		name string
		kind expr.Kind
	}{{"date", expr.DateValue{}.Kind()}, {"localtime", expr.LocalTimeValue{}.Kind()}, {"time", expr.TimeValue{}.Kind()},
		{"localdatetime", expr.LocalDateTimeValue{}.Kind()}, {"datetime", expr.DateTimeValue{}.Kind()}} {
		for _, clock := range []string{"transaction", "statement", "realtime"} {
			t[base.name+"."+clock] = clockRow(base.kind)
		}
	}

}

// addSpatial adds the rows of the spatial functions.
func addSpatial(t map[string]fnRow) {
	t["point"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			p := genPoint(r)
			switch p.SRID {
			case 7203:
				return fcase{args: args(expr.MapValue{"x": expr.FloatValue(p.X), "y": expr.FloatValue(p.Y)}), want: p}
			case 9157:
				return fcase{args: args(expr.MapValue{"x": expr.FloatValue(p.X), "y": expr.FloatValue(p.Y), "z": expr.FloatValue(p.Z)}), want: p}
			}
			if r.IntN(4) == 0 {
				return fcase{args: args(expr.MapValue{"longitude": expr.FloatValue(p.X), "latitude": expr.Null}), want: expr.Null}
			}
			return fcase{args: args(expr.MapValue{"longitude": expr.FloatValue(p.X), "latitude": expr.FloatValue(p.Y)}), want: p}
		})
	}, nullPos: []int{0}, wrong: [][]expr.Value{{expr.IntegerValue(1)}}}
	distance := fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			a, b := genPoint(r), genPoint(r)
			if a.SRID != b.SRID {
				return fcase{args: args(a, b), want: expr.Null}
			}
			switch a.SRID {
			case 7203:
				return fcase{args: args(a, b), want: expr.FloatValue(math.Sqrt((a.X-b.X)*(a.X-b.X) + (a.Y-b.Y)*(a.Y-b.Y))), tol: 1e-12}
			case 9157:
				return fcase{args: args(a, b), want: expr.FloatValue(math.Sqrt((a.X-b.X)*(a.X-b.X) + (a.Y-b.Y)*(a.Y-b.Y) + (a.Z-b.Z)*(a.Z-b.Z))), tol: 1e-12}
			}
			// Haversine on a sphere of radius 6 378 140 m (cypher/funcs
			// spatial.go, the value that reproduces the Neo4j manual's
			// examples).
			const rad, earth = math.Pi / 180, 6378140.0
			lat1, lat2 := a.Y*rad, b.Y*rad
			dlat, dlon := (b.Y-a.Y)*rad, (b.X-a.X)*rad
			h := math.Sin(dlat/2)*math.Sin(dlat/2) + math.Cos(lat1)*math.Cos(lat2)*math.Sin(dlon/2)*math.Sin(dlon/2)
			return fcase{args: args(a, b), want: expr.FloatValue(2 * earth * math.Asin(math.Sqrt(h))), tol: 1e-8}
		})
	}, nullPos: []int{0, 1}, wrong: [][]expr.Value{{expr.IntegerValue(1), expr.IntegerValue(2)}}}
	t["distance"] = distance
	t["point.distance"] = distance
	t["point.withinbbox"] = fnRow{cases: func(r *rand.Rand) []fcase {
		return repeat(r, fnIterations, func(r *rand.Rand) fcase {
			p := expr.PointValue{SRID: 7203, X: float64(r.IntN(21) - 10), Y: float64(r.IntN(21) - 10)}
			ll := expr.PointValue{SRID: 7203, X: float64(r.IntN(21) - 15), Y: float64(r.IntN(21) - 15)}
			ur := expr.PointValue{SRID: 7203, X: ll.X + float64(r.IntN(15)), Y: ll.Y + float64(r.IntN(15))}
			in := p.X >= ll.X && p.X <= ur.X && p.Y >= ll.Y && p.Y <= ur.Y
			return fcase{args: args(p, ll, ur), want: expr.BoolValue(in)}
		})
	}, nullPos: []int{0, 1, 2}, wrong: [][]expr.Value{{expr.IntegerValue(1), expr.IntegerValue(2), expr.IntegerValue(3)}}}
}

// listOf draws a list of up to four scalars or nulls.
func listOf(r *rand.Rand) expr.ListValue {
	l := make(expr.ListValue, r.IntN(5))
	for i := range l {
		l[i] = genScalar(r)
	}
	return l
}

// registeredNames returns every name of funcs.DefaultRegistry. The registry
// has no enumeration API; the test reads its unexported map through
// reflection, read-only (reflect.Value.MapKeys and String on an unexported
// field do not need Interface), so a function registered later cannot escape
// the coverage check.
func registeredNames(t *testing.T) []string {
	t.Helper()
	m := reflect.ValueOf(funcs.DefaultRegistry).Elem().FieldByName("fns")
	if !m.IsValid() || m.Kind() != reflect.Map {
		t.Fatalf("funcs.Registry has no map field fns: the coverage check must be updated")
	}
	keys := m.MapKeys()
	names := make([]string, 0, len(keys))
	for _, k := range keys {
		names = append(names, k.String())
	}
	slices.Sort(names)
	return names
}

// TestRegistryCoverage fails for any registered function without a row, and
// for any row naming no registered function.
func TestRegistryCoverage(t *testing.T) {
	testfw.Begin(t)
	names := registeredNames(t)
	table := functionTable()
	var untested []string
	for _, n := range names {
		if _, ok := table[n]; !ok {
			untested = append(untested, n)
		}
	}
	var stale []string
	for n := range table {
		if !slices.Contains(names, n) {
			stale = append(stale, n)
		}
	}
	slices.Sort(stale)
	if len(untested) > 0 || len(stale) > 0 {
		t.Fatalf("%d registered functions without a row: %v; %d rows naming no function: %v", len(untested), untested, len(stale), stale)
	}
	t.Logf("%d registered functions, every one with a row", len(names))
}

// typedErr reports a typed Cypher error: a *funcs.TypeError, an
// *funcs.ArityError or an *expr.EvalError.
func typedErr(err error) bool {
	var te *funcs.TypeError
	var ae *funcs.ArityError
	var ee *expr.EvalError
	return errors.As(err, &te) || errors.As(err, &ae) || errors.As(err, &ee)
}

func callString(name string, a []expr.Value) string {
	parts := make([]string, len(a))
	for i, x := range a {
		parts[i] = render(x)
	}
	return name + "(" + strings.Join(parts, ", ") + ")"
}

// verify checks one call; it returns "" when the outcome is correct.
func verify(fn expr.BuiltinFn, name string, c fcase) string {
	got, err := fn(c.args)
	call := callString(name, c.args)
	switch {
	case c.wantErr:
		if err == nil {
			return fmt.Sprintf("%s = %s, want an error", call, render(got))
		}
		if !typedErr(err) {
			return fmt.Sprintf("%s failed with %T %v, not a typed Cypher error", call, err, err)
		}
		return ""
	case err != nil:
		return fmt.Sprintf("%s failed: %v", call, err)
	case c.check != nil:
		if cerr := c.check(got); cerr != nil {
			return fmt.Sprintf("%s: %v", call, cerr)
		}
		return ""
	}
	if c.sorted {
		if l, ok := got.(expr.ListValue); ok {
			got = sortedList(l)
		}
		if l, ok := c.want.(expr.ListValue); ok {
			c.want = sortedList(l)
		}
	}
	if !sameTemporal(c.want, got) && !sameValue(c.want, got, c.tol) {
		return fmt.Sprintf("%s = %s, want %s", call, render(got), render(c.want))
	}
	return ""
}

func sortedList(l expr.ListValue) expr.ListValue {
	out := slices.Clone(l)
	slices.SortFunc(out, func(a, b expr.Value) int { return strings.Compare(render(a), render(b)) })
	return out
}

// sameTemporal compares two datetimes by instant and UTC offset, the zone's
// name aside.
func sameTemporal(want, got expr.Value) bool {
	w, wok := want.(expr.DateTimeValue)
	g, gok := got.(expr.DateTimeValue)
	if !wok || !gok {
		return false
	}
	_, wo := w.T.Zone()
	_, gofs := g.T.Zone()
	return w.T.Equal(g.T) && wo == gofs
}

// TestScalarFunctions checks every registered function against its row:
// drawn calls against the reference, null propagation and wrong argument
// types. Calls a known departure matches run under testfw.AwaitsFix.
func TestScalarFunctions(t *testing.T) {
	env := testfw.Begin(t)
	table := functionTable()
	names := registeredNames(t)
	for _, name := range names {
		row, ok := table[name]
		if !ok {
			continue // TestRegistryCoverage reports it
		}
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			fn, ok := funcs.DefaultRegistry.Resolve(name)
			if !ok {
				t.Fatalf("%s does not resolve", name)
			}
			cases := row.cases(env.Fork())
			awaiting := map[string][]fcase{}
			var sample []expr.Value
			for _, c := range cases {
				if k, ok := matchKnown(row.known, c.args); ok {
					awaiting[k] = append(awaiting[k], c)
					continue
				}
				if msg := verify(fn, name, c); msg != "" {
					t.Error(msg)
				}
				if sample == nil && !c.wantErr && c.check == nil {
					sample = c.args
				}
			}
			for _, pos := range row.nullPos {
				if sample == nil || pos >= len(sample) {
					break
				}
				a := slices.Clone(sample)
				a[pos] = expr.Null
				if _, ok := matchKnown(row.known, a); ok {
					continue
				}
				if msg := verify(fn, name, fcase{args: a, want: expr.Null}); msg != "" {
					t.Errorf("null at argument %d: %s", pos, msg)
				}
			}
			for _, a := range row.wrong {
				if k, ok := matchKnown(row.known, a); ok {
					awaiting[k] = append(awaiting[k], fcase{args: a, wantErr: true})
					continue
				}
				if msg := verify(fn, name, fcase{args: a, wantErr: true}); msg != "" {
					t.Errorf("wrong argument type: %s", msg)
				}
			}
			for ref, cs := range awaiting {
				t.Run("awaits", func(t *testing.T) {
					testfw.AwaitsFix(t, ref)
					for _, c := range cs {
						if msg := verify(fn, name, c); msg != "" {
							t.Error(msg)
						}
					}
				})
			}
		})
	}
}

func matchKnown(ks []known, a []expr.Value) (string, bool) {
	for _, k := range ks {
		if len(a) > 0 && k.match(a) {
			return k.ref, true
		}
	}
	return "", false
}

// TestKeysDeterministic pins rmp #3788: keys() of one map, node or relationship
// returns its keys in ascending byte order on every call (openCypher leaves the
// order unspecified, not variable), and a map renders its entries in that order.
func TestKeysDeterministic(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	fn, _ := funcs.DefaultRegistry.Resolve("keys")
	for range testfw.AtLeast(r, 20) {
		m := expr.MapValue{}
		for range 5 + r.IntN(10) {
			m[genString(r)] = expr.IntegerValue(genInt(r))
		}
		want := make(expr.ListValue, 0, len(m))
		for _, k := range slices.Sorted(maps.Keys(m)) {
			want = append(want, expr.StringValue(k))
		}
		for _, v := range []expr.Value{m, expr.NodeValue{ID: 1, Properties: m}, expr.RelationshipValue{ID: 1, Properties: m}} {
			for range 5 {
				got, err := fn([]expr.Value{v})
				if err != nil {
					t.Fatal(err)
				}
				if render(got) != render(want) {
					t.Fatalf("keys(%s) = %s, want %s", v, render(got), render(want))
				}
			}
		}
		if a, b := m.String(), maps.Clone(m).String(); a != b {
			t.Fatalf("one map renders as %s and as %s", a, b)
		}
	}
}

// anyDate draws a date of years 1 to 9999 with every day of the month.
func anyDate(r *rand.Rand) expr.DateValue {
	return dateOf(time.Date(1+r.IntN(9999), 1, 1+r.IntN(365), 0, 0, 0, 0, time.UTC))
}

// TestDurationBetweenInverse pins rmp #3786: first + duration.between(first,
// second) = second, for dates, local datetimes and datetimes, in both orders. The
// addition is GoGraph's own (rmp #3794) and, for the first two, java.time's as
// well. Every component has the interval's sign, except across a change of offset.
// Half of the pairs lie within a quarter of each other, where the month ends
// decide.
func TestDurationBetweenInverse(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	fn, _ := funcs.DefaultRegistry.Resolve("duration.between")
	between := func(a, b expr.Value) expr.DurationValue {
		t.Helper()
		v, err := fn([]expr.Value{a, b})
		if err != nil {
			t.Fatal(err)
		}
		return v.(expr.DurationValue)
	}
	// plus is java.time's addition, the reference: months clamp to the last day
	// of the month, then days, then the time part.
	plus := func(t time.Time, d expr.DurationValue) time.Time {
		tod := t.Sub(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC))
		day := plusMonths(t, int(d.Months)).AddDate(0, 0, int(d.Days))
		return day.Add(tod + time.Duration(d.Seconds)*time.Second + time.Duration(d.Nanos))
	}
	// sign checks that no component of d runs against dir. NewDuration keeps
	// Nanos in [0, 1e9), so the time part is judged as a whole.
	sign := func(dir int, d expr.DurationValue) bool {
		secs := float64(d.Seconds) + float64(d.Nanos)/1e9
		s := float64(dir)
		return float64(d.Months)*s >= 0 && float64(d.Days)*s >= 0 && secs*s >= 0 && math.Abs(secs) < 86400
	}
	check := func(a, b expr.DateValue) {
		t.Helper()
		d := between(a, b)
		if got := expr.AddDurationToDate(a, d); got != b || dateOf(plus(dateTime(a), d)) != b || !sign(dateTime(b).Compare(dateTime(a)), d) {
			t.Errorf("duration.between(%v, %v) = %v; first + result = %v", a, b, d, got)
		}
	}
	check(expr.DateValue{Year: 2018, Month: 3, Day: 11}, expr.DateValue{Year: 2016, Month: 6, Day: 24})
	check(expr.DateValue{Year: 2018, Month: 1, Day: 31}, expr.DateValue{Year: 2018, Month: 3, Day: 1})
	if got, want := between(expr.DateValue{Year: 2018, Month: 3, Day: 11}, expr.DateValue{Year: 2016, Month: 6, Day: 24}), expr.NewDuration(-20, -17, 0, 0); got != want {
		t.Errorf("duration.between(2018-03-11, 2016-06-24) = %v, want %v (Neo4j)", got, want)
	}
	zones := []*time.Location{time.UTC, time.FixedZone("", 5*3600), time.FixedZone("", -9*3600-1800)}
	named := []string{"Europe/Lisbon", "America/New_York", "Australia/Sydney"}
	zones = slices.Grow(zones, len(named))
	for _, name := range named {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Fatalf("load %s: %v (ZONEINFO)", name, err)
		}
		zones = append(zones, loc)
	}
	for range testfw.AtLeast(r, 1000) {
		a, b := anyDate(r), anyDate(r)
		if r.IntN(2) == 0 {
			b = dateOf(dateTime(a).AddDate(0, 0, r.IntN(181)-90))
		}
		check(a, b)
		check(b, a)

		x := expr.NewLocalDateTime(a.Year, a.Month, a.Day, r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1_000_000_000))
		y := expr.NewLocalDateTime(b.Year, b.Month, b.Day, r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1_000_000_000))
		for _, p := range [][2]expr.LocalDateTimeValue{{x, y}, {y, x}} {
			d := between(p[0], p[1])
			if got := expr.AddDurationToLocalDateTime(p[0], d).T; !got.Equal(p[1].T) || !plus(p[0].T, d).Equal(p[1].T) || !sign(p[1].T.Compare(p[0].T), d) {
				t.Errorf("duration.between(%v, %v) = %v; first + result = %v", p[0], p[1], d, got)
			}
		}

		// DateTimes in the same or different zones, daylight-saving ones
		// included: the result is counted in the zone of the first (rmp #3795).
		zoned := func(l expr.LocalDateTimeValue) expr.DateTimeValue {
			t := l.T
			return expr.DateTimeValue{T: time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), testfw.Pick(r, zones))}
		}
		zx, zy := zoned(x), zoned(y)
		for _, p := range [][2]expr.DateTimeValue{{zx, zy}, {zy, zx}} {
			d := between(p[0], p[1])
			if got := expr.AddDurationToDateTime(p[0], d); !got.T.Equal(p[1].T) {
				t.Errorf("duration.between(%v, %v) = %v; first + result = %v", p[0], p[1], d, got)
			}
		}
	}
}
