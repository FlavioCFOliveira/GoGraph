package cypher

// label_set_4146_test.go — the label of the node at the end of a relationship is tested without
// a read where the token index rules it out, and never twice (rmp #4146).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestLabelTestsReadOnce_4146 counts the label reads of a statement that comes to the same nodes
// again and again: one for each node. A memo that begins late reads one for each relationship.
func TestLabelTestsReadOnce_4146(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seedPeople4193(t, e)
	c := countNodeReads(t, e)
	pushed := ExpandDstLabelPushCount()
	rows, err := rows4171(t.Context(), e, "MATCH (p:Seek)-[:R]->(f:Person) RETURN p.i AS a, f.i AS b")
	if err != nil || len(rows) != 3*people4193 {
		t.Fatalf("%d rows (%v)", len(rows), err)
	}
	if ExpandDstLabelPushCount() == pushed {
		t.Fatal("no label was tested in an expansion")
	}
	if got := c.labels.Load(); got > people4193 {
		t.Errorf("%d label reads for %d nodes", got, people4193)
	}
	// A short read tests each node it comes to, and lists nothing for them.
	c.reset()
	if _, err := rows4171(t.Context(), e, "MATCH (p:Seek {i: 3})-[:R]->(f:Person) RETURN f.i AS b"); err != nil {
		t.Fatal(err)
	}
	if got := c.labels.Load(); got > 3 {
		t.Errorf("%d label reads for 3 relationships", got)
	}
}

// TestLabelCandidates_4146: once enough nodes were read in vain, the index rules out the others
// without a read, and every answer stays that of the store.
func TestLabelCandidates_4146(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	const nodes = 600
	for _, q := range []string{
		fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:N {i: i})", nodes),
		"MATCH (n:N) WHERE n.i % 100 = 0 SET n:Rare",
		"MATCH (n:N) WHERE n.i = 1 SET n:Empty REMOVE n:Rare",
		"MATCH (n:N) WHERE n.i = 1 REMOVE n:Empty",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	// The index gets entries that this snapshot does not see, and loses none that it needs.
	for _, q := range []string{"MATCH (n:N) WHERE n.i % 50 = 7 SET n:Rare", "MATCH (n:Rare) WHERE n.i = 100 REMOVE n:Rare"} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	ps := pagedOf(e.g.ReadAt(snap))
	c := countNodeReads(t, e)
	for _, tc := range []struct {
		labels []string
		full   bool // no memory is left for the candidates
		most   int64
	}{
		{[]string{"Rare"}, false, 60},
		{[]string{"N", "Rare"}, false, 60},
		{[]string{"Empty"}, false, 60},
		{[]string{"N"}, false, nodes},
		{[]string{"NoSuchLabel"}, false, 0},
		{[]string{"Rare"}, true, nodes},
	} {
		m := newNodeLabelMemo(ps, tc.labels, nil)
		if tc.full {
			for id := range uint64(labelMemoFew) { // until the memo has an account
				_ = m.holds(id)
			}
			m.more.off = false // it may have listed already: once more, without room
			m.more.listed, m.more.set, m.more.wait = false, nil, 0
			_ = m.more.mem.Grow(labelSetFree)
		}
		plain := &nodeLabelMemo{ps: ps, labels: tc.labels}
		c.reset()
		got := make([]bool, nodes+20)
		for range 2 {
			for id := range got {
				got[id] = m.holds(uint64(id))
			}
		}
		if n := c.labels.Load(); n > tc.most+20 {
			t.Errorf("%v, full %v: %d reads, want at most %d", tc.labels, tc.full, n, tc.most+20)
		}
		if tc.full && (m.more.listed || !m.more.off) {
			t.Errorf("%v: listed %v and off %v without memory", tc.labels, m.more.listed, m.more.off)
		}
		for id := range got {
			if want := plain.read(uint64(id)); got[id] != want {
				t.Errorf("%v, full %v: node %d: %v, want %v", tc.labels, tc.full, id, got[id], want)
			}
		}
	}
	// The bound of the memory of the candidates holds for ids far apart.
	m := new(labelMemoMore)
	var err error
	for base := uint64(0); base < labelMemoMaxID && err == nil; base += labelMemoChunkIDs {
		err = m.addCandidates(base, 1)
	}
	if !errors.Is(err, errLabelSetFull) || m.mem.Used() > 2*labelSetFree {
		t.Errorf("%d bytes of candidates (%v)", m.mem.Used(), err)
	}
}

// TestLabelSetUnderChanges_4146 compares the plan that tests labels in the expansion with the
// one that filters the rows, at one snapshot, while labels change, and in a transaction that has
// changed them itself.
func TestLabelSetUnderChanges_4146(t *testing.T) {
	env := testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	plain := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true, DisableExpandLabelPush: true})
	seedPeople4193(t, e)
	queries := []string{
		"MATCH (p:Seek)-[:R]->(f:Person) RETURN p.i AS a, f.i AS b",
		"MATCH (p:Seek)-[:R]->(f:Rare) RETURN p.i AS a, f.i AS b",
		"MATCH (p:Seek)-[:R]->(f:Rare)-[:R]->(h:Rare) RETURN p.i AS a, h.i AS b",
		"MATCH (p:Seek) OPTIONAL MATCH (p)-[:R]->(f:Rare) RETURN p.i AS a, f.i AS b",
	}
	change := func(i, what int) string {
		return fmt.Sprintf("MATCH (n:Seek {i: %d}) %s", i, []string{"SET n:Rare", "REMOVE n:Rare", "SET n:Person", "REMOVE n:Person"}[what])
	}
	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop()
	draws := make([][2]int, 300)
	for i := range draws {
		draws[i] = [2]int{env.Rand().IntN(people4193), env.Rand().IntN(4)}
	}
	wg.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			d := draws[i%len(draws)]
			if _, err := rows4171(ctx, e, change(d[0], d[1])); err != nil && ctx.Err() == nil && !errors.Is(err, ErrSerializationConflict) {
				t.Errorf("%v", err)
				return
			}
		}
	})
	for range 25 {
		s := g.BeginRead()
		read := func(eng *Engine, q string) []string {
			res, err := eng.runReadMode(t.Context(), q, nil, &pinnedView{snap: s}, false)
			rows, err := drain4171(res, err)
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			return rows
		}
		for _, q := range queries {
			if got, want := read(e, q), read(plain, q); !slices.Equal(got, want) {
				t.Fatalf("%s:\n got  %v\n want %v", q, got, want)
			}
		}
		g.EndRead(s)
	}
	stop()
	wg.Wait()
	for _, eng := range []*Engine{e, plain} {
		tx, err := eng.BeginTx(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := drain4171(tx.Exec("MATCH (n:Seek) REMOVE n:Rare", nil)); err != nil {
			t.Fatal(err)
		}
		if _, err := drain4171(tx.Exec("MATCH (n:Seek {i: 6}) SET n:Rare", nil)); err != nil {
			t.Fatal(err)
		}
		rows, err := drain4171(tx.Exec(queries[1], nil))
		if err != nil || len(rows) != 3 {
			t.Errorf("after its own writes: %v (%v), want the 3 relationships to node 6", rows, err)
		}
		_ = tx.Rollback()
	}
}

// TestLabelSetMemory_4146: the set is optional, so it takes a small part of the limit of the
// statement, and to go without it is no refusal of the statement.
func TestLabelSetMemory_4146(t *testing.T) {
	testfw.Begin(t)
	const limit = 8 << 20
	for _, held := range []int64{0, limit - memtrack.LocalSlack} { // all of the limit, or none left
		pool := memtrack.NewPool(0)
		_, st, err := pool.Begin(t.Context(), 0, 0, limit)
		if err != nil {
			t.Fatal(err)
		}
		var operator memtrack.Local
		operator.Bind(st)
		if err := operator.Grow(held); err != nil {
			t.Fatal(err)
		}
		m := new(labelMemoMore)
		m.mem.Bind(st)
		for base := uint64(0); base < labelMemoMaxID && err == nil; base += labelMemoChunkIDs {
			err = m.addCandidates(base, 1)
		}
		if !errors.Is(err, errLabelSetFull) || m.mem.Used() > limit/labelSetPart {
			t.Errorf("%d bytes of %d held: the set took %d (%v)", held, limit, m.mem.Used(), err)
		}
		if _, refused := st.Finish(); refused != nil || pool.Refused() != 0 {
			t.Errorf("the set counts as a refusal of the statement: %v", refused)
		}
	}
}

// TestLabelSetAfterRevocation_4146: a stream whose snapshot is revoked while labels go away and
// nodes are deleted and purged ends with the error and gives no wrong row before it. The nodes
// that then get the free ids are tested anew.
func TestLabelSetAfterRevocation_4146(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	plain := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true, DisableExpandLabelPush: true})
	seedPeople4193(t, e)
	run := func(eng *Engine, q string) []string {
		t.Helper()
		rows, err := rows4171(t.Context(), eng, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return rows
	}
	run(e, "MATCH (n:Seek) WHERE n.i % 8 = 0 SET n:Rare")
	const q = "MATCH (p:Seek)-[:R]->(f:Rare) RETURN p.i AS a, f.i AS b"
	res, err := e.Run(t.Context(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, err := streamDrain(res)
	if err := errors.Join(err, res.Close()); err != nil || len(want) == 0 {
		t.Fatalf("%d rows (%v)", len(want), err)
	}
	stream, err := e.RunStreamed(t.Context(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !stream.Next() {
		t.Fatal(stream.Err())
	}
	portCSetRetention(g, 1)
	defer portCSetRetention(g, 0)
	run(e, "MATCH (n:Rare) WHERE n.i % 16 = 0 REMOVE n:Rare")
	run(e, "MATCH (n:Rare) DETACH DELETE n")
	for i := 0; portCRevoked(g) == 0; i++ {
		if i > 200_000 {
			t.Fatalf("no snapshot was revoked: %+v", portCRetentionStats(g))
		}
		run(e, "MATCH (n:Seek {i: 1}) SET n.age = n.age + 1")
	}
	rest, err := streamDrain(stream)
	if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
		t.Errorf("after the revocation: %v", err)
	}
	if n := 1 + len(rest); n > len(want) || !slices.Equal(rest, want[1:n]) {
		t.Errorf("rows %v before the error, want a part of %v", rest, want[1:])
	}
	// Other nodes take the ids. Some carry the label, some do not.
	for round := range 5 {
		run(e, fmt.Sprintf("MATCH (p:Seek {i: 1}) UNWIND range(1, 20) AS i CREATE (p)-[:R]->(n:Fresh {i: 1000 * %d + i}) FOREACH (x IN CASE WHEN i %% 3 = 0 THEN [1] ELSE [] END | SET n:Rare)", round))
		if got, ref := run(e, q), run(plain, q); !slices.Equal(got, ref) || len(got) == 0 {
			t.Fatalf("round %d: %v, want %v", round, got, ref)
		}
		run(e, "MATCH (n:Fresh) WHERE n.i % 2 = 0 DETACH DELETE n")
	}
}

// TestLabelMemoRemembers_4146: every verdict is found again, while the memo goes from its first
// few over the tables to the chunks, for ids that lie close and far apart.
func TestLabelMemoRemembers_4146(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, spread := range []uint64{5000, labelMemoMaxID} {
		m := new(nodeLabelMemo)
		want := map[uint64]bool{}
		for len(want) < 64*labelMemoSlots { // the table, then chunks
			id := r.Uint64N(spread)
			if holds, known := m.known(id); known {
				if h, ok := want[id]; !ok || h != holds {
					t.Fatalf("node %d after %d others: %v, tested %v, want %v", id, len(want), holds, ok, h)
				}
				continue
			}
			if _, ok := want[id]; ok {
				t.Fatalf("node %d is forgotten after %d others", id, len(want))
			}
			want[id] = r.IntN(2) == 0
			m.remember(id, want[id])
		}
		if m.more.chunks == nil {
			t.Fatal("the memo made no chunks: the test proves less than it says")
		}
		for id, h := range want {
			if holds, known := m.known(id); !known || holds != h {
				t.Errorf("node %d: %v, known %v, want %v", id, holds, known, h)
			}
		}
	}
}
