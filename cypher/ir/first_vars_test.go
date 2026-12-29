package ir

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// randomPlan returns a plan of random operators over random names, some of them equal.
func randomPlan(r *rand.Rand, depth int) LogicalPlan {
	name := func() string { return fmt.Sprintf("v%d", r.IntN(12)) }
	if depth == 0 {
		if r.IntN(2) == 0 {
			return NewAllNodesScan(name())
		}
		return NewNodeByLabelScan(name(), "A")
	}
	in := func() LogicalPlan { return randomPlan(r, r.IntN(depth)) }
	switch r.IntN(10) {
	case 0:
		return NewApply(in(), in())
	case 1:
		return NewCorrelatedApply(in(), in())
	case 2:
		return &OptionalApply{Outer: in(), Inner: in()}
	case 3:
		return &RollUpApply{Outer: in(), Inner: in(), CollectVar: "l"}
	case 4:
		return &SemiApply{Outer: in(), Inner: in()}
	case 5:
		return &AntiSemiApply{Outer: in(), Inner: in()}
	case 6:
		return &Selection{Child: in()}
	case 7:
		return &Limit{Child: in()}
	case 8:
		return &Sort{Child: in()}
	}
	return &Distinct{Child: in()}
}

// TestFirstVarsAreTheFirstOfVars compares the two for every operator of random plans.
func TestFirstVarsAreTheFirstOfVars(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 300) {
		plan := randomPlan(r, 8)
		first := FirstVars{Most: 1 + r.IntN(14)}
		var walk func(p LogicalPlan)
		walk = func(p LogicalPlan) {
			want := slices.Clone(p.Vars())
			// RollUpApply repeats a variable of its input that has the name of its list.
			seen := map[string]bool{}
			want = slices.DeleteFunc(want, func(v string) bool { dup := seen[v]; seen[v] = true; return dup })
			want = want[:min(len(want), first.Most)]
			if got := first.Of(p); !slices.Equal(got, want) {
				t.Fatalf("%s first %d variables %v, want %v", Explain(p), first.Most, got, want)
			}
			for _, c := range p.Children() {
				walk(c)
			}
		}
		walk(plan)
	}
}
