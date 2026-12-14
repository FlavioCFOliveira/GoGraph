package indexes

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// TestSeeksMatchTheNaiveAnswers: every query of the node and relationship
// range tables and of the equality table, run through the built paged
// indexes, equals its naive answer, and the label scan and every count-store
// query do too.
func TestSeeksMatchTheNaiveAnswers(t *testing.T) {
	ctx := context.Background()
	s, err := open(ctx, 256, 2, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.mu.Lock()
	err = errors.Join(s.create(ctx, nameNode), s.create(ctx, nameRel))
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for q := range queryTable {
		for _, c := range []struct {
			kind string
			eq   bool
		}{{kindNode, true}, {kindNode, false}, {kindRel, false}} {
			_, got, err := s.seek(ctx, c.kind, c.eq, q)
			if err != nil {
				t.Fatal(err)
			}
			if want := s.expected(c.kind, c.eq, q); got != want {
				t.Fatalf("%s eq=%v query %d: digest %016x, naive %016x", c.kind, c.eq, q, got, want)
			}
		}
	}
	r, err := s.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r.view.Close()
	cc := r.k.Counts(r.view.PagedSnapshot(), nil)
	for _, q := range s.countQ {
		var n int64
		var exact bool
		if q.nodes {
			n, exact, err = cc.Nodes(ctx, q.label)
		} else {
			n, exact, err = cc.Relationships(ctx, q.start, s.rLink, q.end)
		}
		if err != nil || !exact || n != q.expected {
			t.Fatalf("count %+v = %d (exact %v, %v), naive %d", q, n, exact, err, q.expected)
		}
	}
}

// TestVerificationCatchesAStaleAnswer: the checks that make a run fail do
// fire. A write behind the family's back moves an Item node's v; the paged
// index follows it, the naive table does not, and the verification of the
// affected queries reports ErrVerify.
func TestVerificationCatchesAStaleAnswer(t *testing.T) {
	ctx := context.Background()
	s, err := open(ctx, 256, 2, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.mu.Lock()
	err = s.create(ctx, nameNode)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	id := s.items[0]
	if err := s.pg.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		return tx.SetNodeProperty(ctx, id, propV, lpg.Int64Value(s.card+9)) // out of every query's range
	}); err != nil {
		t.Fatal(err)
	}
	stale := 0
	for q := range queryTable {
		_, got, err := s.seek(ctx, kindNode, false, q)
		if err != nil {
			t.Fatal(err)
		}
		if got != s.expected(kindNode, false, q) {
			stale++
		}
	}
	if stale == 0 {
		t.Fatal("no range query noticed the moved node: the verification cannot fail")
	}
}

// TestIndexedWriteKeepsTheIndexExact: writes of Item.u with the index present
// leave an index whose every entry matches a node's stored value
// (verifyWrite), and a dropped index is reported as not built.
func TestIndexedWriteKeepsTheIndexExact(t *testing.T) {
	ctx := context.Background()
	s, err := open(ctx, 256, 2, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.mu.Lock()
	err = s.create(ctx, nameWrite)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range s.items[:32] {
		if err := s.pg.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			return tx.SetNodeProperty(ctx, id, propU, lpg.Int64Value(int64(i%5)))
		}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.verifyWrite(ctx)
	if err != nil || n != 32 {
		t.Fatalf("verifyWrite = %d, %v; want 32 holders", n, err)
	}
	s.mu.Lock()
	err = s.drop(ctx, nameWrite)
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.verifyWrite(ctx); !errors.Is(err, ErrNotBuilt) {
		t.Fatalf("verifyWrite after the drop = %v, want ErrNotBuilt", err)
	}
}
