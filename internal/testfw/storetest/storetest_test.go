package storetest_test

// Tests of the store factory: the full lifecycle on both backends, the
// no-bypass proof of the simulated backend, the epilogue's detectors (an
// unclosed store, a lying WAL fsync, a model the store does not match, a
// corrupted WAL) and the NOTE and REPRODUCE lines of a failing test.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Sizes of the short layer.
const (
	// lifecycleSeeds is the number of lifecycle rows per backend.
	lifecycleSeeds = 30
	// lifecycleOps is the base operation count of one lifecycle workload.
	lifecycleOps = 30
	// maxParallel bounds the lifecycle rows that run at once (host cap of
	// CLAUDE.md: at most 8 concurrent workers).
	maxParallel = 8
	// spillNodes is the node count of the no-bypass store.
	spillNodes = 2000
	// spillExtra is the shared memory budget above the page cache and the
	// WAL buffer of the no-bypass store: the index build's sort memory.
	spillExtra = 5 << 20
	// insertExtra is the shared memory added for the inserts of the
	// no-bypass store (rmp #3777): their record working buffers are charged
	// to the same pool and, under the race detector, which makes sync.Pool
	// drop a quarter of its Puts, are refunded only by the GC — measured up to
	// the whole spillExtra (4.9 MB) — so a commit could find the pool full.
	insertExtra = 64 << 20
	// opTimeout bounds one store operation of a test.
	opTimeout = 2 * time.Minute
)

// spillMarker is the path fragment of every index-build run directory and
// run file (graph/lpg/paged indexsort.go).
var spillMarker = string(filepath.Separator) + ".index-build-"

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	t.Cleanup(cancel)
	return ctx
}

// TestLifecycle runs lifecycleSeeds full lifecycles per backend, the backend
// pinned per row: open with a model, a workload through the model driver, in
// half of the rows a crash (process on both backends, host or torn host on
// simdisk) and a reopen checked against the model, a close, then the
// epilogue's crash, recovery, model check and storecheck.
func TestLifecycle(t *testing.T) {
	testfw.Begin(t)
	sem := make(chan struct{}, maxParallel)
	for _, backend := range []string{storetest.BackendSim, storetest.BackendOS} {
		for i := range lifecycleSeeds {
			t.Run(fmt.Sprintf("%s/seed=%d", backend, i), func(t *testing.T) {
				env := testfw.Begin(t)
				env.Parallel()
				sem <- struct{}{}
				t.Cleanup(func() { <-sem }) // after the store's epilogue
				lifecycle(t, env, backend)
			})
		}
	}
}

// lifecycle is one row of TestLifecycle.
func lifecycle(t *testing.T, env *testfw.Env, backend string) {
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env, storetest.WithBackend(backend), storetest.WithModel())
	if s.Backend() != backend || (backend == storetest.BackendSim) != (s.Disk() != nil) {
		t.Fatalf("store on backend %q with disk %v, want %q", s.Backend(), s.Disk() != nil, backend)
	}
	if backend == storetest.BackendOS {
		if _, err := os.Stat(s.Dir()); err != nil {
			t.Fatalf("OS store directory %s: %v", s.Dir(), err)
		}
	}
	r := env.Rand()
	w := workload(r, testfw.AtLeast(r, lifecycleOps))
	crash := r.IntN(2) == 0
	cut := len(w)
	if crash {
		cut = testfw.IntBetween(r, 1, len(w))
	}
	if err := storetest.Driver(s).Run(ctx, w[:cut]); err != nil {
		t.Fatalf("workload: %v", err)
	}
	if crash {
		kinds := []storetest.CrashKind{storetest.CrashProcess}
		if backend == storetest.BackendSim {
			kinds = append(kinds, storetest.CrashHost, storetest.CrashHostTorn)
		}
		kind := testfw.Pick(r, kinds)
		env.AddNote("lifecycle.crash=" + kind.String())
		s.Crash(kind)
		if err := s.Reopen(ctx); err != nil {
			t.Fatalf("reopen after a %s crash: %v", kind, err)
		}
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestNoBypass: a full lifecycle on simdisk — creation, inserts, close,
// reopen, an index build that spills its sort runs, forced checkpoints, close,
// reopen, close and the epilogue — creates nothing on the operating system:
// the store's parent directory, which exists on the operating system, stays
// empty. The free sort memory is measured and the index build runs under
// spillTune; the inserts run under insertExtra more (rmp #3777).
func TestNoBypass(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	var parent, dir string
	t.Cleanup(func() { // registered first: runs after the store's epilogue
		if parent != "" {
			requireEmptyDir(t, parent, dir)
		}
	})
	inserting := false // read by the tune at every open
	tune := func(o *paged.Options) {
		spillTune(o)
		if inserting {
			o.MemoryBudgetBytes += insertExtra
		}
	}
	s := storetest.Open[string, int64](t, env, storetest.WithBackend(storetest.BackendSim), storetest.WithTune(tune))
	dir = s.Dir()
	parent = filepath.Dir(dir)
	var spills atomic.Int64
	s.Faults().FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindOpen && strings.Contains(op.Path, spillMarker) {
			spills.Add(1)
		}
		return nil
	})
	g := s.Graph()
	pool := g.SharedMemoryBudget().Pool()
	free := max(pool.Limit()-pool.Used(), 64<<10)
	strLen := int(3*free/(2*spillNodes)) + 16
	if strLen > btree.MaxKeyBytes-64 {
		t.Fatalf("free sort memory %d bytes needs strings of %d bytes, beyond an index key", free, strLen)
	}
	inserting = true
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close before the inserts: %v", err)
	}
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen for the inserts: %v", err)
	}
	g = s.Graph()
	r := env.Rand()
	for done := 0; done < spillNodes; {
		n := min(100, spillNodes-done)
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			for range n {
				v := make([]byte, strLen)
				for i := range v {
					v[i] = 'a' + byte(r.IntN(26))
				}
				if _, err := tx.CreateNode(ctx, []string{"P"}, []paged.Property{{Key: "k", Value: lpg.StringValue(string(v))}}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("insert nodes: %v", err)
		}
		done += n
	}
	// Close and reopen under spillTune: the build's sort memory is the shared
	// pool the insert transactions' tracked memory no longer holds.
	inserting = false
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close after the inserts: %v", err)
	}
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen after the inserts: %v", err)
	}
	g = s.Graph()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "pk", Token: "P", PropKey: "k", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	if spills.Load() == 0 {
		t.Fatalf("the index build opened no run file under %s: the spill path was not exercised", spillMarker)
	}
	if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	requireEmptyDir(t, parent, dir)
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close after reopen: %v", err)
	}
	requireEmptyDir(t, parent, dir)
}

// TestTuneEveryOpen: WithTune adjusts the drawn options before every open,
// Reopen included, so a tune can change an option between incarnations
// (rmp #3777). Before, the tune ran once, at Open, and a Reopen reused its
// result.
func TestTuneEveryOpen(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	budget := paged.MinPageCacheBytes + wal.MinBufferBytes + spillExtra
	s := storetest.Open[string, int64](t, env, storetest.WithBackend(storetest.BackendSim), storetest.WithTune(func(o *paged.Options) {
		spillTune(o)
		o.MemoryBudgetBytes = budget
	}))
	if got := s.Graph().SharedMemoryBudget().Total(); got != budget {
		t.Fatalf("first open: budget %d, want %d", got, budget)
	}
	budget += insertExtra
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := s.Graph().SharedMemoryBudget().Total(); got != budget {
		t.Fatalf("reopen: budget %d, want %d: the tune did not run again", got, budget)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close after reopen: %v", err)
	}
}

// spillTune sizes the store so that an index build over spillNodes nodes
// spills: the smallest page cache and WAL buffer, spillExtra bytes of shared
// memory, and a checkpoint every MiB of WAL.
func spillTune(o *paged.Options) {
	o.PageCacheBytes = paged.MinPageCacheBytes
	o.WALBufferBytes = wal.MinBufferBytes
	o.MemoryBudgetBytes = paged.MinPageCacheBytes + wal.MinBufferBytes + spillExtra
	o.EvictionReserve = 0
	o.Streams = 4
	o.CheckpointWALBytes = 1 << 20
}

// requireEmptyDir fails the test unless the operating-system directory parent
// is empty and dir does not exist on it.
func requireEmptyDir(t *testing.T, parent, dir string) {
	t.Helper()
	ents, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("read %s: %v", parent, err)
	}
	if len(ents) != 0 {
		names := make([]string, len(ents))
		for i, e := range ents {
			names[i] = e.Name()
		}
		t.Fatalf("the simulated store wrote to the operating system: %s holds %v", parent, names)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("os.Stat(%s) = %v, want fs.ErrNotExist", dir, err)
	}
}

// TestUnclosedStoreFails: a test body that does not close its store fails,
// and the failure carries the stack of the Open call naming the test function.
func TestUnclosedStoreFails(t *testing.T) {
	env := testfw.Begin(t)
	rec := runInner(t, func(tb testing.TB) {
		storetest.Open[string, int64](tb, env)
	})
	out := rec.output()
	if !rec.Failed() || !strings.Contains(out, "was not closed by the test") || !strings.Contains(out, "TestUnclosedStoreFails") {
		t.Fatalf("unclosed store: failed=%v, want a failure naming TestUnclosedStoreFails:\n%s", rec.Failed(), out)
	}
}

// TestDurabilityDetector: with every WAL fsync answered without reaching the
// disk, the epilogue's host crash loses acknowledged commits and the epilogue
// fails; the same body with honest fsyncs passes.
func TestDurabilityDetector(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	w := workload(r, testfw.AtLeast(r, lifecycleOps))
	for _, lie := range []bool{false, true} {
		t.Run(fmt.Sprintf("lie=%t", lie), func(t *testing.T) {
			rec := runInner(t, func(tb testing.TB) {
				ctx := ctxFor(tb)
				s := storetest.Open[string, int64](tb, env, storetest.WithBackend(storetest.BackendSim), storetest.WithModel(),
					storetest.WithEpilogueCrash(storetest.CrashHost))
				if lie {
					walBase := filepath.Join(s.Dir(), paged.WALFileName)
					s.Faults().LieOnSync(func(p string) bool { return strings.HasPrefix(p, walBase) })
				}
				if err := storetest.Driver(s).Run(ctx, w); err != nil {
					tb.Fatalf("workload: %v", err)
				}
				if err := s.Close(ctx); err != nil {
					tb.Fatalf("close: %v", err)
				}
			})
			out := rec.output()
			if lie != rec.Failed() || (lie && !strings.Contains(out, "storetest: epilogue")) {
				t.Fatalf("lie=%t: failed=%v, want failed=%v by the epilogue:\n%s", lie, rec.Failed(), lie, out)
			}
		})
	}
}

// TestModelCheckFires: a reopen fails the test when the acknowledged model
// version holds a node the store never committed.
func TestModelCheckFires(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	w := workload(r, testfw.AtLeast(r, lifecycleOps))
	rec := runInner(t, func(tb testing.TB) {
		ctx := ctxFor(tb)
		s := storetest.Open[string, int64](tb, env, storetest.WithModel(), storetest.WithEpilogueCrash(storetest.CrashNone))
		if err := storetest.Driver(s).Run(ctx, w); err != nil {
			tb.Fatalf("workload: %v", err)
		}
		mt := s.Model().Begin()
		if err := mt.CreateNode(1<<40, []string{"Phantom"}, nil); err != nil {
			tb.Fatalf("model CreateNode: %v", err)
		}
		s.Ack(mt.Commit())
		s.Crash(storetest.CrashProcess)
		if err := s.Reopen(ctx); err != nil {
			tb.Fatalf("reopen: %v", err)
		}
		if err := s.Close(ctx); err != nil {
			tb.Fatalf("close: %v", err)
		}
	})
	if out := rec.output(); !rec.Failed() || !strings.Contains(out, "reopen: the store equals neither the acknowledged model version") {
		t.Fatalf("phantom model node: failed=%v, want the reopen's model check to fail:\n%s", rec.Failed(), out)
	}
}

// TestFaultsReachTheStore: WithFaults wraps the store's seams, so a sync
// failure rate of 1 makes the open (which syncs while creating the store)
// fail.
func TestFaultsReachTheStore(t *testing.T) {
	env := testfw.Begin(t)
	rec := runInner(t, func(tb testing.TB) {
		storetest.Open[string, int64](tb, env, storetest.WithFaults(&faultfs.Config{Rates: faultfs.Rates{Sync: 1}}))
	})
	if out := rec.output(); !rec.Failed() || !strings.Contains(out, "storetest: open") || !strings.Contains(out, "injected fault") {
		t.Fatalf("sync rate 1: failed=%v, want the open to fail with an injected fault:\n%s", rec.Failed(), out)
	}
}

// TestUncleanWAL: a WAL frame corrupted after close makes the epilogue's
// reopen fail, unless the test declared the corruption with ExpectUncleanWAL.
func TestUncleanWAL(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	w := workload(r, testfw.AtLeast(r, lifecycleOps))
	for _, expect := range []bool{false, true} {
		t.Run(fmt.Sprintf("expect=%t", expect), func(t *testing.T) {
			rec := runInner(t, func(tb testing.TB) {
				ctx := ctxFor(tb)
				s := storetest.Open[string, int64](tb, env, storetest.WithBackend(storetest.BackendSim), storetest.WithModel(),
					storetest.WithEpilogueCrash(storetest.CrashNone))
				if err := storetest.Driver(s).Run(ctx, w); err != nil {
					tb.Fatalf("workload: %v", err)
				}
				if err := s.Close(ctx); err != nil {
					tb.Fatalf("close: %v", err)
				}
				corruptFirstFrame(tb, s)
				if expect {
					s.ExpectUncleanWAL()
				}
			})
			out := rec.output()
			if expect == rec.Failed() || (!expect && !strings.Contains(out, "storetest: epilogue: reopen")) {
				t.Fatalf("expect=%t: failed=%v, want failed=%v by the epilogue's reopen:\n%s", expect, rec.Failed(), !expect, out)
			}
		})
	}
}

// corruptFirstFrame flips one payload byte of the first frame of the first
// WAL segment of s that holds a frame, in its durable image.
func corruptFirstFrame(tb testing.TB, s *storetest.Store[string, int64]) {
	tb.Helper()
	const segHeader, frameHeader = 32, 36 // store/wal FORMAT.md
	d := s.Disk()
	segDir := filepath.Join(s.Dir(), paged.WALFileName+".d")
	ents, err := d.ReadDir(segDir)
	if err != nil {
		tb.Fatalf("read %s: %v", segDir, err)
	}
	for _, e := range ents {
		p := filepath.Join(segDir, e.Name())
		if n, ok := d.DurableSize(p); !strings.HasSuffix(p, ".wal") || !ok || n <= segHeader+frameHeader+8 {
			continue
		}
		if err := d.CorruptRange(p, segHeader+frameHeader+4, 1); err != nil {
			tb.Fatalf("corrupt %s: %v", p, err)
		}
		return
	}
	tb.Fatalf("no WAL segment of %s holds a frame", segDir)
}

// TestCodecs: the default codecs serve integer keys and float weights,
// WithCodecs serves a key type without a default, and a codec of the wrong
// type fails the test.
func TestCodecs(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	si := storetest.Open[int, float64](t, env)
	if err := si.Close(ctx); err != nil {
		t.Fatalf("close int store: %v", err)
	}
	su := storetest.Open[[16]byte, float64](t, env, storetest.WithCodecs[[16]byte, float64](txn.NewUUIDCodec(), txn.NewFloat64WeightCodec()))
	if err := su.Close(ctx); err != nil {
		t.Fatalf("close uuid store: %v", err)
	}
	rec := runInner(t, func(tb testing.TB) {
		storetest.Open[string, int64](tb, env, storetest.WithCodecs[int, float64](txn.NewIntCodec(), txn.NewFloat64WeightCodec()))
	})
	if out := rec.output(); !rec.Failed() || !strings.Contains(out, "is not a txn.Codec") {
		t.Fatalf("mismatched codec: failed=%v, want a failure naming the codec:\n%s", rec.Failed(), out)
	}
}

// TestHostCrashNeedsSimdisk: a host crash of a store on the operating system
// fails the test instead of silently degrading.
func TestHostCrashNeedsSimdisk(t *testing.T) {
	env := testfw.Begin(t)
	rec := runInner(t, func(tb testing.TB) {
		s := storetest.Open[string, int64](tb, env, storetest.WithBackend(storetest.BackendOS))
		s.Crash(storetest.CrashHost)
	})
	if out := rec.output(); !rec.Failed() || !strings.Contains(out, "needs the sim backend") {
		t.Fatalf("host crash on os: failed=%v, want a failure naming the backend:\n%s", rec.Failed(), out)
	}
}

// TestFilesystemChecksFire: a successful Close fails the test for a file the
// store's wrappers still hold open, and for a rewrite of page 0 of a data
// file after its first sync (storage format §5.1).
func TestFilesystemChecksFire(t *testing.T) {
	env := testfw.Begin(t)
	for _, c := range []struct {
		name, want string
		closeIt    bool
	}{
		{"handle-leak", "file handle leak", false},
		{"page-zero", "filesystem violation", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := runInner(t, func(tb testing.TB) {
				ctx := ctxFor(tb)
				s := storetest.Open[string, int64](tb, env, storetest.WithBackend(storetest.BackendSim))
				pf := s.Faults().PageFS(s.Disk().PageFS())
				f, err := pf.OpenFile(filepath.Join(filepath.Dir(s.Dir()), "probe.bin"), os.O_CREATE|os.O_RDWR, pagefile.Buffered)
				if err != nil {
					tb.Fatalf("open probe: %v", err)
				}
				if c.closeIt {
					page := make([]byte, pagefile.PageSize)
					page[100] = 1
					if _, err := f.WriteAt(page, 0); err != nil {
						tb.Fatalf("write probe: %v", err)
					}
					if err := f.Sync(); err != nil {
						tb.Fatalf("sync probe: %v", err)
					}
					if _, err := f.WriteAt(page[:8], 0); err != nil {
						tb.Fatalf("rewrite probe page 0: %v", err)
					}
					if err := f.Close(); err != nil {
						tb.Fatalf("close probe: %v", err)
					}
				}
				if err := s.Close(ctx); err != nil {
					tb.Fatalf("close: %v", err)
				}
			})
			if out := rec.output(); !rec.Failed() || !strings.Contains(out, c.want) || !strings.Contains(out, "probe.bin") {
				t.Fatalf("%s: failed=%v, want a %q failure naming probe.bin:\n%s", c.name, rec.Failed(), c.want, out)
			}
		})
	}
}

// TestStorecheckFires: a data page corrupted after close, which the
// epilogue's reopen does not read, fails the epilogue's storecheck.
func TestStorecheckFires(t *testing.T) {
	env := testfw.Begin(t)
	rec := runInner(t, func(tb testing.TB) {
		ctx := ctxFor(tb)
		s := storetest.Open[string, int64](tb, env, storetest.WithBackend(storetest.BackendSim), storetest.WithEpilogueCrash(storetest.CrashNone))
		g := s.Graph()
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			for i := range 200 {
				if _, err := tx.CreateNode(ctx, []string{"N"}, []paged.Property{{Key: "i", Value: lpg.StringValue(fmt.Sprint(i))}}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			tb.Fatalf("create nodes: %v", err)
		}
		if err := s.Close(ctx); err != nil {
			tb.Fatalf("close: %v", err)
		}
		p := filepath.Join(s.Dir(), pagefile.PagesDir, pagefile.FileKindNodes.String())
		size, ok := s.Disk().DurableSize(p)
		last := size/pagefile.PageSize - 1
		if !ok || last < 2 {
			tb.Fatalf("%s holds %d durable bytes: no data page to corrupt", p, size)
		}
		if err := s.Disk().CorruptRange(p, last*pagefile.PageSize+200, 8); err != nil {
			tb.Fatalf("corrupt %s: %v", p, err)
		}
	})
	if out := rec.output(); !rec.Failed() || !strings.Contains(out, "fails storecheck") || !strings.Contains(out, "checksum") {
		t.Fatalf("corrupted data page: failed=%v, want the epilogue's storecheck to report a checksum finding:\n%s", rec.Failed(), out)
	}
}

// TestProcessCrashOnOS: a process kill of a store on the operating system
// lets no byte reach the disk after the kill (the close's writes are
// refused), and the reopened store equals the acknowledged model.
func TestProcessCrashOnOS(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env, storetest.WithBackend(storetest.BackendOS), storetest.WithModel())
	r := env.Rand()
	if err := storetest.Driver(s).Run(ctx, workload(r, testfw.AtLeast(r, lifecycleOps))); err != nil {
		t.Fatalf("workload: %v", err)
	}
	before, injected := s.Faults().BytesWritten(), len(s.Faults().Injected())
	s.Crash(storetest.CrashProcess)
	if after := s.Faults().BytesWritten(); after != before {
		t.Fatalf("%d bytes reached the disk after the process kill", after-before)
	}
	if len(s.Faults().Injected()) == injected {
		t.Fatalf("the killed store's close issued no refused operation: the kill switch was not exercised")
	}
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen after the process kill: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestInner runs in a child process only, in the mode named by innerEnv:
// "note" opens a store with faults configured, closes it and fails
// deliberately, printing the REPRODUCE and NOTE lines; "suppress" opens a
// store that suppresses the tiny page cache.
func TestInner(t *testing.T) {
	env := testfw.Begin(t)
	mode := os.Getenv(innerEnv)
	if mode == "" {
		t.Skip("inner test: runs only as a child process of a parent test")
	}
	ctx := ctxFor(t)
	switch mode {
	case "note":
		s := storetest.Open[string, int64](t, env, storetest.WithFaults(&faultfs.Config{DiskQuota: 1 << 40}))
		if err := s.Close(ctx); err != nil {
			t.Fatalf("close: %v", err)
		}
		t.Error("deliberate failure: prints the REPRODUCE and NOTE lines")
	case "suppress":
		s := storetest.Open[string, int64](t, env, storetest.WithSuppress(engcfg.ChoiceTinyCache))
		if err := s.Close(ctx); err != nil {
			t.Fatalf("close: %v", err)
		}
	default:
		t.Fatalf("unknown inner mode %q", mode)
	}
}

// TestReproduceNote: a failing test's NOTE line names the backend, the fault
// configuration and the engine choices; rerunning with its REPRODUCE seed
// draws the same choices; an fs pin selects the backend and is carried on the
// REPRODUCE line; a suppression a pin forces skips the test.
func TestReproduceNote(t *testing.T) {
	env := testfw.Begin(t)
	out, code := runChild(t, env, "note")
	note, ok := line(out, "NOTE: ")
	repro, rok := line(out, "REPRODUCE: ")
	if code == 0 || !ok || !rok || !strings.Contains(out, "--- FAIL: TestInner") {
		t.Fatalf("note child: exit %d, want a failed TestInner with REPRODUCE and NOTE lines:\n%s", code, out)
	}
	for _, want := range []string{"storetest{backend=", "faults=rates{", "quota=1099511627776", "engcfg."} {
		if !strings.Contains(note, want) {
			t.Errorf("NOTE lacks %q:\n%s", want, note)
		}
	}
	seed, _, _ := strings.Cut(strings.TrimPrefix(repro, "GOGRAPH_TEST_SEED="), " ")
	out2, code2 := runChild(t, env, "note", "GOGRAPH_TEST_SEED="+seed)
	note2, ok2 := line(out2, "NOTE: ")
	if code2 == 0 || !ok2 {
		t.Fatalf("replay child: exit %d, want a failure with a NOTE line:\n%s", code2, out2)
	}
	if choices(note) != choices(note2) {
		t.Fatalf("replay with GOGRAPH_TEST_SEED=%s drew other choices:\nfirst:  %s\nreplay: %s", seed, choices(note), choices(note2))
	}
	out3, code3 := runChild(t, env, "note", "GOGRAPH_TEST_PIN=fs=os")
	note3, _ := line(out3, "NOTE: ")
	repro3, _ := line(out3, "REPRODUCE: ")
	if code3 == 0 || !strings.Contains(note3, "storetest{backend=os ") || !strings.Contains(repro3, "GOGRAPH_TEST_PIN='fs=os'") {
		t.Fatalf("pinned child: exit %d, want backend=os on the NOTE line and the pin on the REPRODUCE line:\n%s", code3, out3)
	}
	out4, code4 := runChild(t, env, "suppress", "GOGRAPH_TEST_PIN=pagecache=1MiB")
	if code4 != 0 || !strings.Contains(out4, "--- SKIP: TestInner") || !strings.Contains(out4, "pagecache") {
		t.Fatalf("suppressed choice forced by a pin: exit %d, want TestInner skipped naming the pin:\n%s", code4, out4)
	}
}

// choices returns the notes part of a NOTE line (after the environment), the
// part a replay must reproduce.
func choices(note string) string {
	_, notes, _ := strings.Cut(note, "|")
	return strings.TrimSpace(notes)
}
