package expandinto

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// seeder_test.go — the fixture writer's error contract, in the short layer.
//
// SeedRing and SeedReverseHub write a private, freshly built graph with unique
// keys, so no lpg call they make can fail; their error returns are reached only
// through the seeder. Each lpg call is made to fail here the way the module
// really refuses it: a token longer than lpg.MaxTokenLen, or a direct write onto
// an object another transaction holds an uncommitted write on
// (lpg.ErrDirectWriteConflict). A seeder that swallowed an error would hand a
// benchmark a silently incomplete fixture.

// longToken is one byte past the longest label, type or key lpg accepts.
var longToken = strings.Repeat("x", lpg.MaxTokenLen+1)

// newSeeder returns a seeder over a fresh graph closed at the end of the test.
func newSeeder(t *testing.T) *seeder {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	t.Cleanup(func() { _ = g.Close() })
	return &seeder{g: g}
}

// holdUncommitted opens a transaction on s.g, applies write through it, and
// keeps it open until the end of the test, so a direct write onto the same
// object is refused.
func holdUncommitted(t *testing.T, s *seeder, write func(lpg.WriteView[string, float64]) error) {
	t.Helper()
	peer := s.g.BeginVersionedTx()
	t.Cleanup(func() { s.g.EndVersionedTx(peer) })
	if err := write(s.g.Writer(peer)); err != nil {
		t.Fatalf("peer write: %v", err)
	}
}

func TestSeeder_ReportsTheFirstErrorOfEachCall(t *testing.T) {
	for _, tc := range []struct {
		name   string
		write  func(t *testing.T) *seeder
		prefix string
		target error
	}{
		{"AddNode", func(t *testing.T) *seeder {
			s := newSeeder(t)
			holdUncommitted(t, s, func(w lpg.WriteView[string, float64]) error { return w.AddNode("a") })
			s.node("a", "P")
			return s
		}, "AddNode(a): ", lpg.ErrDirectWriteConflict},
		{"SetNodeLabel", func(t *testing.T) *seeder {
			s := newSeeder(t)
			s.node("a", longToken)
			return s
		}, "SetNodeLabel(a, ", lpg.ErrTokenTooLong},
		{"SetNodeProperty", func(t *testing.T) *seeder {
			s := newSeeder(t)
			s.node("a", "P")
			s.intProperty("a", longToken, 1)
			return s
		}, "SetNodeProperty(a, ", lpg.ErrTokenTooLong},
		{"AddEdge", func(t *testing.T) *seeder {
			s := newSeeder(t)
			s.node("a", "P")
			holdUncommitted(t, s, func(w lpg.WriteView[string, float64]) error { return w.AddEdge("a", "c", 1) })
			s.edge("a", "b", "K")
			return s
		}, "AddEdge(a->b): ", lpg.ErrDirectWriteConflict},
		{"SetEdgeLabel", func(t *testing.T) *seeder {
			s := newSeeder(t)
			s.edge("a", "b", longToken)
			return s
		}, "SetEdgeLabel(a->b, ", lpg.ErrTokenTooLong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.write(t)
			first := s.err
			if !errors.Is(first, tc.target) || !strings.HasPrefix(first.Error(), tc.prefix) {
				t.Fatalf("error = %v, want one starting %q wrapping %v", first, tc.prefix, tc.target)
			}
			// Every later call is a no-op: the first error stands and nothing is written.
			order := s.g.LiveOrder()
			s.node("after", "P")
			s.intProperty("after", "i", 1)
			s.edge("after", "after2", "K")
			if got := s.g.LiveOrder(); got != order {
				t.Fatalf("live nodes %d -> %d: a call after the first error still wrote the graph", order, got)
			}
			if g, err := s.result(); g != nil || !errors.Is(err, first) {
				t.Fatalf("result = (%v, %v), want (nil, the first error %v)", g, err, first)
			}
		})
	}
}
