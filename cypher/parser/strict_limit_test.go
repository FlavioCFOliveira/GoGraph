package parser

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// atTheLimit calls check with statements around the limit of the tokens read ahead, which
// have literals [StripLiterals] rewrites, and reports when they are not on both sides.
func atTheLimit(t *testing.T, check func(q string) (accepted bool)) {
	env := testfw.Begin(t)
	r := env.Rand()
	accepted, refused := 0, 0
	for _, items := range []string{"[1]", "[1,2]", "[a.k]"} {
		for depth := 24; depth < 32; depth++ {
			for range 6 {
				q := "MATCH (a:A) WHERE a.k = 1" + strings.Repeat(" OR a.k = 7", r.IntN(90)) +
					" RETURN " + strings.Repeat("[x IN ", depth) + items + strings.Repeat("]", depth) + " AS z"
				if check(q) {
					accepted++
				} else {
					refused++
				}
			}
		}
	}
	if accepted < 20 || refused < 20 {
		t.Errorf("%d statements accepted, %d refused", accepted, refused)
	}
}

// TestParseStrictHasTheLimitOfParse compares the two around the limit: ParseStrict read
// everything with full prediction, some twice the tokens ahead, and refused statements
// Parse accepts.
func TestParseStrictHasTheLimitOfParse(t *testing.T) {
	atTheLimit(t, func(q string) bool {
		_, err := Parse(q)
		_, errs := ParseStrict(q)
		if (err == nil) != (len(errs) == 0) {
			t.Errorf("Parse: %v, ParseStrict: %v\n%s", err, errs, q)
		}
		return err == nil
	})
}

// TestLimitIsThatOfTheStatement pins that what changes no meaning changes no verdict: a
// plan prefix, spaces and comments, and parameters in the place of literals.
func TestLimitIsThatOfTheStatement(t *testing.T) {
	atTheLimit(t, func(q string) bool {
		_, err := Parse(q)
		stripped, _, ok := StripLiterals(q)
		if !ok || stripped == q {
			t.Fatalf("no literal is rewritten in %s", q)
		}
		for _, same := range []string{
			"EXPLAIN " + q, "PROFILE " + q, stripped,
			strings.ReplaceAll(q, " OR ", " /* a */ /* b */ OR // c\n "), strings.ReplaceAll(q, "[x IN [", "[ x IN [ "),
		} {
			if _, serr := Parse(same); (serr == nil) != (err == nil) || err != nil && !errors.Is(serr, ErrTooComplex) {
				t.Errorf("%v for\n%s\nand %v for\n%s", err, q, serr, same)
			}
		}
		return err == nil
	})
}
