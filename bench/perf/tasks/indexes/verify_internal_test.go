package indexes

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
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
			n, exact, err = cc.Relationships(ctx, s.rLink)
		}
		if err != nil || !exact || n != q.expected {
			t.Fatalf("count %+v = %d (exact %v, %v), naive %d", q, n, exact, err, q.expected)
		}
	}
}

// TestItemsAreTheNodesOfTheirRecords: the id kept for an Item record is that of
// the node with the record's key. The bulk load gives a frequent label ids of
// its own, so the position of a record is no node id (rmp #4257).
func TestItemsAreTheNodesOfTheirRecords(t *testing.T) {
	ctx := context.Background()
	s, err := open(ctx, 1024, 1, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	next, moved := 0, 0
	for i := range s.n {
		if !s.item[i] {
			continue
		}
		key, ok, err := s.pg.UserKeys().KeyOf(ctx, s.items[next])
		if err != nil || !ok || key != "n"+strconv.Itoa(i) {
			t.Fatalf("Item %d has id %d, a node with the key %q (%t, %v); want n%d", next, s.items[next], key, ok, err, i)
		}
		if s.items[next] != uint64(i)+1 {
			moved++
		}
		next++
	}
	if next != len(s.items) || moved == 0 {
		t.Fatalf("%d of %d ids checked, %d differ from the position: the case is not reached", next, len(s.items), moved)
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

// TestIndexedWriteChangesEveryNode: with more operations than nodes, in two
// blocks of one round, every operation changes the stored value of its node,
// and the index stays exact.
func TestIndexedWriteChangesEveryNode(t *testing.T) {
	const width, passes = 3, 3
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
	per := len(s.items) / width
	for block := range 2 {
		for iter := range int64(passes * per) {
			for w := range width {
				worker := perf.Worker{Index: w, Width: width, Iter: iter}
				slot := w + int(iter)%per*width
				before, had := storedU(t, s, s.items[slot])
				id, u, err := s.writeU(ctx, 0, worker)
				if err != nil {
					t.Fatal(err)
				}
				after, ok := storedU(t, s, id)
				if id != s.items[slot] || !ok || after != int64(u) || (had && after == before) {
					t.Fatalf("block %d worker %d iter %d: node %d holds %d (%t) before and %d (%t) after a write of %d to node %d",
						block, w, iter, s.items[slot], before, had, after, ok, u, id)
				}
			}
		}
	}
	if n, err := s.verifyWrite(ctx); err != nil || n != int64(per*width) {
		t.Fatalf("verifyWrite = %d, %v; want %d holders", n, err, per*width)
	}
}

// storedU reads Item.u of node id at the newest committed state.
func storedU(t *testing.T, s *state, id uint64) (int64, bool) {
	t.Helper()
	ctx := context.Background()
	r, err := s.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer r.view.Close()
	nc, pc := r.k.NodeCursor(), r.k.PropertyCursor()
	defer nc.Close()
	defer pc.Close()
	if ok, err := nc.Single(ctx, r.view.PagedSnapshot(), id); err != nil || !ok {
		t.Fatalf("node %d: %t, %v", id, ok, err)
	}
	if err := nc.Properties(pc); err != nil {
		t.Fatal(err)
	}
	found, err := pc.Find(s.pU)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return 0, false
	}
	v, err := pc.Value()
	if err != nil {
		t.Fatal(err)
	}
	n, ok := v.Int64()
	if !ok {
		t.Fatalf("node %d: u is not an integer: %v", id, v)
	}
	return n, true
}
