package checkpoint_test

// Tests of the final checkpoint that is left out when it would change nothing ([checkpoint.Paged.Close]).
// Layer: short.

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// closeCounting closes s and returns the stamps and the fsyncs of data files that the close made.
func closeCounting(t *testing.T, s *store) (stamps, syncs int64) {
	t.Helper()
	var st, sy atomic.Int64
	s.fs.set(&ioHooks{onStamp: func() { st.Add(1) }, onSync: func(string) error { sy.Add(1); return nil }})
	err := s.g.Close(t.Context())
	s.g = nil
	if err != nil {
		t.Fatalf("close store: %v", err)
	}
	return st.Load(), sy.Load()
}

// TestReadOnlySessionWritesNothingAtClose: a session that only reads closes without a stamp and without an
// fsync of a data file. The session that comes first after a write may still write the pages that recovery
// has redone from the last checkpoint's own records. A store closed so opens without redo and is sound; one write brings
// the checkpoint back.
func TestReadOnlySessionWritesNothingAtClose(t *testing.T) {
	testfw.Begin(t)
	dir := t.TempDir()
	createStore(t, dir)
	session := func(work func(s *store)) (stamps, syncs int64) {
		t.Helper()
		s, err := openStore(t, dir, storeOptions(t))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		work(s)
		return closeCounting(t, s)
	}
	const nodes = 20
	write := func(s *store) { commitNodes(t, s.g, nodes, 100) }
	reads := 0
	read := func(s *store) {
		snap := s.g.BeginRead()
		defer s.g.EndRead(snap)
		rv, ok := s.g.PagedView(snap).(*paged.ReadView[string, struct{}])
		if !ok {
			t.Fatalf("PagedView returned %T", s.g.PagedView(snap))
		}
		n, err := rv.Order(t.Context())
		if err != nil || n == 0 {
			t.Fatalf("%d nodes, %v", n, err)
		}
		reads++
	}
	if stamps, syncs := session(write); stamps == 0 || syncs == 0 {
		t.Fatalf("a session that wrote closed with %d stamps and %d fsyncs of data files", stamps, syncs)
	}
	session(read)
	for range 2 {
		stamps, syncs := session(func(s *store) {
			if r := s.c.Recovery; r == nil || r.Stats.Applied+r.Stats.Images+r.Stats.Inits != 0 || !r.EndsAtCheckpoint {
				t.Errorf("the open redid something: %+v", r)
			}
			read(s)
		})
		if stamps != 0 || syncs != 0 {
			t.Errorf("a session that only read closed with %d stamps and %d fsyncs of data files, want none", stamps, syncs)
		}
	}
	rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: true})
	if err != nil || !rep.OK() || rep.Recovered {
		t.Fatalf("the store after sessions that only read: %+v, %v", rep, err)
	}
	if stamps, syncs := session(write); stamps == 0 || syncs == 0 {
		t.Errorf("one write after them, and the close made %d stamps and %d fsyncs", stamps, syncs)
	}
	if reads != 3 {
		t.Fatalf("%d sessions read", reads)
	}
}

// TestCloseRunsANeededCheckpoint: each thing that leaves work for the final checkpoint makes it run, and
// nothing else does.
func TestCloseRunsANeededCheckpoint(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, s *store, cp *checkpoint.Paged, failStamp *atomic.Bool)
		runs bool
	}{
		{name: "nothing", do: func(*testing.T, *store, *checkpoint.Paged, *atomic.Bool) {}},
		{name: "a commit", runs: true, do: func(t *testing.T, s *store, _ *checkpoint.Paged, _ *atomic.Bool) {
			commitNodes(t, s.g, 1, 10)
		}},
		{name: "a failed checkpoint", runs: true, do: func(t *testing.T, _ *store, cp *checkpoint.Paged, failStamp *atomic.Bool) {
			failStamp.Store(true)
			if err := cp.RunOnce(t.Context()); !errors.Is(err, errStamp) {
				t.Fatalf("checkpoint: %v, want the injected failure", err)
			}
			failStamp.Store(false)
		}},
		{name: "a page changed without a record", runs: true, do: func(t *testing.T, s *store, _ *checkpoint.Paged, _ *atomic.Bool) {
			f, err := s.c.Pager.LatchExclusive(t.Context(), pagefile.FileKindNodes, pagefile.MetaPageNo)
			if err != nil {
				t.Fatal(err)
			}
			s.c.Frames.MarkDirty(f, uint64(s.c.WAL.InsertPos()))
			s.c.Frames.ExclusiveRelease(f)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			s := newStore(t)
			commitNodes(t, s.g, 5, 100)
			s.c.Purger.Close() // its records would come at any time
			s.c.Rollback.Close()
			var failStamp atomic.Bool
			cp := stampedCheckpointer(t, s, &failStamp)
			for range 2 { // the second one writes what the first has logged
				if err := cp.RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
			}
			tc.do(t, s, cp, &failStamp)
			before := cp.Stats().Checkpoints
			if err := cp.Close(ctx); err != nil {
				t.Fatal(err)
			}
			if ran := cp.Stats().Checkpoints > before; ran != tc.runs {
				t.Errorf("the close ran a checkpoint: %t, want %t", ran, tc.runs)
			}
		})
	}
}

var errStamp = errors.New("injected stamp failure")

// stampedCheckpointer returns a checkpointer over s whose stamps fail while fail is set.
func stampedCheckpointer(t *testing.T, s *store, fail *atomic.Bool) *checkpoint.Paged {
	t.Helper()
	cp, err := checkpoint.NewPaged(&checkpoint.PagedConfig{
		WAL: s.c.WAL, Pager: s.c.Pager, Frames: s.c.Frames, Status: s.c.Status, Clock: s.c.Clock, ATT: s.c.ATT,
		Stamp: func(k pagefile.FileKind, seq, lineage, redoPos uint64) error {
			if fail.Load() {
				return errStamp
			}
			return s.c.Files.WriteStamp(k, seq, lineage, redoPos)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cp.Stop)
	return cp
}
