package ir

import "testing"

// TestParseCreateConstraint_PropertyType covers every accepted spelling of a
// property-type constraint (rmp #2202) and the canonical type it records.
func TestParseCreateConstraint_PropertyType(t *testing.T) {
	t.Parallel()
	cases := []struct {
		q, name, typ string
		ifNotExists  bool
	}{
		{"CREATE CONSTRAINT c FOR (n:L) REQUIRE n.p IS :: INTEGER", "c", "INTEGER", false},
		{"CREATE CONSTRAINT c FOR (n:L) REQUIRE n.p :: STRING | int", "c", "STRING | INTEGER", false},
		{"CREATE CONSTRAINT c FOR (n:L) REQUIRE n.p::FLOAT", "c", "FLOAT", false},
		{"CREATE CONSTRAINT c IF NOT EXISTS FOR (n:L) REQUIRE n.p IS TYPED LIST<DATE NOT NULL>", "c", "LIST<DATE NOT NULL>", true},
		{"CREATE CONSTRAINT FOR (n:L) REQUIRE n.p IS :: BOOL;", "l_p_type", "BOOLEAN", false},
		{"CREATE CONSTRAINT c ON (n:L) ASSERT n.p IS TYPED ZONED TIME IF NOT EXISTS", "c", "ZONED TIME", true},
	}
	for _, tc := range cases {
		plan, err := ParseDDL(tc.q)
		if err != nil {
			t.Errorf("%s: %v", tc.q, err)
			continue
		}
		cc := plan.(*CreateConstraint)
		if cc.Kind != ConstraintPropertyType || cc.Name != tc.name || cc.PropertyType != tc.typ ||
			cc.IfNotExists != tc.ifNotExists || cc.Label != "L" || cc.Property != "p" {
			t.Errorf("%s: got %+v", tc.q, cc)
		}
	}
	for _, q := range []string{
		"CREATE CONSTRAINT c FOR (n:L) REQUIRE n.p IS :: ",
		"CREATE CONSTRAINT c FOR (n:L) REQUIRE n.p IS : INTEGER",
		"CREATE CONSTRAINT c IF NOT EXISTS ON (n:L) ASSERT n.p IS TYPED INT IF NOT EXISTS",
	} {
		if _, err := ParseDDL(q); err == nil {
			t.Errorf("%s: expected an error", q)
		}
	}
}
