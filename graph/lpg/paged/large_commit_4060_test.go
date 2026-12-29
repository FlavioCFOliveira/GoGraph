package paged_test

// COMMIT records above half of the WAL buffer (rmp #4060). The committer writes such a record
// to the log itself. It commits as a whole or not at all, whatever cuts it, and it holds up
// other commits only while it is written.
//
// Layer: short (a sample of the crash points); soak (every point, more disks). Under the race
// detector the redo of the counters of one large commit takes about a minute, so the tests that
// recover a store do less there; what they check does not depend on a schedule.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// big4060 is a number of deltas whose record is larger than half of the smallest buffer.
const big4060 = int(wal.MinBufferBytes/2/32) + 100

// open4060 opens the store in dir as process l, with the smallest WAL buffer.
func open4060(ctx context.Context, l *life3992, d *simdisk.Disk, dir string) (*store.Opened[int, int64], error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, &paged.Options{
		FS: l.c.PageFS(d.PageFS()), WALFS: l.c.WALFS(d.WALFS()), Streams: 4, WALBufferBytes: wal.MinBufferBytes,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
}

// key4060 is the i-th counter that commit k changes: the degree of a node that is not there.
func key4060(k, i int) (node uint64) { return uint64(k)<<30 + uint64(i) }

// commit4060 commits node k with n counters beside its own.
func commit4060(ctx context.Context, g *paged.Graph[int, int64], k, n int) error {
	tx, err := g.Begin(ctx)
	if err != nil {
		return err
	}
	if _, _, err := tx.CreateKeyedNode(ctx, k, []string{"L"}, nil); err != nil {
		return errors.Join(err, tx.Rollback(ctx))
	}
	for i := range n {
		tx.AddDegree(key4060(k, i), 1, record.DirOut, 1)
	}
	return tx.Commit(ctx)
}

// whole4060 reports whether commit k with n counters is there, and an error when a part is.
func whole4060(ctx context.Context, g *paged.Graph[int, int64], k, n int) (bool, error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // it read only
	_, there, err := tx.NodeID(ctx, k)
	if err != nil {
		return false, err
	}
	want := int64(0)
	if there {
		want = 1
	}
	for i := 0; i < n; i += max(n/200, 1) {
		got, exact, err := g.Components().Counts.Count(ctx, count.DegreeKey(key4060(k, i), 1, count.DirOut), tx.Snapshot().StartTS, nil)
		if err != nil || !exact || got != want {
			return false, fmt.Errorf("node %d there: %v; counter %d = %d, %v, %v", k, there, i, got, exact, err) //nolint:errorlint // err is nil when only the count is wrong
		}
	}
	return there, nil
}

// TestLargeCommit_Crash cuts a process at each change of the disk from the start of a large
// commit on, through small commits and a checkpoint. Every acknowledged commit is there after
// the crash, each commit is whole, and none is there without the ones before it.
func TestLargeCommit_Crash(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	r := env.Rand()
	kinds := []string{"kill", "power failure", "power failure, sectors in any order"}
	sizes := []int{0, big4060, 0, 0, big4060, 0} // commit 0 is there before the first cut
	if raceEnabled {
		sizes = []int{0, big4060, 0}
	}
	run := func(cut int64, kind string) (ops int64) {
		what := fmt.Sprintf("%s at change %d", kind, cut)
		d, dir := disk4044(t, env)
		crash := d.CrashHost
		switch kind {
		case kinds[0]:
			crash = d.CrashProcess
		case kinds[2]:
			keep := env.Fork()
			p := keep.Float64()
			crash = func() {
				d.CrashHostSectors(func(string, int64) bool { return keep.Float64() < p }, func(string) bool { return keep.IntN(2) == 0 })
			}
		}
		l := newLife3992(env.Fork(), 0, nil)
		o, err := open4060(ctx, l, d, dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := commit4060(ctx, o.Paged(), 0, sizes[0]); err != nil {
			t.Fatal(err)
		}
		var n atomic.Int64
		l.c.FailOn(func(op faultfs.Op) error {
			switch op.Kind {
			case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
				return nil
			}
			if l.dead.Load() {
				return errDied3992
			}
			if n.Add(1) == cut {
				l.at.Store(&op)
				l.dead.Store(true)
				crash()
				return errDied3992
			}
			return nil
		})
		acked := 1
		for k := 1; k < len(sizes); k++ {
			if err := commit4060(ctx, o.Paged(), k, sizes[k]); err != nil {
				if !l.dead.Load() {
					t.Fatalf("%s: commit %d: %v", what, k, err)
				}
				break
			}
			acked++
			if k == 3 {
				if err := o.Paged().Components().Checkpoint.RunOnce(ctx); err != nil && !l.dead.Load() {
					t.Fatal(err)
				}
			}
		}
		ops = n.Load()
		if !l.dead.Load() {
			l.dead.Store(true)
			crash()
		}
		bury3992(o)
		l2 := newLife3992(env.Fork(), 0, nil)
		if o, err = open4060(ctx, l2, d, dir); err != nil {
			t.Fatalf("%s (%v): open: %v", what, l, err)
		}
		found := 0
		for k, size := range sizes {
			there, err := whole4060(ctx, o.Paged(), k, size)
			switch {
			case err != nil:
				t.Errorf("%s (%v): commit %d: %v", what, l, k, err)
			case there && k != found:
				t.Errorf("%s (%v): commit %d is there, commit %d is not", what, l, k, found)
			case there:
				found++
			}
		}
		if found < acked {
			t.Errorf("%s (%v): %d commits acknowledged, %d there", what, l, acked, found)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Errorf("%s (%v): close: %v", what, l, err)
		}
		return ops
	}
	if raceEnabled {
		run(1+r.Int64N(6), testfw.Pick(r, kinds))
		return
	}
	all := run(0, kinds[1])
	if all < 10 {
		t.Fatalf("only %d changes: too few to cut", all)
	}
	if testfw.Layer() >= testfw.Soak {
		for range 3 {
			for _, kind := range kinds {
				for cut := int64(1); cut <= all && !t.Failed(); cut++ {
					run(cut, kind)
				}
			}
		}
		return
	}
	for cut := int64(1); cut <= 6 && !t.Failed(); cut++ { // the first large commit
		run(cut, kinds[cut%3])
	}
	for range 6 {
		run(7+r.Int64N(all-6), testfw.Pick(r, kinds))
	}
}

// TestLargeCommit_FullDisk: a disk without space for a large record refuses the commit before
// its first byte, and the store goes on. A disk with a little more than the record needs
// takes it.
func TestLargeCommit_FullDisk(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	d, dir := disk4044(t, env)
	o, err := open4060(ctx, newLife3992(env.Fork(), 0, nil), d, dir)
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	commits := 8
	if raceEnabled {
		commits = 4
	}
	want := map[int]int{} // commit: counters
	check := func() {
		t.Helper()
		for k := range commits {
			n, there := want[k]
			if !there {
				n = big4060
			}
			if got, err := whole4060(ctx, g, k, n); err != nil || got != there {
				t.Fatalf("commit %d: there %v, %v, want %v", k, got, err, there)
			}
		}
	}
	const recordBytes = int64(big4060) * 32
	leave := func(free int64) {
		for _, b := range d.Snapshot() {
			free += int64(len(b))
		}
		d.SetCapacity(free, false)
	}
	for k := range commits {
		if k%4 == 3 {
			leave(1<<20 + env.Rand().Int64N(recordBytes-1<<20)) // room for the small writes, not for the record
			err := commit4060(ctx, g, k, big4060)
			if !errors.Is(err, store.ErrDiskFull) || !errors.Is(err, syscall.ENOSPC) || errors.Is(err, pagefile.ErrStoreUnavailable) {
				t.Fatalf("large commit on a full disk = %v, want store.ErrDiskFull and a store that goes on", err)
			}
			check()
			d.SetCapacity(0, false)
			continue
		}
		n := big4060 * env.Rand().IntN(2)
		switch {
		case k%4 == 2:
			n = big4060
			leave(recordBytes + 1<<20)
		case raceEnabled:
			n = 0
		}
		if err := commit4060(ctx, g, k, n); err != nil {
			t.Fatalf("commit %d of %d counters: %v", k, n, err)
		}
		d.SetCapacity(0, false)
		want[k] = n
	}
	check()
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	if raceEnabled {
		return
	}
	if o, err = open4060(ctx, newLife3992(env.Fork(), 0, nil), d, dir); err != nil {
		t.Fatal(err)
	}
	g = o.Paged()
	check()
	if err := o.CloseCtx(ctx); err != nil {
		t.Error(err)
	}
}

// TestLargeCommit_HoldsUpOthersOnlyWhileItIsWritten stops the write of a large record. Reads
// and the writes of other transactions go on meanwhile, their commits wait, and all of them
// end when the write does. A checkpoint that starts meanwhile ends as well.
func TestLargeCommit_HoldsUpOthersOnlyWhileItIsWritten(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	d, dir := disk4044(t, env)
	l := newLife3992(env.Fork(), 0, nil)
	o, err := open4060(ctx, l, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	if err := commit4060(ctx, g, 1, 0); err != nil {
		t.Fatal(err)
	}
	writing, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	l.c.FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindWrite && op.Len > int(wal.MinBufferBytes)/4 && strings.HasPrefix(op.Path, filepath.Join(dir, "wal")) {
			once.Do(func() { close(writing); <-release })
		}
		return nil
	})
	var all sync.WaitGroup
	run := func(what string, f func() error) *atomic.Bool {
		var ended atomic.Bool
		all.Go(func() {
			if err := f(); err != nil {
				t.Errorf("%s: %v", what, err)
			}
			ended.Store(true)
		})
		return &ended
	}
	big := run("large commit", func() error { return commit4060(ctx, g, 2, big4060) })
	<-writing
	if there, err := whole4060(ctx, g, 1, 0); err != nil || !there {
		t.Errorf("read during the write: %v, %v", there, err)
	}
	if there, err := whole4060(ctx, g, 2, big4060); err != nil || there {
		t.Errorf("the large commit during its write: there %v, %v", there, err)
	}
	ended := []*atomic.Bool{big}
	for k := 3; k < 6; k++ {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := tx.CreateKeyedNode(ctx, k, []string{"L"}, nil); err != nil {
			t.Fatal(err) // a write needs no more than the ring
		}
		ended = append(ended, run(fmt.Sprintf("commit %d", k), func() error { return tx.Commit(ctx) }))
	}
	ended = append(ended, run("checkpoint", func() error { return g.Components().Checkpoint.RunOnce(ctx) }))
	for i, e := range ended {
		if e.Load() {
			t.Errorf("operation %d ended before the record was written", i)
		}
	}
	close(release)
	all.Wait()
	for k := range 6 {
		n := map[int]int{2: big4060}[k]
		if there, err := whole4060(ctx, g, k, n); err != nil || there != (k > 0) {
			t.Errorf("commit %d after all: there %v, %v", k, there, err)
		}
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Error(err)
	}
}

// TestLargeCommit_RefusedBeforeItTakesMemory: a transaction whose counters do not fit the
// memory budget fails at the write that would cross it, says what to do, can only roll back,
// and gives back everything.
func TestLargeCommit_RefusedBeforeItTakesMemory(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	d, dir := disk4044(t, env)
	l := newLife3992(env.Fork(), 0, nil)
	o, err := store.OpenPagedCtx(ctx, dir, store.Options[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, &paged.Options{
		FS: l.c.PageFS(d.PageFS()), WALFS: l.c.WALFS(d.WALFS()), Streams: 2, WALBufferBytes: wal.MinBufferBytes,
		PageCacheBytes: 4 << 20, MemoryBudgetBytes: 16 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	used := func() int64 {
		for name, n := range g.Components().Budget.Accounts() {
			if name == "count.deltas" {
				return n
			}
		}
		t.Fatal("no account count.deltas")
		return 0
	}
	if err := commit4060(ctx, g, 1, 0); err != nil {
		t.Fatal(err)
	}
	before := used()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range count.MaxTxDeltas - 10 {
		tx.AddDegree(key4060(2, i), 1, record.DirOut, 1)
	}
	if n := used(); n > 16<<20 {
		t.Errorf("the refused changes hold %d bytes of a budget of 16 MiB", n)
	}
	_, _, err = tx.CreateKeyedNode(ctx, 2, []string{"L"}, nil)
	if !errors.Is(err, memtrack.ErrPoolExhausted) || !strings.Contains(err.Error(), "split the work") {
		t.Errorf("write past the budget = %v, want ErrPoolExhausted and advice", err)
	}
	if err := tx.Commit(ctx); !errors.Is(err, paged.ErrWriteFailed) || !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Errorf("commit = %v, want ErrWriteFailed and ErrPoolExhausted", err)
	}
	if n := used(); n != before {
		t.Errorf("the account holds %d bytes after the refusal, %d before", n, before)
	}
	if there, err := whole4060(ctx, g, 2, 0); err != nil || there {
		t.Errorf("the refused commit: there %v, %v", there, err)
	}
	if err := commit4060(ctx, g, 3, 0); err != nil {
		t.Error(err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Error(err)
	}
}

// TestLargeCommit_ManyTypes: what many transactions made can be deleted by one. A node with
// relationships of more types than half of the WAL buffer has room for goes in one step.
func TestLargeCommit_ManyTypes(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := storetest.Open[int, int64](t, env, storetest.WithTune(func(o *paged.Options) {
		o.WALBufferBytes, o.MemoryBudgetBytes, o.UndoSpaceLimit, o.MaxTxUndoBytes = wal.MinBufferBytes, 0, 0, 0
	}), storetest.WithSuppress(engcfg.ChoiceTinyCache))
	g := s.Graph()
	types := 14_000 // each changes 5 counters: E, D twice, T and the dense degree
	if raceEnabled {
		types = 1400
	}
	var hub uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
		hub, err = tx.CreateNode(ctx, []string{"H"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for from := 0; from < types; from += types / 4 {
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i := from; i < from+types/4; i++ {
				if _, err := tx.CreateRel(ctx, hub, hub, fmt.Sprintf("T%05d", i), 1, nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	deltas := 0
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		err := tx.DetachDeleteNode(ctx, hub)
		deltas = tx.CountDeltas().Len()
		return err
	}); err != nil {
		t.Fatalf("delete of a node with %d types: %v", types, err)
	}
	if deltas < big4060 && !raceEnabled {
		t.Errorf("only %d counters changed: the record fits the buffer", deltas)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []count.Key{count.NodesKey(), count.EdgesKey(count.AnyType)} {
		if n, exact, err := g.Components().Kernel.Counts(tx.Snapshot(), nil).Count(ctx, k); err != nil || !exact || n != 0 {
			t.Errorf("counter %v after the delete: %d, %v, %v", k, n, exact, err)
		}
	}
	if err := errors.Join(tx.Rollback(ctx), s.Close(ctx)); err != nil {
		t.Error(err)
	}
}
