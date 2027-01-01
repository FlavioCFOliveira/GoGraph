package paged

import (
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestGroupNotesTheTopologyBeforeItPublishes: the leader of a round publishes commits that change the topology, whose
// owners are still asleep. Each is noted in the clock before a snapshot can see it: a reader that takes its
// instant and then the newest change of the topology finds that no older than the newest such commit it
// sees. Without that a structure built before the commit would be taken for a current one.
func TestGroupNotesTheTopologyBeforeItPublishes(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g, err := OpenInMemory(t.Context(), Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, &Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := g.c
	const n = 8
	for round := range testfw.AtLeast(r, 300) {
		group := make([]wal.GroupMember, n)
		var newest, last uint64 // of the commits that change the topology, and of all
		for i := range group {
			txid, info, err := c.Status.Begin(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			m := &commitMember{c: c, info: info, deltas: new(count.TxDeltas), txid: txid, ts: c.Clock.AllocateFor(info, false), reshaped: r.IntN(2) == 0}
			if m.reshaped {
				newest = m.ts
			}
			last, group[i] = m.ts, m
		}
		r.Shuffle(n, func(i, j int) { group[i], group[j] = group[j], group[i] })
		leader := member(group[0])
		var wg sync.WaitGroup
		began := make(chan struct{})
		wg.Go(func() {
			for first := true; ; first = false {
				seen := c.Clock.ReadTS()
				noted := c.Clock.TopologyCommitTS()
				if first {
					close(began)
				}
				if seen >= last {
					if noted < newest {
						t.Errorf("round %d: a snapshot at %d sees the change of the topology at %d, and the newest noted is %d", round, seen, newest, noted)
					}
					return
				}
			}
		})
		<-began
		leader.PublishGroup(group)
		if got := c.Clock.TopologyCommitTS(); got < newest { // no owner has run
			t.Errorf("round %d: the leader has published the change of the topology at %d, and the newest noted is %d", round, newest, got)
		}
		wg.Wait()
		for _, x := range group {
			if m := member(x); m.state != announced {
				t.Fatalf("commit %d is left in state %d", m.ts, m.state)
			} else if err := c.Status.Release(m.txid); err != nil {
				t.Fatal(err)
			} else if err := c.Status.Forget(m.txid); err != nil {
				t.Fatal(err)
			}
		}
		if t.Failed() {
			break
		}
	}
	if err := g.Close(t.Context()); err != nil {
		t.Error(err)
	}
}
