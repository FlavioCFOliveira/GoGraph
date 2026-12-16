package sim

// paged_checkpoint_crash_test.go — crashes inside the paged fuzzy checkpoint
// and its background triggers (sprint 382 task 3512; replaces the deleted
// checkpoint cadence, crash-storm and crash families, D561).
//
// A fuzzy checkpoint's durable steps are fsyncs (store/checkpoint/paged.go):
// the data files after the flush (step 2), the WAL after the CHECKPOINT record
// (step 4), the control file's temporary copy before its rename (step 5).
// [TestSimPagedCheckpointCrashes] parks the k-th fsync a checkpoint issues on
// a [SyncGate], crashes the disk while it is parked — so the fsync never
// completes — and releases it; k runs from 1 until a checkpoint completes
// without reaching its gate, so every fsync step is crashed once. The crashes
// accumulate on one disk (a storm): each reopen must hold exactly the last
// acknowledged commit and accept new ones. Two further rows crash after the
// control file's rename with its directory fsync lost, and after a complete
// checkpoint. The kill -9 points of the same steps (crashpoints) are in
// internal/crashinject (TestPagedCrashWriters).

import (
	"context"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// checkpointGateTimeout bounds every wait of the crash rows on the engine.
const checkpointGateTimeout = 30 * time.Second

func TestSimPagedCheckpointCrashes(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	for _, mode := range simCrashModes {
		t.Run(mode.String(), func(t *testing.T) {
			ctx := t.Context()
			d, w := newSimPagedStore(t, 30+uint64(mode), nil)
			rng := NewSeed(300 + uint64(mode))
			w.commit(t, 6)
			// One complete checkpoint first: the storm's commits then rewrite
			// durable pages in place, so a crash during the flush can tear them.
			checkpointSim(t, w.g)
			crashed, torn := 0, 0
			for k := int64(1); ; k++ {
				if k > 64 {
					t.Fatal("no checkpoint completed within 64 fsyncs")
				}
				w.commit(t, 4) // pages for the checkpoint to flush
				gate := d.ArmSyncGateAt(k)
				done := make(chan error, 1)
				go func() { done <- w.g.Components().Checkpoint.RunOnce(context.WithoutCancel(ctx)) }()
				select {
				case err := <-done:
					gate.Release()
					d.ArmSyncGateAt(0)
					if err != nil {
						t.Fatalf("checkpoint %d: %v", k, err)
					}
					if gate.Fired() {
						t.Fatalf("fsync %d was gated outside the checkpoint", k)
					}
					t.Logf("checkpoint completed after %d crashed fsync steps", crashed)
				case <-gate.Reached():
					n := crashSim(t, d, mode, rng)
					torn += n
					gate.Release()
					select {
					case err := <-done:
						t.Logf("fsync %d crashed (%s, %d pages torn): checkpoint returned %v", k, mode, n, err)
					case <-time.After(checkpointGateTimeout):
						t.Fatalf("the checkpoint did not return after the crash at fsync %d", k)
					}
					closeCrashed(t, w.g)
					reopenRecovered(t, d, w)
					crashed++
					continue
				case <-time.After(checkpointGateTimeout):
					t.Fatalf("checkpoint %d neither completed nor reached its gate", k)
				}
				break
			}
			if crashed < 3 {
				t.Fatalf("only %d fsync steps crashed: the data-file, record and control fsyncs are not all covered", crashed)
			}
			if mode == simCrashTorn && torn == 0 {
				t.Fatal("no page was torn by a crash during the flush: the torn mode is vacuous")
			}

			// The control file renamed, its directory fsync lost.
			w.commit(t, 4)
			before := d.DirSyncFaultCount()
			d.ArmParentDirSyncFaultForPath(wal.ControlPath(simWALBase))
			if err := w.g.Components().Checkpoint.RunOnce(ctx); err == nil {
				t.Fatal("a checkpoint whose control-file directory fsync failed succeeded")
			}
			if d.DirSyncFaultCount() != before+1 {
				t.Fatal("the control-file directory fsync fault never fired")
			}
			crashSim(t, d, mode, rng)
			closeCrashed(t, w.g)
			reopenRecovered(t, d, w)

			// A complete checkpoint, then commits, then the crash.
			w.commit(t, 4)
			checkpointSim(t, w.g)
			w.commit(t, 2)
			crashSim(t, d, mode, rng)
			closeCrashed(t, w.g)
			reopenRecovered(t, d, w)
			w.commit(t, 2)
			closeClean(t, w.g)
		})
	}
}

// openSimPagedWith opens the store on d with base options.
func openSimPagedWith(t *testing.T, d *SimDisk, base *paged.Options) *simPGraph {
	t.Helper()
	g, err := OpenSimPaged(t.Context(), d, simPagedDir, simPagedCfg(), base)
	if err != nil {
		t.Fatalf("open paged store on the sim disk: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = g.Close(ctx) // cleanup after a failure: the failure is the report
	})
	return g
}

// awaitCheckpoints polls until g has completed more than n checkpoints and
// returns the time it took, failing after limit.
func awaitCheckpoints(t *testing.T, g *simPGraph, n uint64, limit time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for {
		st := g.Components().Checkpoint.Stats()
		if st.Checkpoints > n {
			return time.Since(start)
		}
		if st.Failures > 0 {
			t.Fatalf("background checkpoint failed: %s", st.LastError)
		}
		if time.Since(start) > limit {
			t.Fatalf("no background checkpoint within %v (stats %+v)", limit, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSimPagedCheckpointTriggers(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	const (
		walBytes = 96 << 10
		age      = 400 * time.Millisecond
		// fireLimit bounds the trigger latency: the size trigger polls every
		// 100 ms and the age trigger every age/4; the rest is the
		// checkpoint itself on a loaded -race run.
		fireLimit = 10 * time.Second
	)
	newStore := func(t *testing.T, seed uint64, o func(*paged.Options)) (*SimDisk, *simWorkload) {
		t.Helper()
		d := NewSimDisk(NewSeed(seed^diskSeedMix), 0)
		if err := CreatePagedStore(t.Context(), d, simPagedDir, pagefile.WeightEncoding{Kind: pagefile.WeightNone}); err != nil {
			t.Fatal(err)
		}
		base := simPagedBase()
		o(base)
		g := openSimPagedWith(t, d, base)
		return d, &simWorkload{g: g, m: &simModel{nodes: map[string]*simMNode{}, rels: map[string]bool{}}, seed: NewSeed(seed)}
	}

	t.Run("WAL size", func(t *testing.T) {
		d, w := newStore(t, 41, func(o *paged.Options) { o.CheckpointWALBytes = walBytes })
		cp, wlog := w.g.Components().Checkpoint, w.g.Components().WAL
		n0 := cp.Stats().Checkpoints
		commits := 0
		for {
			grown := wlog.InsertPos() - int64(cp.Stats().RedoLSN) //nolint:gosec // G115: a log position
			if grown >= walBytes {
				break
			}
			if got := cp.Stats().Checkpoints; got != n0 {
				t.Fatalf("checkpoint fired after %d WAL bytes, below the %d-byte trigger", grown, walBytes)
			}
			w.commit(t, 1)
			commits++
			if commits > 10_000 {
				t.Fatal("the WAL did not reach the trigger size")
			}
		}
		lat := awaitCheckpoints(t, w.g, n0, fireLimit)
		t.Logf("size trigger fired %v after the WAL passed %d bytes (%d commits)", lat, walBytes, commits)
		if st := cp.Stats(); st.RedoDistance >= walBytes {
			t.Fatalf("after the checkpoint the redo distance is %d, not below the trigger", st.RedoDistance)
		}
		d.CrashHost()
		closeCrashed(t, w.g)
		reopenRecovered(t, d, w)
		closeClean(t, w.g)
	})

	t.Run("age, then idle", func(t *testing.T) {
		opened := time.Now()
		d, w := newStore(t, 42, func(o *paged.Options) { o.CheckpointInterval = age })
		cp := w.g.Components().Checkpoint
		n0 := cp.Stats().Checkpoints
		w.commit(t, 1)
		awaitCheckpoints(t, w.g, n0, fireLimit)
		if since := time.Since(opened); since < age {
			t.Fatalf("age trigger fired %v after the open, before its %v interval", since, age)
		}
		// An idle log triggers nothing: no append since the last record.
		n1 := cp.Stats().Checkpoints
		time.Sleep(3 * age)
		if n2 := cp.Stats().Checkpoints; n2 != n1 {
			t.Fatalf("an idle log ran %d background checkpoints", n2-n1)
		}
		d.CrashHost()
		closeCrashed(t, w.g)
		reopenRecovered(t, d, w)
		closeClean(t, w.g)
	})
}
