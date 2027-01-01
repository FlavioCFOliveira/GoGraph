package mvccwrite

// checkpoint_under_writers_test.go — what a running checkpointer costs the write
// path, and the instrument rmp #2349's fix had to be measured on.
//
// On the paged engine (sprint 382, #3505) the checkpointer is the fuzzy
// checkpoint of the store itself (checkpoint.Paged): it takes no commit lock and
// writes back dirty pages behind a redo point, so the arm measures what that
// write-back and its WAL forcing cost the writers. The history below describes
// the in-memory engine's three-phase checkpoint this benchmark was built for.
//
// # Why this benchmark exists
//
// rmp #2349 fixed an ACID Durability defect by making the checkpoint's phase-1
// window WAIT, under the store's commit lock, until no transaction is between its
// WAL fsync and its MVCC publish. Waiting under a lock every writer needs is a cost,
// and the ticket required it to be measured rather than argued about.
//
// BenchmarkWriteScaling cannot measure it: neither of its wirings runs a
// checkpointer, so the fix is unreachable there. That is itself worth stating — the
// commit path is not touched by the fix, so parity on BenchmarkWriteScaling/wal is
// the expected result and not evidence about this cost. The cost is paid only while a
// checkpoint holds the commit lock, so the instrument has to have one running.
//
// # What it measures
//
// Engine write throughput, WAL-backed, with a checkpointer firing continuously in
// the background for the whole timed arm. The checkpoint interval is deliberately
// aggressive — far above any production cadence — so that the fraction of wall-clock
// time spent inside a phase-1 window is large enough for a change in that window's
// duration to be visible at all. A benchmark tuned to a realistic cadence would
// dilute the very quantity it exists to detect.
//
// Read it as a RATIO against the checkpointer-free arm of the same shape, which is
// reported alongside it: the interesting number is what fraction of throughput the
// checkpointer takes, not the absolute commits/s.

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// cpRig is a WAL-backed engine plus the checkpointer wired the production way:
// the capture and truncate windows run under the store's own commit serialisation
// and the mapper codec makes the snapshot self-sufficient, so the WAL is genuinely
// truncated and phase 3 does real work.
type cpRig struct {
	eng *cypher.Engine
	// trigger requests one checkpoint from the store's checkpointer and waits
	// for it; checkpoints reads its completed count. Both nil without one.
	trigger     func(context.Context) error
	checkpoints func() uint64
	stop        func()
}

// newCPRig opens a durable paged store (store.OpenPagedCtx). Without the
// checkpointer, its WAL-size and age triggers are held off so no checkpoint
// runs; with it, the defaults stand and the benchmark's driver triggers
// checkpoints back to back through the store's own checkpointer
// (checkpoint.Paged.TriggerCtx).
func newCPRig(tb testing.TB, withCheckpointer bool) *cpRig {
	tb.Helper()
	var popts *paged.Options
	if !withCheckpointer {
		popts = &paged.Options{CheckpointWALBytes: 1 << 62, CheckpointInterval: 1 << 62}
	}
	o, err := store.OpenPagedCtx(context.Background(), filepath.Join(tb.TempDir(), "db"), fixture.StoreOptions(nil), popts)
	if err != nil {
		tb.Fatalf("store.OpenPagedCtx: %v", err)
	}
	var once sync.Once
	closeDB := func() {
		once.Do(func() {
			if err := o.Close(); err != nil {
				tb.Errorf("store close: %v", err)
			}
		})
	}
	tb.Cleanup(closeDB) // close before the directory is removed (rmp #3095)
	r := &cpRig{eng: cypher.NewEngine(o.Graph()), stop: closeDB}
	if withCheckpointer {
		cp := o.Paged().Components().Checkpoint
		r.trigger = cp.TriggerCtx
		r.checkpoints = func() uint64 { return cp.Stats().Checkpoints }
	}
	return r
}

// BenchmarkCheckpointUnderWriters reports engine write throughput with and without
// a checkpointer running, at several writer counts.
//
// The `cp=on` arms drive a goroutine that triggers checkpoints back to back for the
// duration of the timed section. Every trigger is a full three-phase checkpoint,
// two of whose phases take the store's commit lock — so the writers contend with it
// exactly as they would in production, only far more often.
func BenchmarkCheckpointUnderWriters(b *testing.B) {
	for _, on := range []bool{false, true} {
		name := "cp=off"
		if on {
			name = "cp=on"
		}
		b.Run(name, func(b *testing.B) {
			for _, writers := range []int{1, 4, 16} {
				b.Run(fmt.Sprintf("writers=%d", writers), func(b *testing.B) {
					r := newCPRig(b, on)
					defer r.stop()
					warmUp(b, r.eng)
					ctx := context.Background()
					perWriter := (b.N + writers - 1) / writers

					// The checkpoint driver runs only across the timed section, so
					// setup and teardown are not attributed to it.
					done := make(chan struct{})
					var driver sync.WaitGroup
					if on {
						driver.Add(1)
						go func() {
							defer driver.Done()
							for {
								select {
								case <-done:
									return
								default:
								}
								// TriggerCtx, not Trigger: a checkpointer stopped
								// under us must not park this goroutine.
								tctx, cancel := context.WithTimeout(ctx, 30*time.Second)
								_ = r.trigger(tctx)
								cancel()
							}
						}()
					}

					b.ResetTimer()
					got, err := runArm(writers, perWriter, func(writer, i int) error {
						return commit(ctx, r.eng, writer, i)
					})
					b.StopTimer()
					close(done)
					driver.Wait()

					if err != nil {
						b.Fatalf("writer failed: %v", err)
					}
					if got.commits == 0 {
						b.Fatal("no commits made")
					}
					if on {
						// Non-vacuity: an arm in which no checkpoint ran measures the
						// cp=off shape under a different name and must not be read as
						// evidence about the checkpointer.
						if n := r.checkpoints(); n == 0 {
							b.Fatal("no checkpoint completed during the timed arm: this " +
								"arm measured nothing about the checkpointer")
						} else {
							b.ReportMetric(float64(n), "checkpoints")
						}
					}
					b.ReportMetric(got.commitsPerSec(), "commits/s")
					b.ReportMetric(got.nsPerCommit(), "ns/commit")
				})
			}
		})
	}
}
