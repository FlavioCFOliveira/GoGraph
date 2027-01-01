package check_test

// Verify and Repair (rmp #3996, storage format §14.8, docs/persistence.md).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func verifyOpts() *paged.Options {
	return &paged.Options{PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: 1 << 50, CheckpointWALBytes: 1 << 40}
}

type verifyStore = store.Opened[string, int64]

func openVerify(t *testing.T, dir string) *verifyStore {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), dir, mixedOptions(), verifyOpts())
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// putNode commits node k with a long value.
func putNode(t *testing.T, o *verifyStore, k int) {
	t.Helper()
	ctx := t.Context()
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		_, _, err := tx.CreateKeyedNode(ctx, fmt.Sprint("n", k), []string{"L"}, []paged.Property{{Key: "v", Value: value.StringValue(strings.Repeat("a value ", 40))}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// nodesOf returns which of the first n nodes the store holds.
func nodesOf(t *testing.T, o *verifyStore, n int) (ks []int) {
	t.Helper()
	ctx := t.Context()
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for k := range n {
			id, ok, err := tx.NodeID(ctx, fmt.Sprint("n", k))
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if _, _, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "v"); err != nil {
				return err
			}
			ks = append(ks, k)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ks
}

// killed returns a directory as a killed process leaves it: 20 nodes before a checkpoint,
// and 20 after it, each committed and acknowledged alone.
func killed(t *testing.T) (dir string, afterCheckpoint int64) {
	t.Helper()
	live, dir := filepath.Join(t.TempDir(), "live"), filepath.Join(t.TempDir(), "s")
	o := openVerify(t, live)
	for k := range 20 {
		putNode(t, o, k)
	}
	if err := o.Paged().Components().Checkpoint.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	afterCheckpoint = o.Paged().Components().WAL.DurablePos()
	for k := 20; k < 40; k++ {
		putNode(t, o, k)
	}
	// Nothing runs now, so this is what the disk holds.
	if err := os.CopyFS(dir, os.DirFS(live)); err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	return dir, afterCheckpoint
}

// frames returns the frames of the log in dir, and the file of its last segment.
func frames(t *testing.T, dir string) (recs []wal.Frame, seg string, end int64) {
	t.Helper()
	lg, err := wal.OpenLogWithOptions(filepath.Join(dir, "wal"), wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	for f := range lg.Frames() {
		recs = append(recs, f)
	}
	if err := lg.TailError(); err != nil {
		t.Fatal(err)
	}
	no, off := lg.TailSegment()
	return recs, wal.SegmentPath(filepath.Join(dir, "wal"), no), off
}

// TestCutLog: a record of the log after the last checkpoint is damaged. The open refuses
// the store; the repair names every commit that it drops, and the copy holds the others.
func TestCutLog(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	dir, ckpt := killed(t)
	recs, seg, fileEnd := frames(t, dir)
	good, err := os.ReadFile(seg) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	var after []int // frames written after the checkpoint
	at := make([]int64, len(recs))
	off := fileEnd
	for i := len(recs) - 1; i >= 0; i-- {
		off -= int64(wal.FrameSize(recs[i]))
		at[i] = off
		if int64(recs[i].Pos) >= ckpt {
			after = append(after, i)
		}
	}
	for n := range testfw.AtLeast(r, 6) {
		i := testfw.Pick(r, after)
		b := slices.Clone(good)
		b[at[i]+wal.PagedHeaderSize+r.Int64N(int64(len(recs[i].Payload)))] ^= 1 << r.IntN(8)
		if err := os.WriteFile(seg, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
			t.Fatal(err)
		}
		before := tree3996(t, dir)
		var damage *store.LogDamageError
		if _, err := store.OpenPaged(dir, mixedOptions(), verifyOpts()); !errors.As(err, &damage) {
			t.Fatalf("frame %d damaged: open = %v, want damage", i, err)
		}
		dst := filepath.Join(t.TempDir(), fmt.Sprint("r", n))
		rep, err := check.Repair(t.Context(), dir, dst, check.RepairOptions{CutLog: true})
		if err != nil {
			t.Fatal(err)
		}
		requireSame3996(t, before, tree3996(t, dir))
		if rep.DamagedAt != int64(recs[i].Pos) || rep.UnreadableFrames == 0 || !strings.Contains(rep.String(), "may have been a commit that was acknowledged") {
			t.Errorf("frame %d damaged: the report does not name it:\n%s", i, rep)
		}
		if !rep.Verify.OK() {
			t.Fatalf("the repaired store: %v", rep.Verify.Findings)
		}
		o := openVerify(t, dst)
		kept := nodesOf(t, o, 40)
		if err := o.CloseCtx(t.Context()); err != nil {
			t.Fatal(err)
		}
		for k, n := range kept {
			if k != n {
				t.Fatalf("frame %d damaged: the repaired store holds the nodes %v", i, kept)
			}
		}
		// The damaged frame may be the COMMIT of the first transaction that is lost.
		lost, unreadable := 40-len(kept), 0
		if rv, err := wal.DecodeRecord(recs[i].Payload); err == nil && rv.Type() == wal.RecCommit {
			unreadable = 1
		}
		if len(rep.Lost) != lost-unreadable || len(kept) < 20 {
			t.Errorf("frame %d damaged: the report names %d lost commits, and %d nodes are gone (%d commit unreadable)", i, len(rep.Lost), lost, unreadable)
		}
		if lost > 2 && !strings.Contains(rep.String(), "WAS ACKNOWLEDGED AND IS LOST") {
			t.Errorf("the report does not say that acknowledged commits are lost:\n%s", rep)
		}
	}
	if err := os.WriteFile(seg, good, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	// A sound log, and damage before the checkpoint, are refused.
	for name, frame := range map[string]int{"sound": -1, "before the checkpoint": 1} {
		b := slices.Clone(good)
		if frame >= 0 {
			b[at[frame]+wal.PagedHeaderSize] ^= 1
		}
		if err := os.WriteFile(seg, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
			t.Fatal(err)
		}
		if frame >= 0 && at[frame] < 32 {
			t.Skip("the log does not hold the records before the checkpoint any more")
		}
		dst := filepath.Join(t.TempDir(), "refused")
		if _, err := check.Repair(t.Context(), dir, dst, check.RepairOptions{CutLog: true}); !errors.Is(err, check.ErrNotRepairable) {
			t.Errorf("%s: Repair = %v, want ErrNotRepairable", name, err)
		}
		if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the refused repair created something", name)
		}
	}
}

// TestDamageBelowTheRedoPoint: a record that the last checkpoint has made obsolete is damaged. No open reads it, so
// the store opens with everything in it; Verify finds the damage.
func TestDamageBelowTheRedoPoint(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	o := openVerify(t, dir)
	for k := range 20 {
		putNode(t, o, k)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctl, ok, err := wal.ReadControl(filepath.Join(dir, "wal"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	recs, seg, end := frames(t, dir)
	old := slices.IndexFunc(recs, func(f wal.Frame) bool { return f.Pos >= ctl.CheckpointRedoPos })
	if old < 10 {
		t.Fatalf("%d records below the redo point %d", old, ctl.CheckpointRedoPos)
	}
	i := testfw.IntBetween(env.Rand(), 1, old-2) // neither the first of the segment nor the last before the redo point
	for _, f := range recs[i:] {
		end -= int64(wal.FrameSize(f))
	}
	b, err := os.ReadFile(seg) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	b[end+wal.PagedHeaderSize] ^= 1
	if err := os.WriteFile(seg, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{})
	if err != nil || rep.OK() {
		t.Errorf("Verify of a log with a damaged record %d = %+v, %v; want a finding", i, rep, err)
	}
	o = openVerify(t, dir)
	if got := nodesOf(t, o, 20); len(got) != 20 {
		t.Errorf("the store holds the nodes %v, want all 20", got)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestBackupOfAStoreWithAnObsoleteDamagedRecord: the store has damage below its redo point, which no open reads. Its
// backup opens with the same content. Damage of a backup at its redo point or after it is refused.
func TestBackupOfAStoreWithAnObsoleteDamagedRecord(t *testing.T) {
	testfw.Begin(t)
	root := t.TempDir()
	dir, sound, dst := filepath.Join(root, "s"), filepath.Join(root, "sound"), filepath.Join(root, "backup")
	o := openVerify(t, dir)
	for k := range 20 {
		putNode(t, o, k)
	}
	if _, err := o.BackupDir(t.Context(), sound, store.BackupOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	// flip changes a byte of record i of the log in dir, whose segment is b.
	flip := func(seg string, b []byte, recs []wal.Frame, end int64, i int) {
		t.Helper()
		for _, f := range recs[i:] {
			end -= int64(wal.FrameSize(f))
		}
		b = slices.Clone(b)
		b[end+wal.PagedHeaderSize] ^= 1
		if err := os.WriteFile(seg, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	load := func(dir string) (recs []wal.Frame, seg string, end int64, b []byte, redo int) {
		t.Helper()
		ctl, ok, err := wal.ReadControl(filepath.Join(dir, "wal"))
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		recs, seg, end = frames(t, dir)
		redo = slices.IndexFunc(recs, func(f wal.Frame) bool { return f.Pos == ctl.CheckpointRedoPos })
		if redo < 10 {
			t.Fatalf("%d records below the redo point", redo)
		}
		if b, err = os.ReadFile(seg); err != nil { //nolint:gosec // G304: the test's own store
			t.Fatal(err)
		}
		return recs, seg, end, b, redo
	}

	recs, seg, end, b, redo := load(sound)
	for _, i := range []int{redo, len(recs) - 1} {
		flip(seg, b, recs, end, i)
		var damage *store.LogDamageError
		if x, err := store.OpenPaged(sound, mixedOptions(), verifyOpts()); !errors.As(err, &damage) || damage.End != int64(recs[i].Pos) {
			if err == nil {
				_ = x.CloseCtx(t.Context())
			}
			t.Fatalf("a backup with record %d damaged, redo point at %d: open = %v, want damage", i, redo, err)
		}
	}

	recs, seg, end, b, _ = load(dir)
	flip(seg, b, recs, end, 5)
	o = openVerify(t, dir)
	want := nodesOf(t, o, 20)
	_, err := o.BackupDir(t.Context(), dst, store.BackupOptions{})
	if err := errors.Join(err, o.CloseCtx(t.Context())); err != nil {
		t.Fatal(err)
	}
	if rep, err := check.Verify(t.Context(), dst, check.VerifyOptions{}); err != nil || rep.OK() {
		t.Fatalf("Verify of the backup = %+v, %v: it does not hold the damaged record, so the test proves nothing", rep, err)
	}
	for range 2 { // as a copy, and as a store of its own
		o = openVerify(t, dst)
		if got := nodesOf(t, o, 20); len(want) != 20 || !slices.Equal(got, want) {
			t.Errorf("the backup holds the nodes %v, the store %v, want all 20", got, want)
		}
		if err := o.CloseCtx(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestVerifyNamesPagesNewerThanTheLog: the log lost its last records, cut between two of
// them, which no open can see (U2); pages with changes from after the cut are on the disk.
func TestVerifyNamesPagesNewerThanTheLog(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	o := openVerify(t, dir)
	for k := range 20 {
		putNode(t, o, k)
	}
	c := o.Paged().Components()
	if err := c.Checkpoint.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	for k := 20; k < 40; k++ {
		putNode(t, o, k)
	}
	// Written back as an eviction does, without a checkpoint.
	for f := range c.Frames.DirtyFrames() {
		if err := c.Pager.WriteBack(t.Context(), f); err != nil {
			t.Fatal(err)
		}
	}
	x := filepath.Join(t.TempDir(), "x")
	if err := os.CopyFS(x, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	rep, err := check.Verify(t.Context(), x, check.VerifyOptions{})
	if err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
		t.Fatalf("the store before the cut: %v, %+v", err, rep)
	}
	recs, seg, end := frames(t, x)
	cut := end
	for _, f := range recs[len(recs)-10:] {
		cut -= int64(wal.FrameSize(f))
	}
	if err := os.Truncate(seg, cut); err != nil {
		t.Fatal(err)
	}
	before := tree3996(t, x)
	rep, err = check.Verify(t.Context(), x, check.VerifyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() || !slices.ContainsFunc(rep.Findings, func(f check.VerifyFinding) bool {
		return f.Page > 0 && strings.Contains(f.Text, "above the end of the log")
	}) {
		t.Errorf("Verify does not name the pages newer than the log: %v", rep.Findings)
	}
	requireSame3996(t, before, tree3996(t, x))
}

// TestVerifyRefusals: no store, an open store, and a damaged page.
func TestVerifyRefusals(t *testing.T) {
	testfw.Begin(t)
	empty := t.TempDir()
	if _, err := check.Verify(t.Context(), empty, check.VerifyOptions{}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Verify of an empty directory = %v, want ErrNotExist", err)
	}
	if ents, err := os.ReadDir(empty); err != nil || len(ents) != 0 {
		t.Errorf("Verify created %v (%v)", ents, err)
	}
	dir := filepath.Join(t.TempDir(), "s")
	o := openVerify(t, dir)
	putNode(t, o, 0)
	if _, err := check.Verify(t.Context(), dir, check.VerifyOptions{}); !errors.Is(err, wal.ErrWALLocked) {
		t.Errorf("Verify of an open store = %v, want ErrWALLocked", err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{CrossReferences: true}); err != nil || !rep.OK() || rep.StaleIndexEntries != 0 || rep.Pages == 0 || rep.Frames == 0 {
		t.Errorf("Verify of a sound store = %+v, %v", rep, err)
	}
	f, err := os.OpenFile(filepath.Join(dir, pagefile.PagesDir, "nodes.bin"), os.O_RDWR, 0) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0xff}, 2*pagefile.PageSize+5000); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{})
	if err != nil || rep.OK() || rep.Findings[0].File != "pages/nodes.bin" || rep.Findings[0].Page != 2 {
		t.Errorf("Verify of a damaged page = %+v, %v", rep, err)
	}
}

func tree3996(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test
		out[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) < 8 {
		t.Fatalf("only %d files found in the store", len(out))
	}
	return out
}

func requireSame3996(t *testing.T, before, after map[string]string) {
	t.Helper()
	for p, b := range before {
		if after[p] != b {
			t.Errorf("the refused open changed %s", p)
		}
	}
}

func mixedOptions() store.Options[string, int64] {
	return store.Options[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()}
}

// TestStoreOfAnotherFormat: a sound store that another build wrote is not damaged. The
// check and the repair say that they cannot read it.
func TestStoreOfAnotherFormat(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	if err := openVerify(t, dir).CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	revise := func(k pagefile.FileKind) {
		path := filepath.Join(dir, pagefile.PagesDir, k.String())
		b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own store
		if err != nil {
			t.Fatal(err)
		}
		b[38]++ // formatMinor (storage format §5.1)
		pagefile.SetCRC((*[pagefile.PageSize]byte)(b), 0, k, 0)
		if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: as above
			t.Fatal(err)
		}
	}
	revise(pagefile.FileKindRels)
	if rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{}); err != nil || rep.OK() {
		t.Errorf("one file of another format: Verify = %+v, %v; want damage", rep, err)
	}
	for _, k := range pagefile.FileKinds() {
		if k != pagefile.FileKindRels {
			revise(k)
		}
	}
	if rep, err := check.Verify(t.Context(), dir, check.VerifyOptions{}); !errors.Is(err, store.ErrFormat) {
		t.Errorf("Verify = %+v, %v; want ErrFormat", rep, err)
	}
	dst := filepath.Join(t.TempDir(), "r")
	if _, err := check.Repair(t.Context(), dir, dst, check.RepairOptions{CutLog: true}); !errors.Is(err, store.ErrFormat) || errors.Is(err, check.ErrNotRepairable) {
		t.Errorf("Repair = %v, want ErrFormat and no word of damage", err)
	}
}

// endingCtx ends at its n-th look.
type endingCtx struct {
	context.Context //nolint:containedctx // it is a context
	left            int
}

func (c *endingCtx) Err() error {
	c.left--
	if c.left < 0 {
		return context.Canceled
	}
	return nil
}

// TestFailedRepairLeavesTheTarget: a repair that stops half-way leaves a target that was
// there, empty as it was, and never touches one that another process has.
func TestFailedRepairLeavesTheTarget(t *testing.T) {
	testfw.Begin(t)
	dir, _ := killed(t)
	recs, seg, end := frames(t, dir)
	b, err := os.ReadFile(seg) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	b[end-int64(wal.FrameSize(recs[len(recs)-1]))+wal.PagedHeaderSize] ^= 1
	if err := os.WriteFile(seg, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "r")
	if err := os.Mkdir(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	copying := 0
	for looks := 64; ; looks += 64 {
		_, err := check.Repair(&endingCtx{Context: context.Background(), left: looks}, dir, dst, check.RepairOptions{CutLog: true})
		if err == nil {
			break
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if strings.Contains(err.Error(), "into") {
			copying++
		}
		if ents, err := os.ReadDir(dst); err != nil || len(ents) != 0 {
			t.Fatalf("after %d looks: the target holds %v (%v), want it empty and in place", looks, ents, err)
		}
	}
	if copying == 0 {
		t.Error("no repair stopped while it copied: the test proves nothing")
	}
	for _, dst := range []string{filepath.Join(dir, "r"), dir} {
		if _, err := check.Repair(t.Context(), dir, dst, check.RepairOptions{CutLog: true}); !errors.Is(err, check.ErrTarget) {
			t.Errorf("repair into %s = %v, want ErrTarget", dst, err)
		}
	}
}
