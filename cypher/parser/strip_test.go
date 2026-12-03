package parser

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// TestStripLiterals_HoistsAndCollapses is the property the change exists for:
// two queries differing ONLY in a hoisted literal must produce the same
// rewritten text, because that text is the plan-cache key.
func TestStripLiterals_HoistsAndCollapses(t *testing.T) {
	for _, pair := range [][2]string{
		{`MATCH (p:Person {sid: 'p00000042'}) RETURN p.name AS name`, `MATCH (p:Person {sid: 'p00000099'}) RETURN p.name AS name`},
		{`MATCH (n:Account {id: 42}) RETURN n.id`, `MATCH (n:Account {id: 9223372036854775807}) RETURN n.id`},
	} {
		a, pa, oka := StripLiterals(pair[0])
		b, pb, okb := StripLiterals(pair[1])
		if !oka || !okb {
			t.Fatalf("expected both to be hoisted, got ok=%v and %v", oka, okb)
		}
		if a != b {
			t.Fatalf("rewritten texts differ, so they would not share a cache entry:\n  %q\n  %q", a, b)
		}
		if len(pa) != 1 || len(pb) != 1 || pa[0] == pb[0] {
			t.Fatalf("values not carried through: %+v / %+v", pa, pb)
		}
	}
	_, p, _ := StripLiterals(`MATCH (n {sid: 'p1', id: 7}) RETURN n`)
	if len(p) != 2 || p[0] != (AutoParam{Name: AutoParamPrefix + "s0", Str: "p1", Kind: AutoString}) ||
		p[1] != (AutoParam{Name: AutoParamPrefix + "i1", Int: 7, Kind: AutoInteger}) {
		t.Fatalf("got %+v", p)
	}
	if !IsAutoParam(p[0].Name) || !IsAutoParam(p[1].Name) {
		t.Error("IsAutoParam does not recognise a name StripLiterals produced")
	}
	if IsAutoParam("sid") {
		t.Error("IsAutoParam claims an ordinary user parameter is an auto one")
	}
}

// TestStripLiterals_KindIsPartOfTheText pins design §3.1: a string and an
// integer in the same position never produce the same key.
func TestStripLiterals_KindIsPartOfTheText(t *testing.T) {
	a, _, _ := StripLiterals(`MATCH (n {id: 1}) RETURN n`)
	b, _, _ := StripLiterals(`MATCH (n {id: '1'}) RETURN n`)
	if a == b {
		t.Fatalf("an integer and a string literal share the key %q", a)
	}
}

// TestStripLiterals_RewrittenTextParses is the safety net, over the shapes the
// scanner is most likely to get wrong.
func TestStripLiterals_RewrittenTextParses(t *testing.T) {
	for _, q := range []string{
		`MATCH (p:Person {sid: 'x'}) RETURN p.name AS name`,
		`MATCH (n) WHERE n.a = 'x' AND n.b = "y" RETURN n`,
		`MATCH (n) WHERE n.s = 'it\'s' RETURN n`,
		`MATCH (n) WHERE n.s = "a\"b" RETURN n`,
		`MATCH (n) WHERE n.s = 'a' RETURN n // trailing 'comment'`,
		`MATCH (n) WHERE n.s = 'a' /* a 'block' comment */ RETURN n`,
		"MATCH (n) WHERE n.`odd prop` = 'a' RETURN n",
		`MATCH (n) WHERE n.s IN ['a', 'b', 'c'] RETURN n`,
		`MATCH (n) WHERE n.s = '' RETURN n`,
		`MATCH (n) WHERE n.s = 'unicode é' RETURN n`,
		`MATCH (a:P {k: 'x'})-[:R]->(b:P {k: 'y'}) RETURN a.k AS k`,
		`MATCH (n:Account {id: 1}) RETURN n.id`,
		`MATCH (n) WHERE n.age > 40 AND n.age <= 0 RETURN n`,
		`MATCH (n) WHERE n.id IN [1, 2, 3] RETURN n`,
		`MATCH (a {id: 1})-[r:T*1..3 {w: 2}]->(b {id: 3}) RETURN b`,
	} {
		stripped, params, ok := StripLiterals(q)
		if !ok {
			t.Errorf("nothing hoisted from %s", q)
			continue
		}
		if _, err := Parse(stripped); err != nil {
			t.Errorf("rewritten text does not parse\n  original: %s\n  rewritten: %s\n  params: %v\n  err: %v",
				q, stripped, params, err)
		}
	}
}

// TestStripLiterals_LeavesUnsafePositionsAlone pins every position the scanner
// itself must skip (design §2.2): clauses other than MATCH and WHERE, comments,
// backticks, and every integer form or neighbour the parser reads differently.
func TestStripLiterals_LeavesUnsafePositionsAlone(t *testing.T) {
	for _, tc := range []struct{ name, q string }{
		{"S3 projection names the column after its text", `RETURN 'x'`},
		{"S4 projection after WITH", `MATCH (n) WITH 'x' AS v RETURN v`},
		{"S4 procedure argument", `CALL test.my.proc('Stefan', 1) YIELD c RETURN c`},
		{"S4 map literal fed to SET +=", `MATCH (n) SET n += {name: 'bar', n: 1} RETURN n`},
		{"S4 ON CREATE SET", `MERGE (n:L {k: 'a'}) ON CREATE SET n.v = 'b'`},
		{"S4 CREATE", `CREATE (n:L {k: 'a', v: 1})`},
		{"S4 UNWIND", `UNWIND [1, 2] AS x RETURN x`},
		{"S5 SKIP and LIMIT", `MATCH (n) RETURN n SKIP 5 LIMIT 10`},
		{"S6 variable-length bounds", `MATCH (a)-[r*1..3]->(b) RETURN count(r) AS c`},
		{"S6 spaced bounds", `MATCH (a)-[r* 2 .. 4]->(b) RETURN count(r) AS c`},
		{"S6 fixed length", `MATCH (a)-[*2]->(b) RETURN b`},
		{"S7 quantifier", `MATCH ((a)-->(b)){1,3} RETURN b`},
		{"S7 fixed quantifier", `MATCH ((a)-->(b)){2} RETURN b`},
		{"S14 negative", `MATCH (n) WHERE n.x = -5 RETURN n`},
		{"S14 glued negative", `MATCH (n) WHERE n.x=-5 RETURN n`},
		{"S14 unary plus", `MATCH (n) WHERE n.x = +5 RETURN n`},
		{"S15 float", `MATCH (n) WHERE n.f = 1.5 RETURN n`},
		{"S15 leading-dot float", `MATCH (n) WHERE n.f = .5 RETURN n`},
		{"S15 exponent", `MATCH (n) WHERE n.f = 1e3 RETURN n`},
		{"S15 hex", `MATCH (n) WHERE n.h = 0x1f RETURN n`},
		{"S15 octal", `MATCH (n) WHERE n.h = 0o17 RETURN n`},
		{"S15 leading zero", `MATCH (n) WHERE n.h = 017 RETURN n`},
		{"S15 separated", `MATCH (n) WHERE n.h = 1_000 RETURN n`},
		{"S15 suffixed", `MATCH (n) WHERE n.h = 1f RETURN n`},
		{"S15 overflow", `MATCH (n) WHERE n.h = 9223372036854775808 RETURN n`},
		{"numeric parameter", `MATCH (n) WHERE n.h = $0 RETURN n`},
		{"digits inside identifiers", `MATCH (n1:L2) WHERE n1.p3 = n1.q4 RETURN n1`},
		{"digits glued after non-ASCII", `MATCH (n) WHERE n.é1 = n.x RETURN n`},
		{"a string inside a comment is not a literal", `MATCH (n) RETURN n // 'not a literal' 1`},
		{"a string inside a block comment is not a literal", `MATCH (n) /* 'no' 1 */ RETURN n`},
		{"a backtick identifier is not a string", "MATCH (n) RETURN n.`a 'quoted' 1 name` AS x"},
		{"reserved prefix already present", "MATCH (n) WHERE n.x = $`  auto_s0` AND n.y = 'a' RETURN n"},
		{"reserved prefix inside a string", "MATCH (n) WHERE n.x = '  auto_' RETURN n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if stripped, params, ok := StripLiterals(tc.q); ok {
				t.Errorf("hoisted a literal it must leave alone:\n  %s\n  -> %s\n  params %v",
					tc.q, stripped, params)
			}
		})
	}
}

// TestStripLiterals_IntegerValueIdentity proves an extracted integer carries the
// exact value the parser gives the raw literal at the same position.
func TestStripLiterals_IntegerValueIdentity(t *testing.T) {
	for _, lit := range []string{"0", "1", "7", "42", "1000000", "9223372036854775807"} {
		q := "MATCH (n) WHERE n.x = " + lit + " RETURN n"
		_, params, ok := StripLiterals(q)
		if !ok || len(params) != 1 {
			t.Fatalf("%s: not hoisted", lit)
		}
		raw, err := Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		var got *ast.IntLiteral
		for nd := range ast.Walk(raw) {
			if il, isInt := nd.(*ast.IntLiteral); isInt {
				got = il
			}
		}
		if got == nil || got.Value != params[0].Int || params[0].Kind != AutoInteger {
			t.Fatalf("%s: parser %+v, scanner %+v", lit, got, params[0])
		}
	}
}

// FuzzStripLiteralsValueIdentity extends the identity to arbitrary text in an
// admitted position: whenever the engine would SHARE the rewrite (it parses and
// the gate admits it), every hoisted integer must be an integer the parser reads
// in the raw query.
func FuzzStripLiteralsValueIdentity(f *testing.F) {
	for _, s := range []string{"0", "1", "42", "9223372036854775807", "9223372036854775808", "-1", "01", "1.5", "1:0", "!0"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, lit string) {
		if strings.ContainsAny(lit, "\n\r`'\"/") || len(lit) > 40 {
			return
		}
		q := "MATCH (n) WHERE n.x = " + lit + " RETURN n"
		stripped, params, ok := StripLiterals(q)
		if !ok {
			return
		}
		sq, err := Parse(stripped)
		if err != nil || !AutoParamsAdmitted(sq, stripped) {
			return // the engine keys this shape on its raw text: no claim
		}
		raw, err := Parse(q)
		if err != nil {
			t.Fatalf("admitted a rewrite of a query that does not parse: %q -> %q", q, stripped)
		}
		var ints []int64
		for nd := range ast.Walk(raw) {
			if il, isInt := nd.(*ast.IntLiteral); isInt {
				ints = append(ints, il.Value)
			}
		}
		for _, p := range params {
			if p.Kind != AutoInteger {
				continue
			}
			found := false
			for _, v := range ints {
				if v == p.Int {
					found = true
				}
			}
			if !found {
				t.Fatalf("%q: hoisted %d, parser saw %v", q, p.Int, ints)
			}
		}
	})
}

// TestStripLiterals_UnterminatedStringIsRefused covers the one input where the
// scanner cannot know where a literal ends.
func TestStripLiterals_UnterminatedStringIsRefused(t *testing.T) {
	q := `MATCH (n) WHERE n.s = 'unterminated RETURN n`
	stripped, _, ok := StripLiterals(q)
	if ok {
		t.Fatalf("rewrote a query with an unterminated string: %s", stripped)
	}
	if stripped != q {
		t.Fatalf("returned a modified query while refusing: %q", stripped)
	}
}

// TestStripLiterals_PreservesEverythingElseByteForByte proves the rewrite only
// replaces the spans it identified.
func TestStripLiterals_PreservesEverythingElseByteForByte(t *testing.T) {
	q := "match  (n)\n  where n.a = 'v' and n.b=3  // keep 'this' 4\n  return n"
	stripped, _, ok := StripLiterals(q)
	if !ok {
		t.Fatal("expected the literals to be hoisted")
	}
	want := "match  (n)\n  where n.a = $`" + AutoParamPrefix + "s0` and n.b=$`" + AutoParamPrefix +
		"i1`  // keep 'this' 4\n  return n"
	if stripped != want {
		t.Fatalf("surrounding text was not preserved:\n got %q\nwant %q", stripped, want)
	}
}

// TestStripLiterals_MultipleLiteralsGetDistinctNames guards the obvious way to
// break a multi-literal query: reusing one parameter name for two values.
func TestStripLiterals_MultipleLiteralsGetDistinctNames(t *testing.T) {
	q := `MATCH (n) WHERE n.a = 'first' AND n.b = 'second' AND n.c = 3 RETURN n`
	stripped, params, ok := StripLiterals(q)
	if !ok {
		t.Fatal("expected hoisting")
	}
	if len(params) != 3 {
		t.Fatalf("got %d parameters, want 3: %v", len(params), params)
	}
	if params[0].Str != "first" || params[1].Str != "second" || params[2].Int != 3 ||
		params[0].Name == params[1].Name || params[1].Name == params[2].Name {
		t.Fatalf("values bound to the wrong names: %+v", params)
	}
	if _, err := Parse(stripped); err != nil {
		t.Fatalf("rewritten text does not parse: %v (%s)", err, stripped)
	}
}

// TestStripLiterals_NamesBeyondTheCache covers names past the precomputed table.
func TestStripLiterals_NamesBeyondTheCache(t *testing.T) {
	var b strings.Builder
	b.WriteString("MATCH (n) WHERE n.id IN [0")
	for i := 1; i < 3*autoNameCached; i++ {
		b.WriteString(", ")
		b.WriteString(strings.Repeat("1", 1+i%5))
	}
	b.WriteString("] RETURN n")
	_, params, ok := StripLiterals(b.String())
	if !ok || len(params) != 3*autoNameCached {
		t.Fatalf("hoisted %d", len(params))
	}
	seen := map[string]bool{}
	for i, p := range params {
		if seen[p.Name] || p.Name != autoParamName(AutoInteger, i) {
			t.Fatalf("param %d named %q", i, p.Name)
		}
		seen[p.Name] = true
	}
}

// TestStripLiterals_NothingToHoistIsRejectedFast pins the fast path that keeps a
// query with neither a quote nor a digit from paying for a scan.
func TestStripLiterals_NothingToHoistIsRejectedFast(t *testing.T) {
	q := `MATCH (p:Person {sid: $s}) RETURN p.name AS name`
	stripped, params, ok := StripLiterals(q)
	if ok || params != nil || stripped != q {
		t.Fatalf("the query must be returned unchanged: ok=%v stripped=%q", ok, stripped)
	}
	if n := testing.AllocsPerRun(100, func() { _, _, _ = StripLiterals(q) }); n != 0 {
		t.Fatalf("fast reject allocated %v times", n)
	}
}
