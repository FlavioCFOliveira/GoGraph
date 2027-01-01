package parser

import (
	"errors"
	"math/rand/v2"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// mixedNesting returns a random order of brackets of several kinds, and the text with the
// first n of them around core. In such an order every level is new to the parser.
func mixedNesting(r *rand.Rand) func(n int, core string) string {
	kinds := [][2]string{{"[x IN ", "]"}, {"(1 + ", ")"}, {"size(", ")"}, {"[1, ", "]"}, {"{a: ", "}"}, {"(a.b = 1 AND ", ")"}}
	order := make([]int, maxNestingDepth-8)
	for i := range order {
		order[i] = r.IntN(len(kinds))
	}
	return func(n int, core string) string {
		for i := range n {
			k := kinds[order[n-1-i]]
			core = k[0] + core + k[1]
		}
		return core
	}
}

// atTheLimit calls check with statements around the limit of what is read ahead, and
// reports when they are not on both sides of it.
func atTheLimit(t *testing.T, check func(q string) (accepted bool)) {
	env := testfw.Begin(t)
	r := env.Rand()
	accepted, refused := 0, 0
	// Several nestings side by side, as StripLiterals leaves a deeper one alone.
	const deepest, most = 50, 20
	var nests [most]func(int, string) string
	for i := range nests {
		nests[i] = mixedNesting(r)
	}
	text := func(levels, conditions int) string {
		var items []string
		for i := 0; i == 0 || levels > 0; i++ {
			items = append(items, nests[i%most](min(levels, deepest), "[1, 2]"))
			levels -= deepest
		}
		return "MATCH (a:A) WHERE a.k = 1" + strings.Repeat(" OR a.k = 7", conditions) + " RETURN [" + strings.Join(items, ", ") + "] AS z"
	}
	edge := sort.Search(deepest*most, func(n int) bool { _, err := Parse(text(n, 40)); return err != nil })
	for levels := edge - 5; levels < edge+5; levels++ {
		if check(text(levels, r.IntN(80))) {
			accepted++
		} else {
			refused++
		}
	}
	if accepted < 2 || refused < 2 {
		t.Errorf("%d statements accepted, %d refused, edge at %d levels", accepted, refused, edge)
	}
}

// TestParseStrictHasTheLimitOfParse compares the two around the limit: ParseStrict read
// everything with full prediction, which reads more ahead, and refused statements Parse
// accepts.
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
	rewritten := 0
	atTheLimit(t, func(q string) bool {
		_, err := Parse(q)
		stripped, _, ok := StripLiterals(q)
		if ok && stripped != q {
			rewritten++
		} else {
			stripped = q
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
	if rewritten < 5 {
		t.Errorf("literals were rewritten in %d statements", rewritten)
	}
}
