package ir

import (
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestConflictsLongLists_4131: what a statement reads is compared with what it writes in time
// linear in the length of the lists of labels and types, and the answer does not depend on it.
func TestConflictsLongLists_4131(t *testing.T) {
	testfw.Begin(t)
	names := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = prefix + strconv.Itoa(n-i)
		}
		return out
	}
	reads := func(nodes, rels []string) *readSet {
		r := &readSet{}
		if nodes != nil {
			r.nodes.add(nodes)
		}
		if rels != nil {
			r.rels.add(rels)
		}
		return r
	}
	created := func(labels []string) *writeSet {
		w := &writeSet{}
		w.nodes.add(labels)
		return w
	}
	types := func(names ...string) *writeSet {
		w := &writeSet{}
		for _, name := range names {
			w.addRel(name)
		}
		return w
	}
	set := func(labels []string) *writeSet {
		w := &writeSet{}
		w.addLabels(labels)
		return w
	}
	for _, tc := range []struct {
		name string
		at   func(n int) (*readSet, *writeSet, bool)
	}{
		{"a created node lacks the last label", func(n int) (*readSet, *writeSet, bool) {
			return reads(append(names("L", n), "X"), nil), created(append([]string{"Y"}, names("L", n)...)), false
		}},
		{"a created node has every label", func(n int) (*readSet, *writeSet, bool) {
			return reads(names("L", n), nil), created(append([]string{"Y"}, names("L", n)...)), true
		}},
		{"other types", func(n int) (*readSet, *writeSet, bool) {
			return reads(nil, names("T", n)), types(names("U", n)...), false
		}},
		{"the last type", func(n int) (*readSet, *writeSet, bool) {
			return reads(nil, append(names("T", n), "X")), types(append(names("U", n), "X")...), true
		}},
		{"a type not known", func(n int) (*readSet, *writeSet, bool) {
			return reads(nil, names("T", n)), types(append(names("U", n), "")...), true
		}},
		{"other labels set", func(n int) (*readSet, *writeSet, bool) {
			return reads(names("L", n), nil), set(names("M", n)), false
		}},
		{"the last label set", func(n int) (*readSet, *writeSet, bool) {
			return reads(append(names("L", n), "X"), nil), set(append(names("M", n), "X")), true
		}},
	} {
		fastest := func(n int) time.Duration {
			r, w, want := tc.at(n)
			best := time.Duration(math.MaxInt64)
			for range 3 {
				start := time.Now()
				if got := conflicts(r, w); got != want {
					t.Fatalf("%s, %d names: %v, want %v", tc.name, n, got, want)
				}
				best = min(best, time.Since(start))
			}
			return best
		}
		fastest(1)
		fastest(3)
		// Ten times the names take ten times the time, and took a hundred times.
		if few, many := fastest(2_000), fastest(20_000); many > 40*few+time.Millisecond {
			t.Errorf("%s: 2,000 names take %v and 20,000 take %v", tc.name, few, many)
		}
	}
}
