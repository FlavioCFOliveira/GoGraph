package metrics_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// opLogSize bounds the faultfs operation log of the durability tests; a
// commit performs a handful of WAL operations, so it retains far more than
// one commit's span.
const opLogSize = 1 << 15

// quietCheckpoints keeps the background checkpointer from writing the WAL
// during a commit's span: no size or age trigger fires in a test's lifetime.
func quietCheckpoints(o *paged.Options) {
	o.CheckpointWALBytes = 1 << 40
	o.CheckpointInterval = 24 * time.Hour
}

// coverage is the outcome of checking one commit's span of the operation log.
type coverage struct {
	writes, syncs int
	uncovered     []string // WAL writes with no later successful fsync of their file
}

// checkCoverage checks the operations of one commit's span — from the
// commit's start to its acknowledgement — that touch the WAL (paths with
// prefix walPath): every write must be followed, inside the span, by a
// successful Sync of the same file. A Sync answered without reaching the disk
// (faultfs KindSyncLied) covers nothing.
func checkCoverage(ops []faultfs.Op, walPath string) coverage {
	var c coverage
	for i, op := range ops {
		if !strings.HasPrefix(op.Path, walPath) {
			continue
		}
		switch op.Kind {
		case faultfs.KindSync:
			c.syncs++
		case faultfs.KindWrite:
			c.writes++
			covered := false
			for _, later := range ops[i+1:] {
				if later.Kind == faultfs.KindSync && later.Path == op.Path {
					covered = true
					break
				}
			}
			if !covered {
				c.uncovered = append(c.uncovered, op.String())
			}
		}
	}
	return c
}

// span returns the logged operations after sequence number after, failing t
// when the log no longer holds the first of them.
func span(t testing.TB, ctl *faultfs.Controller, after uint64) []faultfs.Op {
	t.Helper()
	log := ctl.Log()
	if len(log) > 0 && log[0].Seq > after+1 {
		t.Fatalf("the operation log starts at %d, after the span start %d: raise opLogSize", log[0].Seq, after+1)
	}
	for i, op := range log {
		if op.Seq > after {
			return log[i:]
		}
	}
	return nil
}

// lastSeq returns the sequence number of the newest logged operation.
func lastSeq(ctl *faultfs.Controller) uint64 {
	log := ctl.Log()
	if len(log) == 0 {
		return 0
	}
	return log[len(log)-1].Seq
}

// commitSpans commits n small transactions on s one at a time and returns the
// coverage of each acknowledged commit's span.
func commitSpans(ctx context.Context, t *testing.T, s *storetest.Store[string, int64], n int, payload string) []coverage {
	t.Helper()
	g := s.Graph()
	walPath := g.Components().WALPath
	out := make([]coverage, 0, n)
	for i := range n {
		before := lastSeq(s.Faults())
		props := []paged.Property{{Key: "p", Value: value.StringValue(payload)}}
		var err error
		if i%2 == 0 {
			err = g.Update(ctx, func(tx *pagedTx) error {
				_, err := tx.CreateNode(ctx, []string{"Dur"}, props)
				return err
			})
		} else {
			var tx *pagedTx
			if tx, err = g.Begin(ctx); err == nil {
				if _, err = tx.CreateNode(ctx, []string{"Dur"}, props); err == nil {
					err = tx.Commit(ctx)
				} else {
					err = errors.Join(err, tx.Rollback(ctx))
				}
			}
		}
		if err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		out = append(out, checkCoverage(span(t, s.Faults(), before), walPath))
	}
	return out
}

// durableStore opens a simdisk store whose filesystem operations are logged
// and whose background checkpointer stays quiet.
func durableStore(t *testing.T, env *testfw.Env, extra ...storetest.Option) *storetest.Store[string, int64] {
	t.Helper()
	opts := append([]storetest.Option{
		storetest.WithBackend(storetest.BackendSim),
		storetest.WithFaults(&faultfs.Config{LogSize: opLogSize}),
		storetest.WithTune(quietCheckpoints),
	}, extra...)
	return storetest.Open[string, int64](t, env, opts...)
}

// TestCommitSyncCoverage: with every operation of the store's filesystem seams
// logged in order, each of a series of acknowledged commits wrote the WAL
// and every WAL write of its span was followed, before the acknowledgement, by
// a successful fsync of the same file. The detector row arms faultfs
// LieOnSync on the WAL — its fsyncs return nil without reaching the disk,
// logged as lied — and the same check reports every commit uncovered.
func TestCommitSyncCoverage(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	n := testfw.AtLeast(r, 30)
	payload := randgen.String(r, randgen.ASCII, 128)

	s := durableStore(t, env)
	for i, c := range commitSpans(ctx, t, s, n, payload) {
		if c.writes == 0 || c.syncs == 0 {
			t.Fatalf("commit %d: %d WAL writes and %d fsyncs in its span: the commit did not reach the WAL durably", i, c.writes, c.syncs)
		}
		if len(c.uncovered) > 0 {
			t.Fatalf("commit %d was acknowledged with WAL writes no fsync covered:\n%s", i, strings.Join(c.uncovered, "\n"))
		}
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	t.Run("LieOnSync", func(t *testing.T) {
		env := testfw.Begin(t)
		ctx := ctxFor(t)
		s := durableStore(t, env, storetest.WithEpilogueCrash(storetest.CrashProcess))
		walPath := s.Graph().Components().WALPath
		s.Faults().LieOnSync(func(p string) bool { return strings.HasPrefix(p, walPath) })
		detected := 0
		spans := commitSpans(ctx, t, s, n, payload)
		for _, c := range spans {
			if len(c.uncovered) > 0 {
				detected++
			}
		}
		if detected != len(spans) {
			t.Fatalf("with the WAL's fsyncs lied about, the check found %d of %d commits uncovered, want all", detected, len(spans))
		}
		env.AddNote(fmt.Sprintf("metrics.lieOnSync detected=%d", detected))
		if err := s.Close(ctx); err != nil {
			t.Fatalf("close: %v", err)
		}
	})
}

// groupRounds is the number of rounds per level of TestGroupCommitSyncs.
const groupRounds = 20

// TestGroupCommitSyncs: at every published level N, 20 rounds release N
// committers at once, each committing one small transaction; the WAL's
// successful data syncs during a round never exceed N. The average per round
// for N = 8 is logged.
func TestGroupCommitSyncs(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env, storetest.WithTune(quietCheckpoints))
	g := s.Graph()
	wal := g.Components().WAL
	for _, level := range stress.Levels(env) {
		var total uint64
		for round := range groupRounds {
			errs := make([]error, level)
			var start, wg sync.WaitGroup
			start.Add(1)
			before := wal.Stats().Syncs
			for w := range level {
				wg.Add(1)
				go func() {
					defer wg.Done()
					start.Wait()
					errs[w] = g.Update(ctx, func(tx *pagedTx) error {
						_, err := tx.CreateNode(ctx, []string{"Group"}, nil)
						return err
					})
				}()
			}
			start.Done()
			wg.Wait()
			syncs := wal.Stats().Syncs - before
			if err := errors.Join(errs...); err != nil {
				t.Fatalf("level %d round %d: %v", level, round, err)
			}
			if syncs > uint64(level) {
				t.Fatalf("level %d round %d: %d committers caused %d WAL syncs", level, round, level, syncs)
			}
			total += syncs
		}
		t.Logf("group commit: N=%d committers, %.2f WAL syncs per round on average over %d rounds", level, float64(total)/groupRounds, groupRounds)
		env.AddNote(fmt.Sprintf("metrics.groupCommit N=%d avgSyncs=%.2f", level, float64(total)/groupRounds))
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestWriteAmplification logs, for a workload of committed string properties,
// the data-file bytes and the WAL bytes written per committed logical byte
// (the property payloads), after a checkpoint has written the pages back.
// It gates nothing (CLAUDE.md: efficiency figures are reported); it fails only
// when the workload wrote nothing.
func TestWriteAmplification(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env, storetest.WithTune(quietCheckpoints))
	g := s.Graph()
	c := g.Components()
	ctl := s.Faults()
	if err := c.Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	files0, wal0 := ctl.BytesWritten(), c.WAL.Stats().Bytes
	var logical int64
	for range testfw.AtLeast(r, 40) {
		if err := g.Update(ctx, func(tx *pagedTx) error {
			for range 8 {
				v := randgen.String(r, randgen.ASCII, 512)
				logical += int64(len(v))
				if _, err := tx.CreateNode(ctx, []string{"Amp"}, []paged.Property{{Key: "v", Value: value.StringValue(v)}}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	walBytes := int64(c.WAL.Stats().Bytes - wal0)
	dataBytes := ctl.BytesWritten() - files0 - walBytes
	if logical == 0 || walBytes <= 0 {
		t.Fatalf("logical %d bytes, WAL %d bytes: the workload wrote nothing", logical, walBytes)
	}
	t.Logf("write amplification: %d logical bytes; data files %d bytes (%.2f per logical byte); WAL %d bytes (%.2f per logical byte)",
		logical, dataBytes, float64(dataBytes)/float64(logical), walBytes, float64(walBytes)/float64(logical))
	env.AddNote(fmt.Sprintf("metrics.writeAmp data=%.2f wal=%.2f", float64(dataBytes)/float64(logical), float64(walBytes)/float64(logical)))
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}
