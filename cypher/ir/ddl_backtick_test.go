package ir

import (
	"strings"
	"testing"
)

// TestParseDDL_BacktickQuotedIdentifiers pins backtick-quoted names on every DDL
// identifier position (rmp #2202). Before the fix the tokenizer split a quoted
// name at its whitespace and punctuation and kept the backticks, so
// `My Label` failed to parse and `x` was stored as the four-byte "`x`".
func TestParseDDL_BacktickQuotedIdentifiers(t *testing.T) {
	t.Parallel()
	type want struct{ name, label, prop string }
	cases := []struct {
		q string
		w want
	}{
		{"CREATE INDEX `my idx` FOR (n:`My Label`) ON (n.`my prop`)", want{"my idx", "My Label", "my prop"}},
		{"CREATE INDEX FOR (n:`Lab`) ON (n.`a.b`)", want{"lab_a.b_hash", "Lab", "a.b"}},
		{"CREATE INDEX `FOR` FOR (n:L) ON (n.p)", want{"FOR", "L", "p"}},
		{"CREATE INDEX i FOR (n:`a``b`) ON (n.`c``d`)", want{"i", "a`b", "c`d"}},
		{"CREATE INDEX i FOR (n:`(x):{y},` ) ON (n.p)", want{"i", "(x):{y},", "p"}},
		{"CREATE CONSTRAINT `c 1` FOR (n:`A B`) REQUIRE n.`p q` IS UNIQUE", want{"c 1", "A B", "p q"}},
		{"CREATE CONSTRAINT FOR (n:`A B`) REQUIRE (n.`x.y`) IS NOT NULL", want{"a b_x.y_not_null", "A B", "x.y"}},
		{"CREATE CONSTRAINT `[r]` FOR (n:`[L]`) REQUIRE n.p IS UNIQUE", want{"[r]", "[L]", "p"}},
	}
	for _, tc := range cases {
		t.Run(tc.q, func(t *testing.T) {
			t.Parallel()
			plan, err := ParseDDL(tc.q)
			if err != nil {
				t.Fatalf("ParseDDL: %v", err)
			}
			var got want
			switch p := plan.(type) {
			case *CreateIndex:
				got = want{p.Name, p.Label, p.Property}
			case *CreateConstraint:
				got = want{p.Name, p.Label, p.Property}
			default:
				t.Fatalf("unexpected plan %T", plan)
			}
			if got != tc.w {
				t.Fatalf("got %+v, want %+v", got, tc.w)
			}
		})
	}
}

// TestParseDDL_BacktickQuotedDropNames covers DROP INDEX / DROP CONSTRAINT by a
// quoted name.
func TestParseDDL_BacktickQuotedDropNames(t *testing.T) {
	t.Parallel()
	p, err := ParseDDL("DROP INDEX `my idx` IF EXISTS")
	if err != nil {
		t.Fatal(err)
	}
	if d := p.(*DropIndex); d.Name != "my idx" || !d.IfExists {
		t.Fatalf("got %+v", d)
	}
	p, err = ParseDDL("DROP CONSTRAINT `c``1`")
	if err != nil {
		t.Fatal(err)
	}
	if d := p.(*DropConstraint); d.Name != "c`1" {
		t.Fatalf("got %+v", d)
	}
}

// TestParseDDL_BacktickUnterminated rejects an unterminated quoted name with a
// typed error instead of guessing where the name ends.
func TestParseDDL_BacktickUnterminated(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		"CREATE INDEX FOR (n:`L) ON (n.p)",
		"DROP INDEX `x",
		"CREATE CONSTRAINT FOR (n:L) REQUIRE n.`p IS UNIQUE",
	} {
		if _, err := ParseDDL(q); err == nil {
			t.Errorf("%q: expected an error", q)
		}
	}
}

// TestParseDDL_BacktickReservedNameStillRejected proves quoting does not bypass
// the reserved internal index namespaces.
func TestParseDDL_BacktickReservedNameStillRejected(t *testing.T) {
	t.Parallel()
	_, err := ParseDDL("CREATE INDEX `__uniq__x` FOR (n:L) ON (n.p)")
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("got %v, want reserved-name error", err)
	}
}
