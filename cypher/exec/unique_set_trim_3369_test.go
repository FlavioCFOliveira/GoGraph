package exec

// unique_set_trim_3369_test.go — a seeded UNIQUE value set keeps no append
// slack in its arena (rmp #3369).
//
// Layer: short.

import (
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestUniqueSet_SeedTrimsArenaSlack proves that every seed path leaves the
// value set's arena with at most uniqueSetDeadFloor bytes of spare capacity,
// which for an arena this size is less than one append growth step. The
// control builds the same values by append alone and requires its slack to
// exceed the floor, so the bound is not met by accident.
func TestUniqueSet_SeedTrimsArenaSlack(t *testing.T) {
	t.Parallel()
	const n = 20000
	values := make([]lpg.PropertyValue, n)
	for i := range values {
		values[i] = lpg.StringValue("value-" + strconv.Itoa(i))
	}

	control := newUniqueSet(n)
	for i := range values {
		k, _ := propertyValueToString(values[i])
		control.add(k)
	}
	if slack := cap(control.arena) - len(control.arena); slack <= uniqueSetDeadFloor {
		t.Fatalf("control: append left %d bytes of slack, not more than the %d-byte floor; the test proves nothing at n=%d",
			slack, uniqueSetDeadFloor, n)
	}

	for _, tc := range []struct {
		name string
		seed func(r *ConstraintRegistry)
	}{
		{"SeedUniqueValues", func(r *ConstraintRegistry) {
			if err := r.SeedUniqueValues("L", "p", values); err != nil {
				t.Fatal(err)
			}
		}},
		{"SeedUniqueValuesIgnoringDuplicates", func(r *ConstraintRegistry) {
			r.SeedUniqueValuesIgnoringDuplicates("L", "p", values)
		}},
		{"ReseedFromGraph", func(r *ConstraintRegistry) {
			r.ReseedFromGraph(func(string, string) []lpg.PropertyValue { return values })
		}},
		{"mergeSeed into a non-empty set", func(r *ConstraintRegistry) {
			// A write that lands between RegisterUnique and the seed makes the seed
			// merge into the existing set instead of becoming it.
			r.mu.Lock()
			r.valueSets[constraintKey("L", "p")].add("\x00s\x00written-before-seed")
			r.mu.Unlock()
			if err := r.SeedUniqueValues("L", "p", values); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := NewConstraintRegistry()
			r.RegisterUnique("L", "p", "")
			tc.seed(r)
			r.mu.RLock()
			defer r.mu.RUnlock()
			s := r.valueSets[constraintKey("L", "p")]
			if s.len() < n {
				t.Fatalf("len = %d, want at least %d", s.len(), n)
			}
			live := len(s.arena) - s.dead
			if c := cap(s.arena); c > live+uniqueSetDeadFloor {
				t.Fatalf("arena cap %d for %d live bytes: more than %d bytes of slack after the seed",
					c, live, uniqueSetDeadFloor)
			}
			for i := range values {
				k, _ := propertyValueToString(values[i])
				if !s.has(k) {
					t.Fatalf("value %d lost by the trim", i)
				}
			}
		})
	}
}
