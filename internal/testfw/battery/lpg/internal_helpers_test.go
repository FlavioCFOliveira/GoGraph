package lpg_test

import (
	"errors"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalprop"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// ptCanon is the canonical name of each property-type base, in the canonical
// order of internal/proptype's documentation.
var ptCanon = []string{
	"BOOLEAN", "STRING", "INTEGER", "FLOAT", "DATE", "LOCAL TIME", "ZONED TIME",
	"LOCAL DATETIME", "ZONED DATETIME", "DURATION", "POINT",
}

// ptSpellings are the accepted spellings of each base (the Neo4j synonyms the
// package documents), indexed like ptCanon.
var ptSpellings = [][]string{
	{"BOOLEAN", "BOOL"},
	{"STRING", "VARCHAR"},
	{"INTEGER", "INT", "SIGNED INTEGER"},
	{"FLOAT"},
	{"DATE"},
	{"LOCAL TIME", "TIME WITHOUT TIME ZONE", "TIME WITHOUT TIMEZONE"},
	{"ZONED TIME", "TIME WITH TIME ZONE", "TIME WITH TIMEZONE"},
	{"LOCAL DATETIME", "TIMESTAMP WITHOUT TIME ZONE", "TIMESTAMP WITHOUT TIMEZONE"},
	{"ZONED DATETIME", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH TIMEZONE"},
	{"DURATION"},
	{"POINT"},
}

// ptBase returns the base of a scalar value, false for PropTime, PropBytes and
// lists, which have no property type.
func ptBase(v lpg.PropertyValue) (int, bool) {
	switch v.Kind() {
	case lpg.PropBool:
		return 0, true
	case lpg.PropString:
		return 1, true
	case lpg.PropInt64:
		return 2, true
	case lpg.PropFloat64:
		return 3, true
	case lpg.PropPoint:
		return 10, true
	case lpg.PropTemporal:
		tv, _ := v.Temporal()
		return map[lpg.TemporalKind]int{
			lpg.TemporalDate: 4, lpg.TemporalLocalTime: 5, lpg.TemporalTime: 6,
			lpg.TemporalLocalDateTime: 7, lpg.TemporalDateTime: 8, lpg.TemporalDuration: 9,
		}[tv.Kind], true
	}
	return 0, false
}

// mixCase returns s with each letter's case drawn at random and every space
// widened to one to three whitespace characters.
func mixCase(r *rand.Rand, s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c == ' ':
			b.WriteString(testfw.Pick(r, []string{" ", "  ", "\t", " \n "}))
		case r.IntN(2) == 0:
			b.WriteString(strings.ToLower(string(c)))
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// TestPropType: a random non-empty set of scalar and list members, written in
// random spellings, list forms (LIST<T NOT NULL>, ARRAY<T NOT NULL>, T NOT
// NULL LIST, T NOT NULL ARRAY), member order, duplicates, letter case,
// whitespace and an optional ANY<…> wrapper, parses to the Type whose String
// is the canonical text of the set and which String re-parses to; the
// documented non-property types are refused with ErrInvalidType; Accepts on
// random values equals the documented conformance rule.
func TestPropType(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for i := range testfw.AtLeast(r, 2000) {
		var scalars, lists uint16
		for scalars == 0 && lists == 0 {
			scalars = uint16(r.IntN(1 << len(ptCanon)))
			l1, l2 := r.IntN(1<<len(ptCanon)), r.IntN(1<<len(ptCanon))
			lists = uint16(l1 & l2) // two draws: lists are rarer than scalars
		}
		var members, canon []string
		for b := range ptCanon {
			if scalars&(1<<b) != 0 {
				canon = append(canon, ptCanon[b])
			}
		}
		for b := range ptCanon {
			if lists&(1<<b) != 0 {
				canon = append(canon, "LIST<"+ptCanon[b]+" NOT NULL>")
			}
		}
		for b := range ptCanon {
			for range 1 + r.IntN(2) { // a member may repeat
				name := testfw.Pick(r, ptSpellings[b])
				if scalars&(1<<b) != 0 {
					members = append(members, name)
				}
				if lists&(1<<b) != 0 {
					members = append(members, testfw.Pick(r, []string{
						"LIST<" + name + " NOT NULL>", "ARRAY<" + name + " NOT NULL>",
						name + " NOT NULL LIST", name + " NOT NULL ARRAY",
					}))
				}
			}
		}
		testfw.Shuffle(r, members)
		text := strings.Join(members, " | ")
		if r.IntN(4) == 0 {
			text = "ANY<" + text + ">"
		}
		text = mixCase(r, text)
		typ, err := proptype.Parse(text)
		if err != nil {
			t.Fatalf("type %d: Parse(%q): %v", i, text, err)
		}
		want := strings.Join(canon, " | ")
		if typ.String() != want {
			t.Fatalf("type %d: Parse(%q).String() = %q, want %q", i, text, typ.String(), want)
		}
		again, err := proptype.Parse(typ.String())
		if err != nil || again != typ {
			t.Fatalf("type %d: Parse(String()) of %q = %v, %v", i, want, again, err)
		}
		for range 10 {
			v := randgen.PropertyValue(r, nil, 16)
			if r.IntN(10) == 0 {
				v = lpg.PropertyValue{}
			}
			var accept bool
			switch {
			case v.Kind() == 0:
				accept = true
			case v.Kind() == lpg.PropList:
				elems, _ := v.List()
				if len(elems) == 0 {
					accept = lists != 0
					break
				}
				var set uint16
				ok := true
				for _, e := range elems {
					b, isScalar := ptBase(e)
					ok = ok && isScalar
					set |= 1 << b
				}
				accept = ok && set&(set-1) == 0 && lists&set != 0
			default:
				b, ok := ptBase(v)
				accept = ok && scalars&(1<<b) != 0
			}
			if got := typ.Accepts(v); got != accept {
				t.Fatalf("type %d %q: Accepts(%s) = %v, want %v", i, want, render(v), got, accept)
			}
		}
	}
	for _, bad := range []string{
		"", "ANY", "NOTHING", "NULL", "MAP", "NODE", "RELATIONSHIP", "PATH",
		"INTEGER NOT NULL", "LIST<INTEGER>", "LIST<LIST<INTEGER NOT NULL> NOT NULL>",
		"INTEGER |", "| INTEGER", "ANY<INTEGER", "INTEGER LIST", "LIST<ANY NOT NULL>",
		"TIME WITH", "TIMESTAMP ZONE", "INTEGER, FLOAT", "STRING STRING",
	} {
		if _, err := proptype.Parse(mixCase(r, bad)); !errors.Is(err, proptype.ErrInvalidType) {
			t.Fatalf("Parse(%q): %v, want ErrInvalidType", bad, err)
		}
	}
}

// TestTemporalPropRoundTrip: for valuesPerKind randgen temporals of each kind,
// and DateTimes in random zones of the slim database at their real offsets,
// FromExpr(ToExpr(t)) is t and Property(ToExpr(t)) is TemporalValue(t); a
// DateTime whose zone this build's database lacks keeps its instant and
// offset. Non-temporal Cypher values are refused. A fixed-offset zone name
// without a '/' (randgen draws "UTC") is outside the round trip: FromExpr keeps
// only IANA region names, as the expr renderer does.
func TestTemporalPropRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	zones := zoneNames(t)
	perKind := map[lpg.TemporalKind]int{}
	for n := 0; len(perKind) < 6 || minCount(perKind) < valuesPerKind; n++ {
		var tv lpg.Temporal
		if n%5 == 4 {
			zt, ok := zonedDateTime(t, r, testfw.Pick(r, zones))
			if !ok {
				continue
			}
			tv = zt
		} else {
			tv = randgen.Temporal(r)
		}
		if tv.Zone != "" && !strings.Contains(tv.Zone, "/") {
			continue
		}
		if tv.Kind == lpg.TemporalDate && (tv.Days > maxSecondsDays || tv.Days < -maxSecondsDays) {
			continue // TestTemporalPropDateBeyondSeconds (rmp #3665)
		}
		perKind[tv.Kind]++
		ev := temporalprop.ToExpr(tv)
		back, ok := temporalprop.FromExpr(ev)
		if !ok || back != tv {
			t.Fatalf("FromExpr(ToExpr(%+v)) = %+v, %v (expr %v)", tv, back, ok, ev)
		}
		pv, ok := temporalprop.Property(ev)
		if got, isT := pv.Temporal(); !ok || !isT || got != tv {
			t.Fatalf("Property(ToExpr(%+v)) = %s, %v", tv, render(pv), ok)
		}
	}
	for _, v := range []expr.Value{expr.IntegerValue(1), expr.StringValue("2020-01-01"), expr.Null, expr.ListValue{}, expr.BoolValue(true)} {
		if _, ok := temporalprop.FromExpr(v); ok {
			t.Fatalf("FromExpr(%v) converted a non-temporal", v)
		}
		if _, ok := temporalprop.Property(v); ok {
			t.Fatalf("Property(%v) converted a non-temporal", v)
		}
	}
}

// maxSecondsDays is the largest day count whose seconds fit an int64.
const maxSecondsDays = math.MaxInt64 / 86400

// TestTemporalPropDateBeyondSeconds: a valid Date whose day count exceeds
// maxSecondsDays round-trips through ToExpr and FromExpr.
func TestTemporalPropDateBeyondSeconds(t *testing.T) {
	testfw.Begin(t)
	for _, days := range []int64{maxSecondsDays + 1, -maxSecondsDays - 1, 11676842053506892, math.MaxInt64, math.MinInt64} {
		tv := lpg.Temporal{Kind: lpg.TemporalDate, Days: days}
		if !tv.Valid() {
			t.Fatalf("%+v is not Valid", tv)
		}
		if back, ok := temporalprop.FromExpr(temporalprop.ToExpr(tv)); !ok || back != tv {
			t.Errorf("FromExpr(ToExpr(%+v)) = %+v, %v", tv, back, ok)
		}
	}
}

// minCount returns the smallest count of m.
func minCount(m map[lpg.TemporalKind]int) int {
	lo := -1
	for _, c := range m {
		if lo < 0 || c < lo {
			lo = c
		}
	}
	return lo
}

// TestDerivedKey: a derived key says what it was made of, any other spelling of it says nothing, and it is
// no minted key.
func TestDerivedKey(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 2000) {
		d := synthkey.Derived{Store: randgen.Uint64(r, 0, ^uint64(0)), ID: randgen.Uint64(r, 0, 1<<56-1), Epoch: r.Uint32N(1 << 24)}
		k := d.String()
		if got, ok := synthkey.ParseDerived(k); !ok || got != d || len(k) != synthkey.DerivedLen {
			t.Fatalf("ParseDerived(%q) = %+v, %v; want %+v", k, got, ok, d)
		}
		if !strings.HasPrefix(k, synthkey.DerivedPrefix(d.Store)) || strings.HasPrefix(k, synthkey.DerivedPrefix(d.Store+1)) {
			t.Fatalf("the beginning of %q is not that of its store alone", k)
		}
		if _, ok := synthkey.Value(k); ok || !synthkey.Generated(k) || !synthkey.Is(k) {
			t.Fatalf("%q counts as minted, or not as generated", k)
		}
		i := r.IntN(len(k))
		c := byte(r.IntN(256))
		other := k[:i] + string([]byte{c}) + k[i+1:]
		if got, ok := synthkey.ParseDerived(other); ok && (got.String() != other || (got == d) != (other == k)) {
			t.Fatalf("ParseDerived(%q) = %+v, whose key is %q", other, got, got.String())
		}
	}
	k := synthkey.Derived{Store: 0xabcdef, ID: 0xabc, Epoch: 0xab}.String()
	for _, bad := range []string{"", k[1:], k[:len(k)-1], k + "0", strings.ToUpper(k), synthkey.Prefix + "n" + strings.ToUpper(k[len(synthkey.Prefix)+1:])} {
		if d, ok := synthkey.ParseDerived(bad); ok {
			t.Errorf("ParseDerived(%q) = %+v", bad, d)
		}
	}
	for _, minted := range []string{synthkey.Prefix + "1", synthkey.Prefix + synthkey.MergeInfix + "ff"} {
		if !synthkey.Generated(minted) {
			t.Errorf("Generated(%q) = false", minted)
		}
	}
	if synthkey.Generated("user") || synthkey.Generated(synthkey.Prefix+"user") {
		t.Error("a key of a program counts as generated")
	}
}

// TestSynthKey: a key minted as Prefix, an optional MergeInfix and the
// hexadecimal form of a random uint64 is Is and its Value is that number; a
// string without the prefix is not Is and has no Value; a prefixed key whose
// suffix is empty, not hexadecimal or wider than 64 bits has no Value.
func TestSynthKey(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 2000) {
		v := randgen.Uint64(r, 0, ^uint64(0))
		infix := testfw.Pick(r, []string{"", synthkey.MergeInfix})
		k := synthkey.Prefix + infix + strconv.FormatUint(v, 16)
		if !synthkey.Is(k) {
			t.Fatalf("Is(%q) = false", k)
		}
		if got, ok := synthkey.Value(k); !ok || got != v {
			t.Fatalf("Value(%q) = %d, %v; want %d", k, got, ok, v)
		}
		other := randgen.String(r, randgen.ASCII, 24)
		if !strings.HasPrefix(other, synthkey.Prefix) {
			if synthkey.Is(other) {
				t.Fatalf("Is(%q) = true", other)
			}
			if _, ok := synthkey.Value(other); ok {
				t.Fatalf("Value(%q) ok", other)
			}
		}
	}
	for _, bad := range []string{
		synthkey.Prefix, synthkey.Prefix + synthkey.MergeInfix, synthkey.Prefix + "xyz",
		synthkey.Prefix + "-1", synthkey.Prefix + "1" + strings.Repeat("0", 16),
		synthkey.Prefix + synthkey.MergeInfix + "g", synthkey.Prefix + " 1",
	} {
		if !synthkey.Is(bad) {
			t.Fatalf("Is(%q) = false for a prefixed key", bad)
		}
		if v, ok := synthkey.Value(bad); ok {
			t.Fatalf("Value(%q) = %d, ok", bad, v)
		}
	}
}
