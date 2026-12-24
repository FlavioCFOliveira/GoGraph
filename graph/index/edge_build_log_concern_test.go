package index

// edge_build_log_concern_test.go — rmp #3720: a relationship-index build log
// keeps one record per pair, and a later change to the pair that does not
// concern the index must not replace the earlier change that does.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// replayRecord is one replayed build-log entry: the change and its capture.
type replayRecord struct {
	cur any
	c   Change
}

// changeSubscriber records every replayed change with its capture.
type changeSubscriber struct{ replayed []replayRecord }

func (*changeSubscriber) Kind() string { return "pair" }
func (*changeSubscriber) Apply(Change) {}
func (s *changeSubscriber) ApplyResolved(c Change, cur any, _ bool) {
	s.replayed = append(s.replayed, replayRecord{c: c, cur: cur})
}

// TestEdgeBuildLog_NonConcerningChangeKeepsPairRecord pins that the replay
// receives, per pair, the latest change the resolver declared concerning:
// a later non-concerning change (resolver answer nil) on the same pair, in
// either orientation, by a stateful or a stateless delivery, neither replaces
// it nor takes a slot of its own.
func TestEdgeBuildLog_NonConcerningChangeKeepsPairRecord(t *testing.T) {
	testfw.Begin(t)
	const typeR, typeS = 1, 2
	concerning := Change{Op: OpAddEdgeLabel, Node: 1, Dst: 2, Label: typeR}
	later := Change{Op: OpAddEdgeLabel, Node: 2, Dst: 1, Label: typeS}
	other := Change{Op: OpAddEdgeLabel, Node: 7, Dst: 8, Label: typeS}
	cases := []struct {
		deliver func(m *Manager, c Change)
		name    string
	}{
		{name: "stateful", deliver: func(m *Manager, c Change) {
			m.ApplyBatchInState([]Change{c}, stubState{})
			m.FinishApplied(1)
		}},
		{name: "stateless-batch", deliver: func(m *Manager, c Change) {
			m.ApplyBatchInState([]Change{c}, nil)
			m.FinishApplied(1)
		}},
		{name: "apply", deliver: func(m *Manager, c Change) { m.Apply(c) }},
		{name: "apply-batch", deliver: func(m *Manager, c Change) { m.ApplyBatch([]Change{c}) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			m := NewManager()
			// The resolver stands in for relprop.Index.Capture of an :R index:
			// nil for a change of another type, the change's label otherwise.
			l := m.BeginEdgeBuild(func(c Change, _ NodeState) any {
				if c.Label != typeR {
					return nil
				}
				return c.Label
			})
			defer m.AbandonBuild(l)
			tc.deliver(m, concerning)
			tc.deliver(m, later)
			tc.deliver(m, other)
			if got := l.Len(); got != 1 {
				t.Fatalf("log holds %d records, want 1 (only the concerning change of pair {1,2})", got)
			}
			sub := &changeSubscriber{}
			if err := m.FinishBuild(l, func(reg RegisterFunc) error { return reg("x", sub) }); err != nil {
				t.Fatal(err)
			}
			if len(sub.replayed) != 1 {
				t.Fatalf("replayed %d records, want 1: %+v", len(sub.replayed), sub.replayed)
			}
			if r := sub.replayed[0]; r.c != concerning || r.cur != uint32(typeR) {
				t.Fatalf("replayed %+v, want the concerning change %+v with capture %d", r, concerning, typeR)
			}
		})
	}
}
