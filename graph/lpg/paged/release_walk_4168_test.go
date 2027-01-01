package paged_test

// The pages of a dropped index are free as soon as purge has ended, also when reads fail while they
// are handed to the reclaimer (rmp #4168). They stayed RETIRED until the next open.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// handing4168 reports whether the caller hands the pages of a released tree over (retireAll before
// rmp #4168).
func handing4168() bool { return calledBy4168("btree.(*env).handOver", "btree.(*Tree).retireAll") }

// calledBy4168 reports whether one of the functions is on the stack.
func calledBy4168(names ...string) bool {
	var pcs [48]uintptr
	fr := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := fr.Next()
		for _, name := range names {
			if strings.HasSuffix(f.Function, name) {
				return true
			}
		}
		if !more {
			return false
		}
	}
}

// store4168 is a store on a simulated disk whose reads of index.bin fail during a hand-over, when
// fail says so of the n-th of them.
type store4168 struct {
	t     *testing.T
	d     *simdisk.Disk
	dir   string
	fail  atomic.Pointer[func(n int64) bool]
	reads atomic.Int64
	op    atomic.Pointer[func(op faultfs.Op) error] // of every operation on index.bin
	o     *store.Opened[int, int64]
	g     *paged.Graph[int, int64]
	trees uint32 // indexes created
}

func (s *store4168) open(env *testfw.Env) {
	s.t.Helper()
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	c.FailOn(func(op faultfs.Op) error {
		if f := s.op.Load(); f != nil && strings.HasSuffix(op.Path, "index.bin") {
			return (*f)(op)
		}
		f := s.fail.Load()
		if f == nil || op.Kind != faultfs.KindRead || !strings.HasSuffix(op.Path, "index.bin") || !handing4168() {
			return nil
		}
		if (*f)(s.reads.Add(1)) {
			return errors.New("one read fails")
		}
		return nil
	})
	o, err := store.OpenPagedCtx(s.t.Context(), s.dir, intStoreOptions(), &paged.Options{
		FS: c.PageFS(s.d.PageFS()), WALFS: c.WALFS(s.d.WALFS()), PageCacheBytes: paged.MinPageCacheBytes, Streams: 2,
		UndoRetentionBytes: -1, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	s.o, s.g = o, o.Paged()
}

// index creates an index of some 200 pages, more than the page cache holds.
func (s *store4168) index() uint32 {
	s.t.Helper()
	id, err := s.g.CreateIndex(s.t.Context(), paged.IndexSpec{Name: "x", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
	if err != nil {
		s.t.Fatal(err)
	}
	s.trees++
	return id
}

// drop drops index id and waits until its tree is released.
func (s *store4168) drop(id uint32) {
	s.t.Helper()
	ctx, c := s.t.Context(), s.g.Components()
	if _, err := c.Directory.Open(ctx, btree.FirstUserTree+s.trees-1); err != nil {
		s.t.Fatalf("the tree of the index: %v", err)
	}
	if err := s.g.Update(ctx, func(tx *paged.Tx[int, int64]) error { return tx.DropSchema(ctx, id) }); err != nil {
		s.t.Fatal(err)
	}
	await3948(s.t, "the tree is released", func() bool {
		c.Purger.Notify()
		_, err := c.Directory.Open(ctx, btree.FirstUserTree+s.trees-1)
		return errors.Is(err, btree.ErrTreeNotFound) || c.Purger.Err() != nil
	})
}

// purged waits until purge and the reclaimer have nothing left to do. The reclaimer has freed then
// every page that was handed to it; one handed over twice stops it.
func (s *store4168) purged() {
	s.t.Helper()
	c := s.g.Components()
	from := c.Purger.Stats().Passes
	await3948(s.t, "the purge ends", func() bool {
		c.Purger.Notify()
		p, r := c.Purger.Stats(), c.Reclaimer.Stats()
		return errors.Join(c.Purger.Err(), c.Reclaimer.Err()) != nil ||
			p.Passes >= from+3 && p.History == 0 && c.Purger.Retrying() == nil && r.Queued+r.Held == 0 && r.Freed == r.Retired+r.Recovered
	})
	if err := errors.Join(c.Purger.Err(), c.Reclaimer.Err(), s.o.Health()); err != nil {
		s.t.Fatal(err)
	}
}

func (s *store4168) close() {
	s.t.Helper()
	if err := closeOpened(s.t, s.o); err != nil {
		s.t.Fatal(err)
	}
	rep, err := storecheck.Check(s.t.Context(), storecheck.Input{FS: s.d.PageFS(), WALFS: s.d.WALFS(), Dir: s.dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		s.t.Fatalf("the check of the files: %v, %v; %v", rep, err, rep.Findings[:min(3, len(rep.Findings))])
	}
}

// recovered returns the pages that the open found RETIRED.
func (s *store4168) recovered() uint64 { return s.g.Components().Reclaimer.Stats().Recovered }

func TestDroppedIndexIsFreedAtOnce(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	s := &store4168{t: t}
	s.d, s.dir = disk4044(t, env)
	s.open(env)
	fill3948(t, s.g, 6000)

	// Some reads fail, one after another in one case. The store goes on.
	for round := range 3 {
		bad := map[int64]bool{1 + r.Int64N(100): true}
		for range 3 {
			bad[1+r.Int64N(100)] = true
		}
		if round == 0 {
			for n := range int64(4) {
				bad[60+n] = true
			}
		}
		var failed atomic.Int64
		id := s.index()
		s.purged()
		s.reads.Store(0)
		fail := func(n int64) bool {
			if bad[n] {
				failed.Add(1)
			}
			return bad[n]
		}
		s.fail.Store(&fail)
		s.drop(id)
		s.purged()
		s.fail.Store(nil)
		if s.reads.Load() < 100 || failed.Load() != int64(len(bad)) {
			t.Errorf("round %d: %d reads, %d failed, want %d", round, s.reads.Load(), failed.Load(), len(bad))
		}
	}
	s.close()
	s.open(env)
	if n := s.recovered(); n != 0 {
		t.Errorf("%d pages of the dropped indexes stayed RETIRED until the open", n)
	}

	// The process ends while pages wait: by Close, then by a crash. The next open frees them.
	always := func(n int64) bool { return n > 50 }
	for _, crash := range []bool{false, true} {
		id := s.index()
		s.purged()
		s.reads.Store(0)
		s.fail.Store(&always)
		s.drop(id)
		await3948(t, "a hand-over fails", func() bool { return s.reads.Load() > 52 })
		if crash {
			// The tree's release is durable, the rest of the hand-over is in memory.
			if err := s.g.Components().WAL.Sync(); err != nil {
				t.Fatal(err)
			}
			s.d.CrashHost()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.o.CloseCtx(ctx) // the disk is gone
			cancel()
		} else {
			s.close()
		}
		s.fail.Store(nil)
		s.open(env)
		if s.recovered() == 0 {
			t.Errorf("crash %t: the open found no RETIRED page: none waited", crash)
		}
		s.purged()
		s.close()
		s.open(env)
		if n := s.recovered(); n != 0 {
			t.Errorf("crash %t: %d pages stay RETIRED after an open freed them", crash, n)
		}
	}
	s.index()
	s.purged()
	s.close()
}

// TestFailedIndexBuildLeavesOtherIndexesAlone: an index build runs out of time, a read fails while
// it gives its pages back, and another while the next index build finishes that. A live index grows
// into the freed pages, and a third index is built. The live index keeps its pages: the third build
// freed some of them before rmp #4168.
func TestFailedIndexBuildLeavesOtherIndexesAlone(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := &store4168{t: t}
	s.d, s.dir = disk4044(t, env)
	s.open(env)
	c := s.g.Components()
	create := func(ctx context.Context, label, key string) error {
		err := s.g.Update(ctx, func(tx *paged.Tx[int, int64]) error { // the names exist
			_, err := tx.CreateNode(ctx, []string{label}, []paged.Property{{Key: key, Value: value.Int64Value(1)}})
			return err
		})
		if err == nil {
			_, err = s.g.CreateIndex(ctx, paged.IndexSpec{Name: label + key, Token: label, PropKey: key, Entity: record.SchemaNodes, Kind: 2})
		}
		return err
	}
	if err := create(ctx, "Live", "w"); err != nil {
		t.Fatal(err)
	}
	fill3948(t, s.g, 8000)
	s.purged()

	// The build ends when much of its tree is written; the first read of its abort fails.
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var writes, marks, hands atomic.Int64
	build := func(op faultfs.Op) error {
		if op.Kind == faultfs.KindWrite && writes.Add(1) == 200 {
			cancel()
		}
		if op.Kind == faultfs.KindRead && calledBy4168("btree.(*Tree).retireLevel") && marks.Add(1) == 1 {
			return errors.New("one read fails")
		}
		return nil
	}
	s.op.Store(&build)
	if err := create(bctx, "L", "p"); !errors.Is(err, context.Canceled) {
		t.Fatalf("the first build = %v, want its end by the context", err)
	}
	// The next build gives the pages back. A read fails after the first of them are handed over.
	before := c.Reclaimer.Stats().Retired
	second := func(op faultfs.Op) error {
		if op.Kind == faultfs.KindRead && c.Reclaimer.Stats().Retired >= before+128 && handing4168() && hands.Add(1) == 1 {
			return errors.New("one read fails")
		}
		return nil
	}
	s.op.Store(&second)
	if err := create(ctx, "Second", "a"); err != nil {
		t.Fatal(err)
	}
	s.op.Store(nil)
	if marks.Load() == 0 || hands.Load() == 0 {
		t.Fatalf("%d reads of the abort and %d of the hand-over failed, want both", min(marks.Load(), 1), hands.Load())
	}
	s.purged()

	grow := func(from, to int) error {
		return s.g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i := from; i < to; i++ {
				if _, err := tx.CreateNode(ctx, []string{"Live"}, []paged.Property{{Key: "w", Value: value.StringValue(fmt.Sprintf("%06d", i) + strings.Repeat("w", 500))}}); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := grow(0, 5000); err != nil {
		t.Fatal(err)
	}
	if err := create(ctx, "Third", "a"); err != nil {
		t.Errorf("the third build: %v", err)
	}
	if err := grow(5000, 7000); err != nil {
		t.Errorf("the live index after the third build: %v", err)
	}
	s.purged()
	s.close()
	s.open(env)
	if n := s.recovered(); n != 0 {
		t.Errorf("%d pages stayed RETIRED until the open", n)
	}
	s.close()
}

// TestPurgeGoesOnWhileAReleaseFails: one page of a dropped index stays unreadable. The purge of
// history goes on without waiting for it, and the health of the store names the fault. Each try of
// the release made purge wait before, up to 1 s for some 256 transactions. The release is tried
// again and succeeds by itself, without a commit or another wake, once the page can be read.
//
// The claims do not depend on the speed of the host. A round commits and waits until its history is purged; a round without
// a try of the release was purged while the next try was still to come. Purge that waits for the release has no such
// round, because each of its passes tries. The test asks for rounds of that kind and gives up after a number of tries, not
// after a time. It compared the number of passes with that of tries before. Tries go by time and passes by
// commits, so it failed where commits are slow, as on the simulated disk under the race detector.
func TestPurgeGoesOnWhileAReleaseFails(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"hand-over", "btree.(*env).handOver"},
		{"marking", "btree.(*Tree).walkPages"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			s := &store4168{t: t}
			s.d, s.dir = disk4044(t, env)
			s.open(env)
			ids := fill3948(t, s.g, 6000)
			id := s.index()
			s.purged()
			c := s.g.Components()

			var bad, reads atomic.Int64
			tries := reads.Load // a try reads the page once or twice
			bad.Store(-1)
			fault := func(op faultfs.Op) error {
				if op.Kind != faultfs.KindRead {
					return nil
				}
				if bad.Load() < 0 && calledBy4168(tc.in) && s.reads.Add(1) == 50 {
					bad.Store(op.Off)
				}
				if op.Off != bad.Load() {
					return nil
				}
				reads.Add(1)
				return errors.New("the page stays unreadable")
			}
			s.op.Store(&fault)
			if err := s.g.Update(ctx, func(tx *paged.Tx[int, int64]) error { return tx.DropSchema(ctx, id) }); err != nil {
				t.Fatal(err)
			}
			await3948(t, "the release fails", func() bool { c.Purger.Notify(); return c.Purger.Retrying() != nil })

			const wantRounds, maxReads = 10, 40
			rounds, first := 0, tries()
			for n := 0; rounds < wantRounds; n++ {
				before := tries()
				if before-first > maxReads {
					t.Fatalf("%d reads of the page, and history was purged without one in %d of %d rounds: purge waits for it", before-first, rounds, n)
				}
				for i := range 8 {
					if err := s.g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
						return tx.SetNodeProperty(ctx, ids[i], "n", value.Int64Value(int64(n)))
					}); err != nil {
						t.Fatal(err)
					}
				}
				await3948(t, "the history is purged", func() bool { c.Purger.Notify(); return c.Purger.Stats().History == 0 })
				if tries() == before {
					rounds++
				}
			}
			if c.Purger.Err() != nil || c.Purger.Retrying() == nil || s.o.Health() == nil {
				t.Errorf("purge %v, retrying %v, health %v; want the failing release named", c.Purger.Err(), c.Purger.Retrying(), s.o.Health())
			}

			// Nobody commits and nobody wakes purge from here on: it comes back to the release by itself.
			last := tries()
			await3948(t, "the release is tried again", func() bool { return tries() > last })
			s.op.Store(nil) // the page can be read again
			await3948(t, "the release succeeds", func() bool { return c.Purger.Retrying() == nil })
			if _, err := c.Directory.Open(ctx, btree.FirstUserTree+s.trees-1); !errors.Is(err, btree.ErrTreeNotFound) {
				t.Errorf("the tree of the dropped index after the release: %v", err)
			}
			s.purged()
			s.close()
		})
	}
}
