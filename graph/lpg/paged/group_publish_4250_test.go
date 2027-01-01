package paged_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The publication of the commits of one fsync round (rmp #4250): durable before visible, visible before
// acknowledged, and the failure of one commit is its own.

// syncHookFS runs hook before each fsync of a log segment, which fails with its error.
type syncHookFS struct {
	paged.WALFS
	hook *atomic.Pointer[func() error]
}

func (f syncHookFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	x, err := f.WALFS.OpenFile(path, flag)
	if err != nil || !strings.HasSuffix(path, ".wal") {
		return x, err
	}
	return syncHookFile{x, f.hook}, nil
}

type syncHookFile struct {
	wal.WALFile
	hook *atomic.Pointer[func() error]
}

func (f syncHookFile) Sync() error {
	if h := f.hook.Load(); h != nil {
		if err := (*h)(); err != nil {
			return err
		}
	}
	return f.WALFile.Sync()
}

// open4250 opens the store on d, with a hook for the fsyncs of its log.
func open4250(t *testing.T, d *simdisk.Disk) (*store.Opened[int, int64], *atomic.Pointer[func() error]) {
	t.Helper()
	hook := new(atomic.Pointer[func() error])
	opts := initOptions(d)
	opts.WALFS = syncHookFS{opts.WALFS, hook}
	o, err := store.OpenPagedCtx(t.Context(), "/sim/s", intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return o, hook
}

// has4250 reports whether a new snapshot of g holds the node key.
func has4250(ctx context.Context, g *paged.Graph[int, int64], key int) (bool, error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return false, err
	}
	_, ok, err := tx.NodeID(ctx, key)
	return ok, errors.Join(err, tx.Rollback(ctx))
}

// TestGroupCommitOrder holds the fsync of a round that covers several commits. While it runs none of them is
// visible or acknowledged. Then the leader publishes them, the frontier moves in order, and each owner finds its
// commit visible after one sleep. When the fsync fails none is ever visible; when the publication of one is
// refused, the others stand.
func TestGroupCommitOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		syncErr error
		refused int // the commit whose publication is refused, 0 for none
	}{
		{name: "published"},
		{name: "fsync fails", syncErr: errors.New("injected")},
		{name: "one refused", refused: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			d := simdisk.NewDisk(env.Rand().Uint64(), 0)
			simRoot(t, d, "/sim/s")
			o, hook := open4250(t, d)
			g := o.Paged()
			c := g.Components()
			commitKeyed(t, g, 1000) // the token L
			const n = 7             // commit 0 has a round of its own, during which the others come
			txs := make([]*paged.Tx[int, int64], n)
			for i := range txs {
				var err error
				if txs[i], err = g.Begin(ctx); err != nil {
					t.Fatal(err)
				}
				id, _, err := txs[i].CreateKeyedNode(ctx, i, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := txs[i].AddLabel(ctx, id, "L"); err != nil { // a change of the topology
					t.Fatal(err)
				}
			}
			entered, gate := make(chan struct{}), make(chan error)
			held := func() error { entered <- struct{}{}; return <-gate }
			hook.Store(&held)
			before, late := c.WAL.GroupStats(), c.Clock.OutOfOrderPublications()
			type result struct {
				i    int
				err  error
				seen bool
			}
			done := make(chan result, n)
			commit := func(i int) {
				ts, err := txs[i].CommitTS(ctx)
				r := result{i: i, err: err}
				if err == nil && c.Clock.TopologyCommitTS() < ts {
					r.err = fmt.Errorf("commit %d changed the labels of a node and is not noted as a change of the topology", ts)
				}
				if r.err == nil && tc.refused == 0 {
					r.seen, r.err = has4250(ctx, g, i)
				}
				done <- r
			}
			go commit(0)
			<-entered
			for i := 1; i < n; i++ {
				go commit(i)
			}
			for end := time.Now().Add(30 * time.Second); c.WAL.GroupStats().Parks-before.Parks != n-1; time.Sleep(100 * time.Microsecond) {
				if time.Now().After(end) {
					t.Fatalf("%+v: the committers do not wait", c.WAL.GroupStats())
				}
			}
			gate <- nil
			<-entered // one of the others leads the round of them all
			if r := <-done; r.i != 0 || r.err != nil || !r.seen && tc.refused == 0 {
				t.Fatalf("the commit of the first round: %+v", r)
			}
			for i := 1; i < n; i++ {
				if ok, err := has4250(ctx, g, i); ok || err != nil {
					t.Fatalf("commit %d is visible before its fsync has ended (%v)", i, err)
				}
			}
			if len(done) != 0 {
				t.Fatal("a commit was acknowledged before its fsync had ended")
			}
			if tc.refused != 0 {
				if err := c.Status.MarkAborting(txs[tc.refused].TxID()); err != nil {
					t.Fatal(err)
				}
			}
			hook.Store(nil)
			gate <- tc.syncErr
			for range n - 1 {
				switch r := <-done; {
				case tc.syncErr != nil:
					if !errors.Is(r.err, paged.ErrCommitUnknown) {
						t.Errorf("commit %d after the failed fsync: %v", r.i, r.err)
					}
				case r.i == tc.refused && tc.refused != 0:
					if !errors.Is(r.err, paged.ErrCommitted) {
						t.Errorf("the refused commit: %v", r.err)
					}
				case r.err != nil || !r.seen && tc.refused == 0:
					t.Errorf("commit %d: %v, visible %t to its owner's next snapshot", r.i, r.err, r.seen)
				}
			}
			s := c.WAL.GroupStats()
			published := uint64(n - 1)
			if tc.syncErr != nil {
				published = 0
			}
			if s.Parks-before.Parks != n-1 || s.Published-before.Published != published {
				t.Errorf("%d sleeps and %d commits published by a leader, want %d and %d", s.Parks-before.Parks, s.Published-before.Published, n-1, published)
			}
			if got := c.Clock.OutOfOrderPublications() - late; tc.refused == 0 && tc.syncErr == nil && got != 0 {
				t.Errorf("%d commits of the round were published out of order", got)
			}
			if f := c.Clock.InFlightCommits(); f != 0 {
				t.Errorf("%d commits hold the frontier at the end", f)
			}

			d.CrashHost()
			_ = o.CloseCtx(context.Background()) // the dead process
			o, _ = open4250(t, d)
			for i := range n {
				ok, err := has4250(ctx, o.Paged(), i)
				if want := i == 0 || tc.syncErr == nil; ok != want || err != nil {
					t.Errorf("node %d after the power failure: %t, %v, want %t", i, ok, err, want)
				}
			}
			if err := o.CloseCtx(ctx); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestGroupCommitSurvivesPowerFailure: writers commit together while an fsync of the log fails or the power goes. What
// a snapshot has shown, and what was acknowledged, is there after the next open.
func TestGroupCommitSurvivesPowerFailure(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	grouped := uint64(0)
	for round := range testfw.AtLeast(r, 6) {
		d := simdisk.NewDisk(r.Uint64(), 0)
		simRoot(t, d, "/sim/s")
		o, hook := open4250(t, d)
		g := o.Paged()
		commitKeyed(t, g, 1<<30)
		var syncs atomic.Int64
		stop, fails := int64(3+r.IntN(40)), r.IntN(2) == 0
		cut := make(chan struct{})
		var once sync.Once
		h := func() error {
			time.Sleep(50 * time.Microsecond) // commits gather
			if syncs.Add(1) < stop {
				return nil
			}
			once.Do(func() { close(cut) })
			if fails {
				return errors.New("injected")
			}
			return nil
		}
		hook.Store(&h)
		const writers = 8
		var acked, shown [writers]atomic.Int64
		var wg sync.WaitGroup
		for w := range writers {
			wg.Go(func() {
				for i := int64(1); ; i++ {
					if err := g.Update(context.Background(), func(tx *paged.Tx[int, int64]) error {
						_, _, err := tx.CreateKeyedNode(context.Background(), int(i)<<8|w, []string{"L"}, nil)
						return err
					}); err != nil {
						return // the store has stopped
					}
					acked[w].Store(i)
				}
			})
			wg.Go(func() {
				for {
					ok, err := has4250(context.Background(), g, int(shown[w].Load()+1)<<8|w)
					if err != nil {
						return
					}
					if ok {
						shown[w].Add(1)
					}
				}
			})
		}
		<-cut
		var low [writers][2]int64 // before the power goes
		for w := range low {
			low[w] = [2]int64{acked[w].Load(), shown[w].Load()}
		}
		d.CrashHost()
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			_ = o.CloseCtx(context.Background()) // the dead process
		}()
		wg.Wait()
		<-closed
		grouped += g.Components().WAL.GroupStats().Published
		o, _ = open4250(t, d)
		for w := range low {
			for i := int64(1); i <= max(low[w][0], low[w][1]); i++ {
				if ok, err := has4250(t.Context(), o.Paged(), int(i)<<8|w); !ok || err != nil {
					t.Errorf("round %d: commit %d of writer %d is lost (%v); acknowledged up to %d, shown up to %d", round, i, w, err, low[w][0], low[w][1])
				}
			}
		}
		if err := o.CloseCtx(t.Context()); err != nil {
			t.Error(fmt.Errorf("round %d: %w", round, err))
		}
	}
	if grouped == 0 {
		t.Error("no commit was published by the leader of its round: the test proves nothing")
	}
}
