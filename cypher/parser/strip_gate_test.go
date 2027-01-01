package parser

import "testing"

// TestAutoParamsAdmitted pins the AST gate of design §1.1: the admitted
// positions A1-A4 pass, and every suppressed position the scanner cannot see
// (S3, S8, S9, S10, S13, the COUNT exception of A2, a shared operand) refuses
// the shape.
func TestAutoParamsAdmitted(t *testing.T) {
	for _, tc := range []struct {
		q    string
		want bool
	}{
		// A1
		{`MATCH (n:Account {id: 1, name: 'a'}) RETURN n.id`, true},
		{`MATCH (a)-[r:T {w: 1}]->(b) RETURN b`, true},
		// A2
		{`MATCH (n) WHERE n.x = 1 AND 'a' <> n.y AND n.z >= 3 RETURN n`, true},
		{`MATCH (n) WHERE n.s CONTAINS 'b' OR n.s < 'c' RETURN n`, true},
		// A3
		{`MATCH (n) WHERE n.id IN [1, 2, 'x'] RETURN n`, true},
		// aliased projection carrying an admitted comparison
		{`MATCH (n) WHERE n.x = 1 RETURN any(x IN n.l WHERE x = 1) AS r`, true},
		// S8
		{`MATCH (n) WHERE NOT 'a' RETURN n`, false},
		{`MATCH (n) WHERE 'a' AND true RETURN n`, false},
		{`MATCH (n) WHERE 1 IN 'a' RETURN n`, false},
		{`MATCH (n) WHERE 'a'.foo = 1 RETURN n`, false},
		// S9
		{`MATCH (n) WHERE properties('a') = {} RETURN n`, false},
		{`MATCH (n) WHERE n.d = date('2020-01-01') RETURN n`, false},
		// S10
		{`MATCH (n) WHERE none(x IN ['a'] WHERE x % 2 = 0) RETURN n`, false},
		// S13
		{`MATCH (n) WHERE n['k'] = 1 RETURN n`, false},
		{`MATCH (n) WHERE n.l[1] = 2 RETURN n`, false},
		// S3: unaliased projection, even around an admitted comparison
		{`RETURN any(x IN ['a', 'b'] WHERE x = 'a')`, false},
		// A2 COUNT exception
		{`MATCH (n) WHERE COUNT { (n)-->() } = 2 RETURN n`, false},
		// shared operand in a chained comparison
		{`MATCH (n) WHERE 1 < n.x < 3 RETURN n`, true},
		{`MATCH (n) WHERE n.x < 2 < n.y RETURN n`, false},
		// arithmetic operand is not admitted (D4 a)
		{`MATCH (n) WHERE n.x % 2 = n.y RETURN n`, false},
		// signed numbers and floats
		{`MATCH (n) WHERE n.x = -5 AND 1.5 < n.y AND n.z IN [-1, 2.5] RETURN n`, true},
		{`MATCH (n) WHERE COUNT { (n)-->() } > -1 RETURN n`, false},
		// an unaliased item does not take a new kind with it
		{`MATCH (n {x: 1}) RETURN any(x IN n.l WHERE x > 1.5)`, true},
		// A1 in CREATE and MERGE
		{`CREATE (n:T {k: 5, s: 'a', f: -1.5, l: [1, 2], v: 1 + 2})-[:R {w: 1}]->(m)`, true},
		{`MERGE (n:N {k: 5})-[:R {w: 'a'}]->(m {k: 6})`, true},
		{`UNWIND [1] AS x FOREACH (y IN [x] | CREATE (:T {k: 5}))`, true},
		// a value that is no property: the error shows the map
		{`CREATE (n {k: 5, m: {a: 1}})`, false},
		{`CREATE (n)-[:R {k: 5, l: [1, null]}]->(m)`, false},
		{`MERGE (n {k: 5, l: [[1]]})`, false},
		// A4
		{`MATCH (n) SET n.v = 5, n.w = 'a'`, true},
		{`MERGE (n) ON CREATE SET n.v = 5 ON MATCH SET n.v = -1.5`, true},
		{`MATCH (n) SET n.v = n.x = 5`, true},
		// the whole entity: SyntaxError.InvalidArgumentType on the raw text
		{`MATCH (n) SET n = 5`, false},
	} {
		stripped, _, ok := StripLiterals(tc.q)
		if !ok {
			t.Fatalf("%s: nothing hoisted; the case does not exercise the gate", tc.q)
		}
		q, err := Parse(stripped)
		if err != nil {
			t.Fatalf("%s: rewritten text does not parse: %v", tc.q, err)
		}
		if got := AutoParamsAdmitted(q, stripped); got != tc.want {
			t.Errorf("%s\n  -> %s\n  admitted=%v, want %v", tc.q, stripped, got, tc.want)
		}
	}
}

// TestAutoParamsAdmitted_TextWithoutPlaceholders is admitted trivially, and a
// placeholder the AST does not contain refuses the shape.
func TestAutoParamsAdmitted_TextWithoutPlaceholders(t *testing.T) {
	q, err := Parse(`MATCH (n) RETURN n`)
	if err != nil {
		t.Fatal(err)
	}
	if !AutoParamsAdmitted(q, `MATCH (n) RETURN n`) {
		t.Fatal("a text with no placeholder must be admitted")
	}
	if AutoParamsAdmitted(q, "MATCH (n) RETURN n // $`"+AutoParamPrefix+"i0`") {
		t.Fatal("a placeholder missing from the AST must refuse the shape")
	}
	if AutoParamsAdmitted(nil, "$`"+AutoParamPrefix+"i0`") {
		t.Fatal("a nil AST must refuse a text with placeholders")
	}
}

// TestAutoParamsAdmitted_StartsEndsWith covers the two string operators the
// scanner never rewrites itself (their WITH keyword ends its region): the gate
// still admits a placeholder there.
func TestAutoParamsAdmitted_StartsEndsWith(t *testing.T) {
	for _, op := range []string{"STARTS WITH", "ENDS WITH"} {
		text := "MATCH (n) WHERE n.s " + op + " $`" + AutoParamPrefix + "s0` RETURN n"
		q, err := Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		if !AutoParamsAdmitted(q, text) {
			t.Errorf("%s: not admitted", op)
		}
	}
}
