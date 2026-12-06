package lpg

// pool_counters_bench_test.go — the A/B for rmp #3183 on the commitApplySnaps
// pool: a versioned write whose CommitApplier asks for no shard lock, which is
// exactly the commit that borrows its snapshot from Graph.commitApplySnaps.
// implicitCtx is measured by the existing BenchmarkDirectWriteUncontended.
//
//	go test -run '^$' -bench 'BenchmarkPoolSite_' -benchmem ./graph/lpg/
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// lockFreeApplier is a CommitApplier that asks for no shard lock and does no
// work, so a commit carrying it takes its snapshot from commitApplySnaps.
type lockFreeApplier struct{}

func (lockFreeApplier) CommitApplyShards(CommitNodes) uint64 { return 0 }
func (lockFreeApplier) ApplyCommitted(*Snapshot)             {}
func (lockFreeApplier) Committed(uint64)                     {}
func (lockFreeApplier) DiscardCommitted()                    {}

func BenchmarkPoolSite_CommitApplySnaps(b *testing.B) {
	g := New[string, float64](adjlist.Config{})
	b.Cleanup(func() { _ = g.Close() })
	if err := g.AddNode("n"); err != nil {
		b.Fatal(err)
	}
	vals := [2]PropertyValue{StringValue("a"), StringValue("b")}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		if err := g.ApplyVersioned(func(tx WriteTx) error {
			if err := g.Writer(tx).SetNodeProperty("n", "k", vals[i&1]); err != nil {
				return err
			}
			tx.SetCommitApplier(lockFreeApplier{})
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
}
