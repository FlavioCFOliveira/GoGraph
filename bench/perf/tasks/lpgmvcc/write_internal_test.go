package lpgmvcc

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// TestWriteClassifiesConflicts: a write that collides with another open
// transaction returns a conflict matching mvcc.ErrSerializationConflict under
// hot keys (an expected outcome) and one that matches nothing expected under
// disjoint keys (a run failure); both are accounted as one abort, and the
// engine's abort counter agrees.
func TestWriteClassifiesConflicts(t *testing.T) {
	s, err := open(context.Background(), 8, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	peer := s.g.BeginVersionedTx()
	if err := s.g.Writer(peer).SetNodeProperty(s.keys[0], propV, lpg.Int64Value(-7)); err != nil {
		t.Fatal(err)
	}
	set := func(wv lpg.WriteView[string, float64]) error {
		return wv.SetNodeProperty(s.keys[0], propV, lpg.Int64Value(-8))
	}
	hot := s.write(context.Background(), s.g.NewSession(), keysHot, false, set)
	if !errors.Is(hot, mvcc.ErrSerializationConflict) {
		t.Fatalf("hot keys: %v, want a serialization conflict", hot)
	}
	dis := s.write(context.Background(), s.g.NewSession(), keysDisjoint, false, set)
	if dis == nil || errors.Is(dis, mvcc.ErrSerializationConflict) || errors.Is(dis, lpg.ErrDirectWriteConflict) {
		t.Fatalf("disjoint keys: %v, want an error matching no expected conflict", dis)
	}
	s.g.EndVersionedTx(peer)
	if got := s.aborts.Load(); got != 2 {
		t.Fatalf("accounted %d aborts, want 2", got)
	}
	if got := fixture.PagedOf(s.g).WriteCounts().Aborts - s.base.Aborts; got != 2 {
		t.Fatalf("engine aborted %d, want 2", got)
	}
}

// TestVerifyNodesMatchesCreations: MVCCVerify's node check accepts a graph
// that gained exactly the nodes NodeCreate counted and rejects a count with
// no node behind it — what NodeCreate(keys: "hot") reported, one node per
// execution against a graph that gained none (rmp #3278, F7).
func TestVerifyNodesMatchesCreations(t *testing.T) {
	ctx := context.Background()
	s, err := open(ctx, 8, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	f := &family{}
	sess := s.g.NewSession()
	for i := range 3 {
		body, _, abandon, err := f.nodeCreate(s, perf.Worker{Index: i, Width: 3}, 0, keysDisjoint)
		if err != nil || abandon {
			t.Fatalf("plan: %v, abandon %v", err, abandon)
		}
		if err := s.write(ctx, sess, keysDisjoint, false, body); err != nil {
			t.Fatal(err)
		}
		s.created.Add(1)
	}
	if err := s.verifyNodes(); err != nil {
		t.Fatal(err)
	}
	s.created.Add(1) // a counted creation that created nothing
	if err := s.verifyNodes(); !errors.Is(err, ErrVerify) {
		t.Fatalf("verifyNodes accepted a counted node that does not exist: %v", err)
	}
}

// TestNodeCreateRejectsHotKeys: NodeCreate(keys: "hot") is a bind error.
func TestNodeCreateRejectsHotKeys(t *testing.T) {
	reg := perf.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatal(err)
	}
	for keys, ok := range map[string]bool{keysHot: false, keysDisjoint: true} {
		sc, err := script.Parse("nc.bench", strings.NewReader("seed = 1\nscale = tiny\n---\nMVCCOpen\nNodeCreate(keys: \""+keys+"\")\n"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = perf.Bind(sc, reg)
		if (err == nil) != ok {
			t.Fatalf("keys %q: bind error %v", keys, err)
		}
	}
}

// TestPropGetIsASnapshotRead: PropGet reads the committed value while another
// transaction holds an uncommitted write to the same node, and opens no write
// transaction: the engine's write outcome counters do not move (rmp #3277,
// R1).
func TestPropGetIsASnapshotRead(t *testing.T) {
	ctx := context.Background()
	reg := perf.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatal(err)
	}
	sc, err := script.Parse("pg.bench", strings.NewReader("seed = 1\nscale = tiny\n---\nMVCCOpen(hot: 2)\n[ { PropGet(keys: \"hot\") } : 16 ] : 8\nMVCCVerify\n"))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := perf.Bind(sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	var sink recSink
	var e perf.Engine
	if err := e.Run(ctx, plan, &sink); err != nil {
		t.Fatal(err)
	}
	reads := int64(0)
	for _, r := range sink.recs {
		if strings.HasPrefix(r.Task, "PropGet") {
			reads += r.Count
			if r.Expected != 0 {
				t.Fatalf("a read recorded %d expected conflicts", r.Expected)
			}
		}
	}
	if reads != 16*8 {
		t.Fatalf("%d reads counted, want %d", reads, 16*8)
	}

	s, err := open(ctx, 8, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	peer := s.g.BeginVersionedTx()
	if err := s.g.Writer(peer).SetNodeProperty(s.keys[0], propV, lpg.Int64Value(-7)); err != nil {
		t.Fatal(err)
	}
	before := fixture.PagedOf(s.g).WriteCounts()
	snap, err := s.g.NewSession().BeginReadCtx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	v, ok := s.g.GetNodePropertyAsOf(s.keys[0], propV, snap)
	s.g.EndRead(snap)
	after := fixture.PagedOf(s.g).WriteCounts()
	s.g.EndVersionedTx(peer)
	if x, _ := v.Int64(); !ok || x != 0 {
		t.Fatalf("read %v (%v), want the committed 0", v, ok)
	}
	if after.Commits != before.Commits || after.Aborts != before.Aborts || after.Writers != before.Writers {
		t.Fatalf("the read moved the write counters: %+v -> %+v", before, after)
	}
}

// recSink keeps every emitted record.
type recSink struct {
	mu   sync.Mutex
	recs []perf.Record
}

func (s *recSink) Emit(rec perf.Record) error { //nolint:gocritic // hugeParam: perf.Sink takes the record by value
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, rec)
	return nil
}

func (*recSink) ClearStats() error { return nil }
