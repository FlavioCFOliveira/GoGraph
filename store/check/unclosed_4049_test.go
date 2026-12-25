package check_test

// Verify of a store that was not closed (rmp #4049): it is judged by what the next open makes of
// it, and damage in it is still found.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// putNodes commits nodes from..to-1 in one transaction.
func putNodes(t *testing.T, o *verifyStore, from, to int) {
	t.Helper()
	ctx := t.Context()
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for k := from; k < to; k++ {
			if _, _, err := tx.CreateKeyedNode(ctx, fmt.Sprint("n", k), []string{"L"}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// cutOff returns a copy of the store in live, which nothing writes now: what a kill leaves.
func cutOff(t *testing.T, live string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "s")
	if err := os.CopyFS(dir, os.DirFS(live)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// state4049 returns the names, kinds, sizes, modification times and contents under dir.
func state4049(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		out[p] = fmt.Sprint(fi.Mode(), fi.ModTime().UnixNano())
		if !d.IsDir() {
			b, err := os.ReadFile(p) //nolint:gosec // G304, G122: a file of the test
			if err != nil {
				return err
			}
			out[p] += fmt.Sprint(" ", len(b), " ") + string(b)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// same4049 fails when before and after differ.
func same4049(t *testing.T, before, after map[string]string) {
	t.Helper()
	for p := range after {
		if _, ok := before[p]; !ok {
			t.Errorf("%s is new", p)
		}
	}
	for p, b := range before {
		if after[p] != b {
			t.Errorf("%s changed", p)
		}
	}
}

// readOnly4049 takes every permission to write under dir away until the test ends.
func readOnly4049(t *testing.T, dir string) {
	t.Helper()
	set := func(file, folder fs.FileMode) {
		if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return os.Chmod(p, folder) //nolint:gosec // G122: a directory of the test
			}
			return os.Chmod(p, file) //nolint:gosec // G122: as above
		}); err != nil {
			t.Error(err)
		}
	}
	set(0o400, 0o500)
	t.Cleanup(func() { set(0o600, 0o700) })
}

// TestVerifyOfAnUnclosedStore: a store that was killed is sound, whether it had a checkpoint, was
// closed before, or had transactions open. Verify writes nothing, needs no permission to write,
// and says that it recovered the store.
func TestVerifyOfAnUnclosedStore(t *testing.T) {
	const nodes = 400 // more than one new page of nodes.bin
	for _, tc := range []struct {
		name string
		make func(t *testing.T, live string) *verifyStore
	}{
		{"before the first checkpoint", func(t *testing.T, live string) *verifyStore {
			o := openVerify(t, live)
			putNodes(t, o, 0, nodes)
			return o
		}},
		{"closed, then written to", func(t *testing.T, live string) *verifyStore {
			o := openVerify(t, live)
			putNodes(t, o, 0, nodes)
			if err := o.CloseCtx(t.Context()); err != nil {
				t.Fatal(err)
			}
			o = openVerify(t, live)
			for k := nodes; k < nodes+20; k++ {
				putNode(t, o, k)
			}
			return o
		}},
		{"after a checkpoint, with a transaction open", func(t *testing.T, live string) *verifyStore {
			o := openVerify(t, live)
			putNodes(t, o, 0, nodes)
			tx, err := o.Paged().Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for k := nodes; k < 2*nodes; k++ {
				if _, _, err := tx.CreateKeyedNode(t.Context(), fmt.Sprint("n", k), []string{"L"}, nil); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // the store is closed by then
			if err := o.Paged().Components().Checkpoint.RunOnce(t.Context()); err != nil {
				t.Fatal(err)
			}
			return o
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			live := filepath.Join(t.TempDir(), "live")
			o := tc.make(t, live)
			dir := cutOff(t, live)
			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
			defer cancel()
			_ = o.CloseCtx(ctx) // a transaction may be open
			readOnly4049(t, dir)
			before := state4049(t, dir)
			for _, cross := range []bool{false, true} {
				rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: cross})
				if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 || !rep.Recovered {
					t.Errorf("cross %t: Verify = %+v, %v; want a sound store that was recovered", cross, rep, err)
				}
			}
			same4049(t, before, state4049(t, dir))
			// The advice for a sound store is not a backup.
			if _, err := check.Repair(t.Context(), dir, filepath.Join(t.TempDir(), "r"), check.RepairOptions{CutLog: true}); err == nil || !strings.Contains(err.Error(), "not damaged") {
				t.Errorf("Repair = %v, want that the store is not damaged", err)
			}
		})
	}
}

// TestCutLogOfALargeUnclosedStore: the copy that Repair cuts was not closed either, and is
// judged like that.
func TestCutLogOfALargeUnclosedStore(t *testing.T) {
	testfw.Begin(t)
	live := filepath.Join(t.TempDir(), "live")
	o := openVerify(t, live)
	putNodes(t, o, 0, 400)
	for k := 400; k < 410; k++ {
		putNode(t, o, k)
	}
	dir := cutOff(t, live)
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, seg, end := frames(t, dir)
	flip4049(t, seg, end-3)
	dst := filepath.Join(t.TempDir(), "r")
	if _, err := check.Repair(t.Context(), dir, dst, check.RepairOptions{CutLog: true}); err != nil {
		t.Fatalf("Repair = %v, want a sound copy", err)
	}
	o = openVerify(t, dst)
	if got := len(nodesOf(t, o, 410)); got != 409 {
		t.Errorf("the copy holds %d nodes, want all but the last of 410", got)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// flip4049 flips a bit of the byte at off of the file at path.
func flip4049(t *testing.T, path string, off int64) {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	b[off] ^= 4
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
}

// TestVerifyRefusesWhatDoesNotFit: the memory for the recovery is bounded, and a store that
// needs more is not called damaged.
func TestVerifyRefusesWhatDoesNotFit(t *testing.T) {
	testfw.Begin(t)
	live := filepath.Join(t.TempDir(), "live")
	o := openVerify(t, live)
	putNodes(t, o, 0, 400)
	dir := cutOff(t, live)
	if _, err := check.Verify(t.Context(), live, check.VerifyOptions{}); !errors.Is(err, wal.ErrWALLocked) {
		t.Errorf("Verify of an open store = %v, want ErrWALLocked", err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	refused := 0
	for memory := int64(pagefile.PageSize); ; memory *= 2 {
		rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{MemoryBytes: memory})
		if errors.Is(err, check.ErrMemory) {
			refused++
			continue
		}
		if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
			t.Errorf("Verify with %d bytes = %+v, %v", memory, rep, err)
		}
		break
	}
	if refused < 3 {
		t.Errorf("only %d of the bounds were refused", refused)
	}
	if rep, err := check.Verify(t.Context(), live, check.VerifyOptions{MemoryBytes: 1 << 20}); err != nil || !rep.OK() || rep.StaleIndexEntries != 0 || rep.Recovered {
		t.Errorf("Verify of a closed store = %+v, %v; want no need of the memory", rep, err)
	}
}

// TestDamageInAnUnclosedStore: one flipped bit in any page of a killed store is damage, or, when
// the log holds the page whole, a torn page that an open repairs. A flipped bit in any record
// of the log is damage, and so is a page with a right checksum and a wrong content.
func TestDamageInAnUnclosedStore(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	live := filepath.Join(t.TempDir(), "live")
	o := openVerify(t, live)
	putNodes(t, o, 0, 1200)
	if err := o.Paged().Components().Checkpoint.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	for k := 1200; k < 1210; k++ {
		putNode(t, o, k)
	}
	dir := cutOff(t, live)
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	verify := func(cross bool) *check.VerifyReport {
		rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: cross})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := verify(true); !rep.OK() || rep.StaleIndexEntries != 0 || !rep.Recovered {
		t.Fatalf("before any damage: %+v", rep)
	}
	pagesPerFile := int64(3)
	if testfw.Layer() >= testfw.Soak {
		pagesPerFile = 1 << 40
	}
	damaged, torn := 0, 0
	for _, k := range pagefile.FileKinds() {
		path := filepath.Join(dir, pagefile.PagesDir, k.String())
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		pages := fi.Size() / pagefile.PageSize
		for pg := range pages {
			// Pages 0 and 1 of each file, and some of the others.
			if pg > 1 && r.Int64N(pages) >= pagesPerFile {
				continue
			}
			off := pg*pagefile.PageSize + r.Int64N(pagefile.PageSize)
			flip4049(t, path, off)
			rep := verify(false)
			switch {
			case !rep.OK() || rep.StaleIndexEntries != 0:
				damaged++
			case strings.Contains(fmt.Sprintf("%+v", rep.Findings), "torn on disk"):
				torn++
				x := cutOff(t, dir)
				o := openVerify(t, x)
				if got := len(nodesOf(t, o, 1210)); got != 1210 {
					t.Errorf("%s page %d: called repairable, and the open finds %d of 1210 nodes", k, pg, got)
				}
				if err := o.CloseCtx(t.Context()); err != nil {
					t.Error(err)
				}
			default:
				t.Errorf("%s page %d: the flipped bit at %d is not found: %+v", k, pg, off, rep)
			}
			flip4049(t, path, off)
		}
	}
	t.Logf("%d pages damaged, %d repairable", damaged, torn)
	if damaged == 0 || torn == 0 {
		t.Errorf("%d pages damaged and %d repairable: one of the two was not tested", damaged, torn)
	}

	recs, seg, end := frames(t, dir)
	at := end
	for i := len(recs) - 1; i >= len(recs)-5; i-- {
		size := int64(wal.FrameSize(recs[i]))
		at -= size
		off := at + r.Int64N(size)
		flip4049(t, seg, off)
		if rep := verify(false); rep.OK() {
			t.Errorf("record %d from the end: the flipped bit is not found: %+v", len(recs)-1-i, rep)
		}
		flip4049(t, seg, off)
	}

	// The records of a page that the log does not touch, zeroed under a right checksum.
	path := filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindNodes.String())
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	ctl, ok, err := wal.ReadControl(filepath.Join(dir, "wal"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	const pg = 2
	p := (*[pagefile.PageSize]byte)(b[pg*pagefile.PageSize:])
	clear(p[256:4096])
	pagefile.SetCRC(p, pg, pagefile.FileKindNodes, pagefile.SeedOf(ctl.StoreID))
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	if rep := verify(true); rep.OK() {
		t.Errorf("the lost node records are not found: %+v", rep)
	}
}

var errDead4049 = errors.New("the process died")

// TestVerifyAfterPowerFailures: a process dies, or the power fails, at a random write or fsync of
// a random workload with index changes, large transactions and checkpoints, opens and closes
// included. Whatever is left, Verify calls it sound and changes nothing, and the open recovers it.
func TestVerifyAfterPowerFailures(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	lives := 4
	switch {
	case testfw.Layer() >= testfw.Nightly:
		lives = 400
	case testfw.Layer() >= testfw.Soak:
		lives = 80
	}
	d := simdisk.NewDisk(r.Uint64(), 0)
	root := filepath.Join(env.TempDir(), "sim")
	if err := d.MkdirAll(root, 0); err != nil {
		t.Fatal(err)
	}
	for p := root; filepath.Dir(p) != p && filepath.Dir(p) != "/"; p = filepath.Dir(p) {
		if err := d.DirSync(filepath.Dir(p)); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(root, "store")
	recovered, torn := 0, 0
	for i := range lives {
		what := life4049(t, d, dir, r, i == 0)
		if t.Failed() {
			t.Fatalf("life %d: %s", i, what)
		}
		before := d.Snapshot()
		for _, cross := range []bool{false, true} {
			rep, rec, err := check.VerifyOn(t.Context(), d.PageFS(), d.WALFS(), dir, cross)
			if err != nil || !rep.OK() {
				t.Fatalf("life %d ended at %s; cross %t: Verify = %v, %v", i, what, cross, rep, err)
			}
			if rec {
				recovered++
			}
			for _, f := range rep.Findings {
				if f.Kind == storecheck.KindTornPage {
					torn++
				}
			}
		}
		after := d.Snapshot()
		if len(after) != len(before) {
			t.Errorf("life %d: %d files before the check, %d after", i, len(before), len(after))
		}
		for p, b := range before {
			if !bytes.Equal(after[p], b) {
				t.Errorf("life %d: the check changed %s", i, p)
			}
		}
	}
	t.Logf("%d checks of %d recovered the store, %d torn pages", recovered, 2*lives, torn)
	if recovered == 0 {
		t.Error("no life left anything to recover")
	}
}

// life4049 opens the store in dir, which it creates when create is set, runs a random workload
// on it, and dies. It returns where.
func life4049(t *testing.T, d *simdisk.Disk, dir string, r *rand.Rand, create bool) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var ops atomic.Int64
	var dead atomic.Bool
	var at atomic.Pointer[string]
	n := int64(testfw.IntBetween(r, 1, 3000))
	if create {
		n = 1 << 40 // the creation has to end; armed below
	}
	var die atomic.Int64
	die.Store(n)
	kind := r.IntN(3)
	cut := rand.New(rand.NewPCG(r.Uint64(), 1))                                            //nolint:gosec // G404: seeded by the test
	c := faultfs.NewController(faultfs.Config{Rand: rand.New(rand.NewPCG(r.Uint64(), 2))}) //nolint:gosec // G404: as above
	c.FailOn(func(op faultfs.Op) error {
		switch op.Kind {
		case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
			return nil
		}
		if dead.Load() {
			return errDead4049
		}
		if ops.Add(1) != die.Load() {
			return nil
		}
		s := fmt.Sprintf("%s (end %d)", op.String(), kind)
		at.Store(&s)
		dead.Store(true)
		switch kind {
		case 0:
			d.CrashProcess()
		case 1:
			d.CrashHost()
		default:
			d.CrashHostSectors(func(string, int64) bool { return cut.IntN(2) == 0 }, func(string) bool { return cut.IntN(2) == 0 })
		}
		cancel()
		return errDead4049
	})
	opts := &paged.Options{
		FS: c.PageFS(d.PageFS()), WALFS: c.WALFS(d.WALFS()), PageCacheBytes: paged.MinPageCacheBytes, Streams: 4,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: int64(testfw.IntBetween(r, 32<<10, 1<<20)),
	}
	where := func() string {
		if s := at.Load(); s != nil {
			return *s
		}
		return "a clean close"
	}
	o, err := store.OpenPagedCtx(ctx, dir, store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()}, opts)
	if err != nil {
		if !dead.Load() {
			t.Errorf("open: %v", err)
		}
		return "the open, " + where()
	}
	if create {
		die.Store(ops.Load() + int64(testfw.IntBetween(r, 1, 3000)))
	}
	eng := cypher.NewEngineWithOpened(o)
	run := func(q string, ps map[string]expr.Value) {
		if res, err := eng.RunInTx(ctx, q, ps); err == nil {
			for res.Next() {
			}
			_ = res.Close() // a conflict or the death of the process: both belong here
		}
	}
	var wg sync.WaitGroup
	for range 3 {
		wr := rand.New(rand.NewPCG(r.Uint64(), 3)) //nolint:gosec // G404: seeded by the test
		wg.Go(func() {
			for range 40 {
				if dead.Load() {
					return
				}
				run(testfw.Pick(wr, writes4049), map[string]expr.Value{"k": expr.IntegerValue(wr.Int64N(500))})
			}
		})
	}
	sr := rand.New(rand.NewPCG(r.Uint64(), 4)) //nolint:gosec // G404: seeded by the test
	wg.Go(func() {
		for range 6 {
			if dead.Load() {
				return
			}
			run(testfw.Pick(sr, schemas4049), nil)
		}
	})
	wg.Wait()
	cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
	defer ccancel()
	err = errors.Join(eng.Close(), o.CloseCtx(cctx))
	if err != nil && !dead.Load() {
		t.Errorf("close: %v", err)
	}
	return where()
}

var writes4049 = []string{
	"CREATE (:D {k:$k, t:toString($k)})",
	"UNWIND range(1, 300) AS x CREATE (:D {k:x, t:'a longer text ' + toString(x)})",
	"MATCH (n:D {k:$k}) SET n.k = $k + 1, n.t = 'other'",
	"MATCH (n:D {k:$k}) DETACH DELETE n",
	"MATCH (a:D {k:$k}) WITH a LIMIT 1 UNWIND range(1, 60) AS x CREATE (a)-[:R {u:x}]->(:E {k:x})",
	"MATCH (n:E) WITH n LIMIT 150 DETACH DELETE n",
	"MATCH (n:D {k:$k}) REMOVE n:D SET n:F",
}

var schemas4049 = []string{
	"CREATE INDEX ix IF NOT EXISTS FOR (n:D) ON (n.k)", "DROP INDEX ix IF EXISTS",
	"CREATE INDEX rx IF NOT EXISTS FOR ()-[r:R]-() ON (r.u)", "DROP INDEX rx IF EXISTS",
	"CREATE CONSTRAINT c IF NOT EXISTS FOR (n:F) REQUIRE n.t IS UNIQUE", "DROP CONSTRAINT c IF EXISTS",
}

// TestOverlayConformance: the file system in memory that the recovery runs on behaves as one.
func TestOverlayConformance(t *testing.T) {
	over := func(t *testing.T, env *testfw.Env) (pagefile.FS, string) {
		root := filepath.Join(env.TempDir(), "root")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		o, done, err := check.NewOverlay(pagefile.NewOSFS(nil), 1<<40)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(done)
		return o, root
	}
	t.Run("pages", func(t *testing.T) { fsconf.RunPageFS(t, over, fsconf.Caps{DirFS: true}) })
	t.Run("log", func(t *testing.T) {
		fsconf.RunWALFS(t, func(t *testing.T, env *testfw.Env) (faultfs.WALBackend, string) {
			o, root := over(t, env)
			return check.OverlayWAL(o), root
		}, fsconf.Caps{})
	})
}
