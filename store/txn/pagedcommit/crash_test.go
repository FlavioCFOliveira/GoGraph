package pagedcommit_test

// Durable-store tests of the paged commit path (task 3498): a crash between
// the COMMIT append and the publication, the SyncGroup gate on every commit
// acknowledgement, and interleaved WAL records of concurrent transactions.
// The store lives in t.TempDir, which the test run places on the RAM drive
// (TMPDIR).
//
// A crash is modelled as in the store/recovery crash tests: a copy of the
// open, quiescent store directory — data files first, then the WAL — with the
// checkpointer held off, so every page on disk was written under the WAL rule
// before the WAL was copied. Cutting the copied WAL at a record boundary at or
// above the highest page LSN on disk gives the state of an earlier crash.

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type pOpened = store.Opened[string, int64]

// openDurable opens (or creates) the paged store in dir and closes it at
// cleanup. latency injects the seeded fsync latency of concurrency tests.
func openDurable(t *testing.T, dir string, latency bool) *pOpened {
	t.Helper()
	popts := pagedOptions()
	if latency {
		popts.SyncLatency = synclatency.ForTest(t)
	}
	o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[string, int64]{
		Codec: storeOptions().Codec, WeightCodec: storeOptions().WeightCodec,
	}, popts)
	if err != nil {
		t.Fatalf("open paged store %s: %v", dir, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := o.CloseCtx(ctx); err != nil {
			t.Errorf("close paged store %s: %v", dir, err)
		}
	})
	return o
}

// recoveredState opens the crash image dir, waits for every recovery loser's
// rollback (a reader must not walk a loser's chain while it is restored:
// FINDING 5106 on task 3481), and returns its state, counts checked.
func recoveredState(t *testing.T, dir string) *state {
	t.Helper()
	o := openDurable(t, dir, false)
	g := o.Paged()
	if out := o.PagedRecovery(); out != nil {
		for _, l := range out.Losers {
			awaitRollback(t, g, l.TxID)
		}
	}
	st := readState(t, g)
	checkCounts(t, g, st)
	return st
}

func awaitRollback(t *testing.T, g *pGraph, txid uint64) {
	t.Helper()
	c := g.Components()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, _ := c.Status.Resolve(txid)
		if st == mvcc.StatusAborted || st == mvcc.StatusAbsent {
			return
		}
		if err := c.Rollback.Err(); err != nil {
			t.Fatalf("rollback pool: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("rollback of %#x not finished (status %v)", txid, st)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestCrash_BetweenCommitAppendAndPublish: the durable state a crash leaves
// between the COMMIT append and the publication is the WAL with or without
// the COMMIT record. With it (the record reached the disk) recovery shows the
// whole transaction; without it — cut at the COMMIT record, or inside the
// transaction's page records — recovery shows none of it and every earlier
// commit, with the count store matching the records in every image.
func TestCrash_BetweenCommitAppendAndPublish(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "db")
	o := openDurable(t, dir, false)
	s := o.Store()

	tx := s.Begin()
	for _, err := range []error{
		tx.SetNodeLabel("p", "A"), tx.SetNodeProperty("p", "v", lpg.Int64Value(1)),
		tx.AddEdge("p", "q", 5), tx.SetEdgeLabel("p", "q", "T"),
	} {
		if err != nil {
			t.Fatalf("seed buffer: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	seeded := readState(t, o.Paged())

	tx = s.Begin()
	for _, err := range []error{
		tx.SetNodeProperty("p", "v", lpg.Int64Value(2)), tx.RemoveNodeLabel("p", "A"),
		tx.SetNodeLabel("n", "New"), tx.AddEdge("n", "p", 7), tx.SetEdgeProperty("n", "p", "k", lpg.Int64Value(3)),
		tx.RemoveEdge("p", "q"),
	} {
		if err != nil {
			t.Fatalf("target buffer: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("target commit: %v", err)
	}
	committed := readState(t, o.Paged())

	img := filepath.Join(root, "img")
	crashCopy(t, dir, img)
	recs := scanWAL(t, img)
	ci := slices.IndexFunc(recs, func(r walRec) bool { return r.typ == wal.RecCommit && r.end == lastCommitEnd(recs) })
	if ci < 0 {
		t.Fatal("no COMMIT record in the crash image")
	}
	target := recs[ci].txid
	first := slices.IndexFunc(recs, func(r walRec) bool { return r.txid == target })
	if first >= ci {
		t.Fatalf("the target transaction has no page record before its COMMIT (first %d, commit %d)", first, ci)
	}
	diskLSN := maxDiskLSN(t, img)

	images := []struct {
		name string
		cut  uint64 // 0: the whole WAL
		want *state
	}{
		{"commit-record-on-disk", 0, committed},
		{"crash-before-commit-record", recs[ci].pos, seeded},
		{"crash-inside-page-records", recs[first].end, seeded},
	}
	for _, im := range images {
		t.Run(im.name, func(t *testing.T) {
			d := filepath.Join(root, im.name)
			crashCopy(t, img, d)
			if im.cut != 0 {
				if diskLSN > im.cut {
					t.Fatalf("a data page on disk has LSN %d above the cut %d: not a crash state", diskLSN, im.cut)
				}
				cutWAL(t, d, im.cut)
			}
			sameLines(t, im.name, im.want.lines, recoveredState(t, d).lines)
		})
	}
}

// lastCommitEnd returns the end of the last COMMIT record of recs.
func lastCommitEnd(recs []walRec) uint64 {
	var end uint64
	for _, r := range recs {
		if r.typ == wal.RecCommit {
			end = r.end
		}
	}
	return end
}

// TestCommit_AcknowledgedOnlyOnceCommitRecordIsDurable: under an injected
// fsync latency, the WAL's durable position sampled the moment each Commit
// returns covers that transaction's COMMIT record (the k-th commit is the k-th
// COMMIT record: one writer, no other transaction).
func TestCommit_AcknowledgedOnlyOnceCommitRecordIsDurable(t *testing.T) {
	t.Parallel()
	const commits = 8
	root := t.TempDir()
	dir := filepath.Join(root, "db")
	o := openDurable(t, dir, true)
	s := o.Store()
	w := o.WAL()
	durable := make([]int64, 0, commits)
	for i := range commits {
		tx := s.Begin()
		if err := errors.Join(
			tx.SetNodeProperty("n", "i", lpg.Int64Value(int64(i))),
			tx.AddEdge("n", "m", int64(i)),
		); err != nil {
			t.Fatalf("buffer %d: %v", i, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		durable = append(durable, w.DurablePos())
	}
	img := filepath.Join(root, "img")
	crashCopy(t, dir, img)
	var ends []uint64
	for _, r := range scanWAL(t, img) {
		if r.typ == wal.RecCommit {
			ends = append(ends, r.end)
		}
	}
	if len(ends) != commits {
		t.Fatalf("%d COMMIT records, want %d", len(ends), commits)
	}
	for i, end := range ends {
		if durable[i] < 0 || uint64(durable[i]) < end {
			t.Fatalf("commit %d returned with the WAL durable at %d, below its COMMIT record end %d", i, durable[i], end)
		}
	}
}

// TestCommit_InterleavedRecordsBothCommit: an explicit transaction writes,
// a store commit of another record runs to completion, and the explicit
// transaction writes again and commits. Their WAL records interleave (no
// contiguity requirement, D4a); both commits are visible live and after
// recovery of a crash image.
func TestCommit_InterleavedRecordsBothCommit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "db")
	o := openDurable(t, dir, true)
	g := o.Paged()
	ctx := t.Context()

	a, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, _, err := a.CreateKeyedNode(ctx, "x", []string{"A"}, nil); err != nil {
		t.Fatalf("A writes x: %v", err)
	}
	tx := o.Store().Begin()
	if err := errors.Join(tx.SetNodeLabel("y", "B"), tx.AddEdge("y", "w", 1)); err != nil {
		t.Fatalf("B buffer: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("B commit: %v", err)
	}
	if _, _, err := a.CreateKeyedNode(ctx, "z", []string{"A"}, nil); err != nil {
		t.Fatalf("A writes z: %v", err)
	}
	aTx := a.TxID()
	if err := a.Commit(ctx); err != nil {
		t.Fatalf("A commit: %v", err)
	}
	want := []string{"N w [] {}", "N x [A] {}", "N y [B] {}", "N z [A] {}", "R y-[]->w w=1 {}"}
	sameLines(t, "live", want, readState(t, g).lines)

	img := filepath.Join(root, "img")
	crashCopy(t, dir, img)
	recs := scanWAL(t, img)
	aBefore, aAfter, bCommit := -1, -1, -1
	for i, r := range recs {
		if r.typ == wal.RecCommit && r.txid != aTx && bCommit < 0 {
			bCommit = i
		}
	}
	if bCommit < 0 {
		t.Fatal("no COMMIT record of the store commit")
	}
	for i, r := range recs {
		if r.txid != aTx {
			continue
		}
		if i < bCommit && aBefore < 0 {
			aBefore = i
		}
		if i > bCommit {
			aAfter = i
		}
	}
	if aBefore < 0 || aAfter < 0 {
		t.Fatalf("records of A do not interleave with B's COMMIT (A before %d, after %d, B commit %d)", aBefore, aAfter, bCommit)
	}
	sameLines(t, "recovered", want, recoveredState(t, img).lines)
}

// ---- crash images and the WAL -------------------------------------------------

// crashCopy copies the store directory src to dst: every file under pages/
// first, then the rest (the WAL control file and segments).
func crashCopy(t *testing.T, src, dst string) {
	t.Helper()
	var data, rest []string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rel, pagefile.PagesDir+string(filepath.Separator)) {
			data = append(data, rel)
		} else {
			rest = append(rest, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", src, err)
	}
	for _, rel := range append(data, rest...) {
		if err := copyFile(filepath.Join(src, rel), filepath.Join(dst, rel)); err != nil {
			t.Fatalf("copy %s: %v", rel, err)
		}
	}
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src) //nolint:gosec // G304: a file of the test's own t.TempDir store
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()                                       // read-only
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: a file of the test's own t.TempDir
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return errors.Join(err, out.Close())
	}
	return out.Close()
}

// walRec is one record of a paged WAL.
type walRec struct {
	pos, end uint64
	typ      wal.RecordType
	txid     uint64
	// undo reports a record carrying an undo.bin block: a WRITE that
	// appended an UPDATE undo record (a coalesced rewrite of the same
	// statement carries none, sprint decision D570).
	undo bool
}

// scanWAL returns the records of the paged WAL of dir.
func scanWAL(t *testing.T, dir string) []walRec {
	t.Helper()
	log, err := wal.OpenLogWithOptions(filepath.Join(dir, paged.WALFileName), wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer func() { _ = log.Close() }() // read-only
	var out []walRec
	for f := range log.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatalf("decode record at %d: %v", f.Pos, err)
		}
		r := walRec{pos: f.Pos, end: f.Pos + wal.PagedHeaderSize + uint64(len(f.Payload)), typ: rv.Type(), txid: rv.TxID()}
		bc := rv.Blocks()
		for b, ok := bc.Next(); ok; b, ok = bc.Next() {
			r.undo = r.undo || pagefile.FileKind(b.FileKind) == pagefile.FileKindUndo
		}
		out = append(out, r)
	}
	if err := log.TailError(); err != nil && !errors.Is(err, wal.ErrTornFrame) {
		t.Fatalf("log tail: %v", err)
	}
	return out
}

// segHeaderBytes is the WAL segment header (store/wal control.go).
const segHeaderBytes = 32

// cutWAL truncates the WAL of dir at logical position pos (a record
// boundary) and removes every later segment.
func cutWAL(t *testing.T, dir string, pos uint64) {
	t.Helper()
	segDir := wal.SegmentDir(filepath.Join(dir, paged.WALFileName))
	ents, err := os.ReadDir(segDir)
	if err != nil {
		t.Fatalf("read segment dir: %v", err)
	}
	type seg struct {
		path  string
		first uint64
		none  bool
	}
	var segs []seg
	for _, e := range ents { // zero-padded hexadecimal names: sorted
		if e.IsDir() {
			continue
		}
		sg := seg{path: filepath.Join(segDir, e.Name())}
		f, err := os.Open(sg.path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Seek(segHeaderBytes, io.SeekStart); err == nil {
			var fr wal.Frame
			fr, err = wal.DecodePaged(f)
			sg.first = fr.Pos
		}
		_ = f.Close() // read-only
		sg.none = err != nil
		segs = append(segs, sg)
	}
	at := -1
	for i, sg := range segs {
		if !sg.none && sg.first <= pos {
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("no WAL segment holds position %d", pos)
	}
	if err := os.Truncate(segs[at].path, int64(segHeaderBytes+pos-segs[at].first)); err != nil {
		t.Fatalf("truncate WAL: %v", err)
	}
	for _, sg := range segs[at+1:] {
		if err := os.Remove(sg.path); err != nil {
			t.Fatalf("remove later segment: %v", err)
		}
	}
}

// maxDiskLSN returns the highest page LSN the data files of dir hold.
func maxDiskLSN(t *testing.T, dir string) uint64 {
	t.Helper()
	var hw uint64
	ents, err := os.ReadDir(filepath.Join(dir, pagefile.PagesDir))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, pagefile.PageSize)
	for _, e := range ents {
		f, err := os.Open(filepath.Join(dir, pagefile.PagesDir, e.Name())) //nolint:gosec // G304: a data file of the test's own t.TempDir store
		if err != nil {
			t.Fatal(err)
		}
		for off := int64(0); ; off += pagefile.PageSize {
			if _, err := f.ReadAt(buf, off); err != nil {
				break
			}
			hw = max(hw, binary.LittleEndian.Uint64(buf))
		}
		_ = f.Close() // read-only
	}
	return hw
}
