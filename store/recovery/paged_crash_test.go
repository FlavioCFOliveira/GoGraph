package recovery_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Deterministic crash tests of the paged engine's ARIES-lite recovery
// (store/recovery.RecoverPaged, reached through store.OpenPagedCtx; sprint 382
// task 3481). Each test runs a seeded workload, takes crash images (see
// paged_crash_helpers_test.go), recovers them and compares the visible graph
// with the model of the committed transactions: committed transactions
// survive, uncommitted ones vanish, no partial state is visible.

// redoFloor returns the lowest WAL position a crash image of dir may be cut
// at: the end of the CHECKPOINT record carrying the control file's redo
// position, raised to the highest page LSN on disk (the WAL rule).
func redoFloor(t *testing.T, dir string, recs []walRec) uint64 {
	t.Helper()
	ctl, ok, err := wal.ReadControl(filepath.Join(dir, paged.WALFileName))
	if err != nil || !ok {
		t.Fatalf("read control: %v (found %v)", err, ok)
	}
	floor := maxDiskLSN(t, dir)
	if ctl.CheckpointRedoPos == 0 {
		return floor
	}
	for _, r := range recs {
		if r.typ == wal.RecCheckpoint && r.pos >= ctl.CheckpointRedoPos {
			return max(floor, r.end)
		}
	}
	t.Fatalf("no CHECKPOINT record at or after the redo position %d", ctl.CheckpointRedoPos)
	return 0
}

// recordEnds returns the ends of the records of txid of type typ.
func recordEnds(recs []walRec, txid uint64, typ wal.RecordType) []uint64 {
	var out []uint64
	for _, r := range recs {
		if r.txid == txid && r.typ == typ {
			out = append(out, r.end)
		}
	}
	return out
}

// firstRecordOf returns the position of the first record of txid, or 0.
func firstRecordOf(recs []walRec, txid uint64) uint64 {
	for _, r := range recs {
		if r.txid == txid {
			return r.pos
		}
	}
	return 0
}

// hasLoser reports whether out lists txid as a loser.
func hasLoser(out *recovery.PagedOutcome, txid uint64) bool {
	return out != nil && slices.ContainsFunc(out.Losers, func(e wal.ATTEntry) bool { return e.TxID == txid })
}

// openCut copies img to a fresh directory, cuts its WAL at pos and opens it.
func openCut(t *testing.T, img, dir string, recs []walRec, pos uint64) *pOpened {
	t.Helper()
	copyDir(t, img, dir)
	cutWAL(t, dir, recs, pos)
	return mustOpenPaged(t, dir, pagedOpts(0))
}

// TestPagedRecovery_WALCuts cuts one crash image at record boundaries from
// the redo floor to the end of its log, while a transaction that never
// commits holds a node: every cut recovers exactly the transactions whose
// COMMIT record it holds, the open transaction is a loser once its first
// record is in the log and is never visible, and the count store, the node-id
// high-water, the clock and the txid sequences resume above the cut's state.
func TestPagedRecovery_WALCuts(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), 2)
	w.run(t, 10)
	l := w.beginLoser(t, 4)
	w.run(t, 16)
	w.loserWrite(t, l, 3)
	w.run(t, 6)
	ltx := l.tx.TxID()
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	l.rollback(t)
	closePaged(t, o)

	recs := scanWAL(t, img)
	floor := redoFloor(t, img, recs)
	loserStart := firstRecordOf(recs, ltx)
	if loserStart == 0 {
		t.Fatal("the open transaction logged nothing before the crash image")
	}
	cuts := sortedCuts(recs, floor, 16)
	if len(cuts) < 8 {
		t.Fatalf("only %d cuts above the redo floor %d", len(cuts), floor)
	}
	first, last := committedAt(recs, w.byTS, cuts[0]), committedAt(recs, w.byTS, cuts[len(cuts)-1])
	t.Logf("%d records, redo floor %d, loser first record %d, %d cuts covering committed states %d..%d of %d",
		len(recs), floor, loserStart, len(cuts), first, last, len(w.states)-1)
	if last != len(w.states)-1 || first >= last {
		t.Fatalf("the cuts cover committed states %d..%d, not a range ending at %d", first, last, len(w.states)-1)
	}
	for i, c := range cuts {
		t.Run(fmt.Sprintf("cut=%d", c), func(t *testing.T) {
			dir := filepath.Join(root, fmt.Sprintf("cut%d", i))
			r := openCut(t, img, dir, recs, c)
			want := w.states[committedAt(recs, w.byTS, c)]
			checkState(t, r, want)
			out := r.PagedRecovery()
			if got := hasLoser(out, ltx); got != (c > loserStart) {
				t.Fatalf("loser %#x listed %v, want %v (first record at %d)", ltx, got, c > loserStart, loserStart)
			}
			checkLosers(t, out, recs, c)
			checkResume(t, r, out, want)
			closePaged(t, r)
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// checkLosers checks that the losers of a recovery of a log cut at cut are
// exactly the transactions with a record before the cut and neither a COMMIT
// nor an END record before it: a rolled-back transaction (END) is never
// undone again, and no unfinished one is missed.
func checkLosers(t *testing.T, out *recovery.PagedOutcome, recs []walRec, cut uint64) {
	t.Helper()
	open := map[uint64]bool{}
	for _, r := range recs {
		if r.end > cut || r.txid == 0 {
			continue
		}
		key := r.txid &^ (mvcc.ImplicitTxBit | mvcc.BoundedTxBit)
		switch r.typ {
		case wal.RecCommit, wal.RecEnd:
			open[key] = false
		default:
			if _, seen := open[key]; !seen {
				open[key] = true
			}
		}
	}
	got := map[uint64]bool{}
	if out != nil {
		for _, e := range out.Losers {
			got[e.TxID&^(mvcc.ImplicitTxBit|mvcc.BoundedTxBit)] = true
		}
	}
	for id, isOpen := range open {
		if isOpen != got[id] {
			t.Fatalf("transaction %#x: loser %v, want %v (log cut at %d)", id, got[id], isOpen, cut)
		}
	}
	for id := range got {
		if _, ok := open[id]; !ok {
			t.Fatalf("loser %#x has no record before the cut at %d", id, cut)
		}
	}
}

// checkResume checks the restored floors: a new transaction's txid is above
// its stream's high-water, and the txid of the last committed transaction
// resolves committed.
func checkResume(t *testing.T, o *pOpened, out *recovery.PagedOutcome, want state) {
	t.Helper()
	g := o.Paged()
	ctx := t.Context()
	if want.txid != 0 {
		st, _ := g.Components().Status.Resolve(want.txid)
		if st != mvcc.StatusAbsent && st != mvcc.StatusCommitted {
			t.Fatalf("committed txid %#x resolves %v after recovery", want.txid, st)
		}
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, _, err := tx.CreateKeyedNode(ctx, "resume-probe", nil, nil); err != nil {
		t.Fatalf("write after recovery: %v", err)
	}
	id := tx.TxID()
	s := mvcc.TxIDStream(id)
	if out != nil && s < len(out.StreamHighWater) && mvcc.TxIDSeq(id) <= out.StreamHighWater[s] {
		t.Fatalf("new txid %#x (stream %d seq %d) not above the high-water %d", id, s, mvcc.TxIDSeq(id), out.StreamHighWater[s])
	}
	if want.txid != 0 && mvcc.TxIDStream(want.txid) == s && mvcc.TxIDSeq(id) <= mvcc.TxIDSeq(want.txid) {
		t.Fatalf("new txid %#x reuses the sequence of committed %#x", id, want.txid)
	}
}

// TestPagedRecovery_TornAndCorruptTail tears the final frame of a crash
// image (clean: the append was never acknowledged) and corrupts it (unclean:
// the store is refused and nothing is written).
func TestPagedRecovery_TornAndCorruptTail(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), 3)
	w.run(t, 16)
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	closePaged(t, o)
	recs := scanWAL(t, img)
	floor := redoFloor(t, img, recs)
	cuts := sortedCuts(recs, floor, 4)
	for i, c := range cuts[:len(cuts)-1] {
		// The frame that starts at c.
		j := slices.IndexFunc(recs, func(r walRec) bool { return r.pos == c })
		if j < 0 {
			t.Fatalf("no frame starts at %d", c)
		}
		next := recs[j]
		want := w.states[committedAt(recs, w.byTS, c)]
		for _, torn := range []uint64{1, wal.PagedHeaderSize - 1, wal.PagedHeaderSize + (next.end-next.pos-wal.PagedHeaderSize)/2, next.end - next.pos - 1} {
			t.Run(fmt.Sprintf("torn cut=%d+%d", c, torn), func(t *testing.T) {
				dir := filepath.Join(root, fmt.Sprintf("torn%d-%d", i, torn))
				r := openCut(t, img, dir, recs, c+torn)
				checkState(t, r, want)
				if out := r.PagedRecovery(); out != nil && !out.IsClean() {
					t.Fatalf("torn final frame reported unclean: %v", out.TailErr)
				}
				closePaged(t, r)
			})
		}
		// Frame header (storage format §14.2): magic 0–3, version 4–5, flags 6–7,
		// length 8–11, position 12–19, prevLen 20–23, store id 24–31, durable position
		// 32–39, payload checksum 40–43, header checksum 44–47; the payload follows. A
		// frame that was written whole and does not verify is damage, whatever the byte
		// (§14.8, C5): the store is refused.
		for _, tc := range []struct {
			name string
			off  uint64
		}{
			{"magic", 0},
			{"version", 4},
			{"length", 8},
			{"position", 12},
			{"durable position", 33},
			{"payload checksum", 41},
			{"header checksum", 45},
			{"payload first", wal.PagedHeaderSize},
			{"payload last", next.end - next.pos - 1},
		} {
			t.Run(fmt.Sprintf("corrupt %s cut=%d", tc.name, next.end), func(t *testing.T) {
				dir := filepath.Join(root, fmt.Sprintf("crc%d-%s", i, tc.name))
				copyDir(t, img, dir)
				cutWAL(t, dir, recs, next.end)
				flipWALByte(t, dir, recs, next.pos+tc.off)
				before := snapshotFiles(t, dir)
				looksUnwritten := hasZeroSector(t, dir, next.pos, next.end)
				o, err := openPagedStore(t.Context(), dir, pagedOpts(0))
				if err == nil {
					defer func() { _ = o.CloseCtx(context.Background()) }()
					// Legal in one case only (§14.8, U3): the content of the frame has a
					// sector of zeros, which looks like one that was never written, and
					// its header still says where the frame ends. The open reports what
					// it leaves out.
					if tc.off < wal.PagedHeaderSize || !looksUnwritten {
						t.Fatal("a store whose final frame is corrupt opened")
					}
					if d := o.PagedRecovery().DiscardedTail; d == nil || uint64(d.From) != next.pos || uint64(d.To) != next.end {
						t.Fatalf("the open reports the discarded range %+v, want [%d, %d)", d, next.pos, next.end)
					}
					checkState(t, o, want)
					return
				}
				var damage *store.LogDamageError
				if !errors.Is(err, store.ErrUncleanRecovery) || !errors.Is(err, pagefile.ErrCorrupt) || !errors.As(err, &damage) {
					t.Fatalf("open error %v does not report the damage of the log", err)
				}
				if uint64(damage.End) != next.pos {
					t.Fatalf("the damage is reported at %d, want %d", damage.End, next.pos)
				}
				if after := snapshotFiles(t, dir); !maps2Equal(before, after) {
					t.Fatal("the refused open changed the store directory")
				}
			})
		}
	}
}

// hasZeroSector reports whether a 512-byte sector of the file holds only zeros of the
// frame at [pos, end).
func hasZeroSector(t *testing.T, dir string, pos, end uint64) bool {
	t.Helper()
	segs := segmentsOf(t, dir)
	sg := segs[segmentAt(t, segs, pos)]
	b, err := os.ReadFile(sg.path)
	if err != nil {
		t.Fatal(err)
	}
	from, to := segHeaderBytes+pos-sg.first, segHeaderBytes+end-sg.first
	for from < to {
		next := min(to, from/512*512+512)
		if len(bytes.Trim(b[from:next], "\x00")) == 0 {
			return true
		}
		from = next
	}
	return false
}

// snapshotFiles returns the content of every file under dir.
func snapshotFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: path under t.TempDir
		out[p] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func maps2Equal(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

// TestPagedRecovery_CheckpointATTLoser checkpoints while a transaction is
// open, so the loser is known to recovery only through the CHECKPOINT
// record's active-transaction table (no record of it after the redo
// position): it is undone. The txid sequences resume above the checkpoint's
// high-waters, and the stamps of the previous incarnation resolve committed.
func TestPagedRecovery_CheckpointATTLoser(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	g := o.Paged()
	w := newWorkload(g, 4)
	w.run(t, 8)
	l := w.beginLoser(t, 3)
	ltx := l.tx.TxID()
	if err := g.Components().Checkpoint.RunOnce(t.Context()); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	w.run(t, 8)
	img := filepath.Join(root, "img")
	nodeHW, relHW := g.Components().NodeIDs.HighWater(), g.Components().RelIDs.HighWater()
	crashCopy(t, live, img)
	l.rollback(t)
	closePaged(t, o)

	recs := scanWAL(t, img)
	ctl, _, err := wal.ReadControl(filepath.Join(img, paged.WALFileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.txid == ltx && r.pos >= ctl.CheckpointRedoPos {
			t.Fatalf("the loser has a record at %d, after the redo position %d: not an ATT-only loser", r.pos, ctl.CheckpointRedoPos)
		}
	}
	r := mustOpenPaged(t, filepath.Join(root, "img"), pagedOpts(0))
	out := r.PagedRecovery()
	if !hasLoser(out, ltx) {
		t.Fatalf("ATT-only loser %#x not recovered as a loser: %+v", ltx, out.Losers)
	}
	want := w.states[len(w.states)-1]
	checkState(t, r, want)
	if n, rl := r.Paged().Components().NodeIDs.HighWater(), r.Paged().Components().RelIDs.HighWater(); n != nodeHW || rl != relHW {
		t.Fatalf("id high-waters after recovery: nodes %d rels %d, before the crash %d %d", n, rl, nodeHW, relHW)
	}
	checkResume(t, r, out, want)
	awaitLoserRollback(t, r.Paged(), ltx)
	// The frozen node is writable again: the loser's claim is gone.
	for y := range w.frozen {
		if err := r.Paged().Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
			return tx.SetNodeProperty(t.Context(), w.m.nodes[y].id, "v", lpg.Int64Value(7))
		}); err != nil {
			t.Fatalf("update %s after the loser's rollback: %v", y, err)
		}
		w.m.nodes[y].props["v"] = lpg.Int64Value(7)
	}
	checkState(t, r, w.m.state(0))
}

// TestPagedRecovery_CrashDuringUndo recovers an image with a loser, lets the
// background rollback run to its END, and cuts the resulting log at every
// record of the rollback (CLRs and END): every cut converges to the same
// state. One cut in the middle is then recovered, rolled back again and cut
// again (a crash during the undo of a recovery). A transaction whose END is
// in the log is never a loser again.
func TestPagedRecovery_CrashDuringUndo(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), 5)
	w.run(t, 6)
	l := w.beginLoser(t, 6)
	w.run(t, 4)
	w.loserWrite(t, l, 4)
	w.run(t, 2)
	ltx := l.tx.TxID()
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	l.rollback(t)
	closePaged(t, o)
	want := w.states[len(w.states)-1]

	// Level 1: the rollback of the loser after the first recovery.
	img2 := undoImage(t, root, img, "undo1", ltx, want)
	cuts := undoCuts(t, img2, ltx)
	mid := cuts[len(cuts)/2]
	for i, c := range cuts {
		t.Run(fmt.Sprintf("level1 cut=%d", c), func(t *testing.T) {
			recs := scanWAL(t, img2)
			r := openCut(t, img2, filepath.Join(root, fmt.Sprintf("u1-%d", i)), recs, c)
			ended := slices.Contains(recordEnds(recs, ltx, wal.RecEnd), c)
			if got := hasLoser(r.PagedRecovery(), ltx); got == ended {
				t.Fatalf("loser listed %v with END in the log %v", got, ended)
			}
			checkState(t, r, want)
			awaitLoserRollback(t, r.Paged(), ltx)
			checkState(t, r, want)
			closePaged(t, r)
		})
	}

	// Level 2: crash in the middle of the first rollback, recover, crash
	// again during the second rollback.
	recs := scanWAL(t, img2)
	cutDir := filepath.Join(root, "mid")
	copyDir(t, img2, cutDir)
	cutWAL(t, cutDir, recs, mid)
	img3 := undoImage(t, root, cutDir, "undo2", ltx, want)
	for i, c := range undoCuts(t, img3, ltx) {
		t.Run(fmt.Sprintf("level2 cut=%d", c), func(t *testing.T) {
			r := openCut(t, img3, filepath.Join(root, fmt.Sprintf("u2-%d", i)), scanWAL(t, img3), c)
			checkState(t, r, want)
			awaitLoserRollback(t, r.Paged(), ltx)
			closePaged(t, r)
		})
	}
}

// undoImage opens a copy of img, waits for the rollback of loser ltx, checks
// the state and takes a crash image of the result.
func undoImage(t *testing.T, root, img, name string, ltx uint64, want state) string {
	t.Helper()
	dir := filepath.Join(root, name+"-live")
	copyDir(t, img, dir)
	r := mustOpenPaged(t, dir, pagedOpts(0))
	if !hasLoser(r.PagedRecovery(), ltx) {
		t.Fatalf("%s: %#x is not a loser", name, ltx)
	}
	awaitLoserRollback(t, r.Paged(), ltx)
	checkState(t, r, want)
	// The rollback's CLR and END records are not flushed on their own (no
	// commit waits for them): flush them so the image holds them.
	c := r.Paged().Components()
	if err := c.WAL.SyncGroup(c.WAL.InsertPos()); err != nil {
		t.Fatalf("flush WAL: %v", err)
	}
	out := filepath.Join(root, name)
	crashCopy(t, dir, out)
	closePaged(t, r)
	return out
}

// undoCuts returns cut positions of img at its loser's CLR and END records
// above the redo floor: at most 8, from the first CLR to the END.
func undoCuts(t *testing.T, img string, ltx uint64) []uint64 {
	t.Helper()
	recs := scanWAL(t, img)
	floor := redoFloor(t, img, recs)
	clrs := recordEnds(recs, ltx, wal.RecCLR)
	ends := recordEnds(recs, ltx, wal.RecEnd)
	if len(clrs) < 2 || len(ends) != 1 {
		t.Fatalf("rollback logged %d CLRs and %d END records", len(clrs), len(ends))
	}
	var cuts []uint64
	for _, c := range append(clrs, ends...) {
		if c >= floor {
			cuts = append(cuts, c)
		}
	}
	if len(cuts) < 2 {
		t.Fatalf("only %d undo cuts above the redo floor %d", len(cuts), floor)
	}
	// At most 8, evenly spread, always with the first CLR and the END.
	if n := 8; len(cuts) > n {
		s := make([]uint64, 0, n)
		for i := range n {
			s = append(s, cuts[i*(len(cuts)-1)/(n-1)])
		}
		cuts = slices.Compact(s)
	}
	return cuts
}

// TestPagedRecovery_TornPageRepairedFromImage tears a data-page write at a
// device sector (internal/testfs ShortWrite) during a checkpoint flush and
// fails every later data write (the crash): recovery installs the page's
// full-page image, logged by its first change after the redo position, over
// the torn copy without reading it.
func TestPagedRecovery_TornPageRepairedFromImage(t *testing.T) {
	for _, tc := range []struct {
		sectors int
		// torn: the torn write must leave a page failing its checksum. A
		// longer prefix may cover every changed byte of the page (then the
		// write is complete in effect); one sector never covers the body.
		torn bool
	}{{1, true}, {13, false}, {pagefile.PageSize/512 - 1, false}} {
		sectors := tc.sectors
		t.Run(fmt.Sprintf("sectors=%d", sectors), func(t *testing.T) {
			root := t.TempDir()
			live := filepath.Join(root, "live")
			fsys := testfs.NewFS(testfs.FSOptions{})
			t.Cleanup(func() { _ = fsys.Close() })
			popts := pagedOpts(0)
			popts.FS = testfs.NewPageFS(fsys)
			o := mustOpenPaged(t, live, popts)
			g := o.Paged()
			w := newWorkload(g, 6)
			w.run(t, 8)
			if err := g.Components().Checkpoint.RunOnce(t.Context()); err != nil {
				t.Fatalf("checkpoint: %v", err)
			}
			w.run(t, 10)
			bin := testfs.PathBase("*.bin")
			fsys.Arm(testfs.Rule{Ops: testfs.Ops(testfs.OpWrite), Path: bin, ShortWrite: sectors * 512, Err: testfs.ErrInjected, Times: 1})
			fsys.Arm(testfs.Rule{Ops: testfs.Ops(testfs.OpWrite, testfs.OpSync), Path: bin, Err: testfs.ErrInjected, Skip: 1})
			if err := g.Components().Checkpoint.RunOnce(t.Context()); err == nil {
				t.Fatal("checkpoint succeeded over a failed page write")
			}
			img := filepath.Join(root, "img")
			crashCopy(t, live, img)
			_ = o.CloseCtx(context.Background()) // the store is fail-stopped; its error is expected

			torn := tornPages(t, img)
			if len(torn) > 1 || (tc.torn && len(torn) != 1) {
				t.Fatalf("crash image holds %d pages failing their checksum, want the torn page: %v", len(torn), torn)
			}
			r := mustOpenPaged(t, img, pagedOpts(0))
			checkState(t, r, w.states[len(w.states)-1])
			if out := r.PagedRecovery(); out == nil || out.Stats.Images == 0 {
				t.Fatalf("recovery installed no full-page image: %+v", out)
			}
			closePaged(t, r)
			if n := tornPages(t, img); len(n) != 0 {
				t.Fatalf("pages still failing their checksum after recovery and close: %v", n)
			}
		})
	}
}

// tornPages returns "file:page" of every page of dir's data files that is not
// all zero and fails its checksum.
func tornPages(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	ents, err := os.ReadDir(filepath.Join(dir, pagefile.PagesDir))
	if err != nil {
		t.Fatal(err)
	}
	var page [pagefile.PageSize]byte
	for _, e := range ents {
		k, ok := fileKindOf(e.Name())
		if !ok {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, pagefile.PagesDir, e.Name())) //nolint:gosec // G304: path under t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		seed := pagefile.SeedOf(binary.LittleEndian.Uint64(b[48:])) // the store id of page 0
		for no := 0; (no+1)*pagefile.PageSize <= len(b); no++ {
			copy(page[:], b[no*pagefile.PageSize:])
			if _, err := pagefile.VerifyCRC(&page, uint64(no), k, seed); err != nil {
				out = append(out, fmt.Sprintf("%s:%d", e.Name(), no))
			}
		}
	}
	return out
}

// fileKindOf maps a data-file name to its kind.
func fileKindOf(name string) (pagefile.FileKind, bool) {
	for _, k := range pagefile.FileKinds() {
		if k.String() == name {
			return k, true
		}
	}
	return 0, false
}

// TestPagedRecovery_ChecksumFailureFailsStop corrupts a page the open must
// read and that no full-page image in the WAL tail covers: the open fails
// with the typed corruption error and does not serve the store.
func TestPagedRecovery_ChecksumFailureFailsStop(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), 7)
	w.run(t, 6)
	closePaged(t, o)
	for _, k := range []pagefile.FileKind{pagefile.FileKindNodes, pagefile.FileKindIndex} {
		t.Run(k.String(), func(t *testing.T) {
			dir := filepath.Join(root, "corrupt-"+k.String())
			copyDir(t, live, dir)
			flipFileByte(t, filepath.Join(dir, pagefile.PagesDir, k.String()), pagefile.MetaPageNo*pagefile.PageSize+pagefile.PageSize/2)
			_, err := openPagedStore(t.Context(), dir, pagedOpts(0))
			if err == nil {
				t.Fatal("a store with a corrupt meta page opened")
			}
			if !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("open error %v does not wrap pagefile.ErrCorrupt", err)
			}
		})
	}
}

// TestPagedRecovery_OpenReadsFewPages measures the pages the open of a
// crashed store reads (D29: under 1 % of the store's pages): a store of
// several thousand pages with a short WAL tail.
func TestPagedRecovery_OpenReadsFewPages(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	buildLargeStore(t, live)
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), 8)
	w.run(t, 8)
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	closePaged(t, o)

	total := dataPages(t, img)
	if total < 3000 {
		t.Fatalf("the store has %d pages, want at least 3 000: the limit would leave no room for the background workers", total)
	}
	r := mustOpenPaged(t, img, pagedOpts(0))
	read := r.Paged().Components().Pager.Stats().PagesRead
	t.Logf("open read %d of %d pages (%.3f %%); recovery %+v", read, total, 100*float64(read)/float64(total), r.PagedRecovery().Stats)
	if read*100 >= total {
		t.Fatalf("open read %d pages of %d: not under 1 %%", read, total)
	}
	closePaged(t, r)
}

// buildLargeStore builds, with the bulk builder, a paged store of about
// 3 000 pages (each node carries a 2 KiB string property; the files grow by
// whole extents, so some of the pages are not used yet). The open reads 15 pages
// and purge, which starts before it returns, may already have read one more
// (rmp #3960): both stay far under 1 %.
func buildLargeStore(t *testing.T, dir string) {
	t.Helper()
	const nodes = 12000
	codec := txn.NewStringCodec()
	long := bytes.Repeat([]byte("p"), 2048)
	in := &bulk.Input{Nodes: func(yield func(*bulk.Node, error) bool) {
		var n bulk.Node
		var key []byte
		for i := range nodes {
			var err error
			key, err = codec.Encode(key[:0], fmt.Sprintf("bulk%06d", i))
			if err != nil {
				yield(nil, err)
				return
			}
			n = bulk.Node{Key: key, Labels: []string{"Bulk"}, Props: []bulk.Property{
				{Key: "v", Value: lpg.Int64Value(int64(i))},
				{Key: "s", Value: lpg.StringValue(string(long))},
			}}
			if !yield(&n, nil) {
				return
			}
		}
	}}
	if _, err := bulk.Build(t.Context(), dir, in, bulk.BuildOptions{Codecs: pagefile.CodecNames{Key: "gograph/string-u32"}}); err != nil {
		t.Fatalf("bulk build: %v", err)
	}
}

// TestPagedRecovery_RedoOverWrittenPages runs the workload in a page cache of
// the minimum size, so eviction writes pages back between the redo position
// and the crash, and cuts the image at or above the highest page LSN on disk.
// Each cut is recovered twice in a minimum cache whose data writes fail —
// at once, then after four page writes: a crash during redo or during the
// write-back of the redone pages (a checkpoint follows an open that
// completed), after eviction wrote some of them — and then recovered to the
// end: every recovery
// converges to the cut's committed state. (Redo installs every page's first
// image after the redo position without reading the disk copy, so the
// page-LSN guard skips nothing here: Stats.Skipped is 0.)
func TestPagedRecovery_RedoOverWrittenPages(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(paged.MinPageCacheBytes))
	w := newWorkload(o.Paged(), 9)
	// 800 transactions outgrow the 64-frame cache: packed chains (task 3524)
	// keep the workload's long strings in shared dynamic pages, where 250
	// transactions no longer evicted (91 evictions at 800, 25 at 500).
	w.run(t, 800)
	ev := o.Paged().Components().Evictor.Stats()
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	closePaged(t, o)

	recs := scanWAL(t, img)
	ctl, _, err := wal.ReadControl(filepath.Join(img, paged.WALFileName))
	if err != nil {
		t.Fatal(err)
	}
	floor := redoFloor(t, img, recs)
	t.Logf("evictor %+v; redo position %d, highest page LSN on disk %d, log end %d", ev, ctl.CheckpointRedoPos, maxDiskLSN(t, img), recs[len(recs)-1].end)
	if maxDiskLSN(t, img) <= ctl.CheckpointRedoPos {
		t.Fatal("no page was written back after the redo position: the test does not reach a crash after write-back")
	}
	for i, c := range sortedCuts(recs, floor, 3) {
		want := w.states[committedAt(recs, w.byTS, c)]
		t.Run(fmt.Sprintf("cut=%d", c), func(t *testing.T) {
			dir := filepath.Join(root, fmt.Sprintf("cut%d", i))
			copyDir(t, img, dir)
			cutWAL(t, dir, recs, c)
			// Crash during write-back of redone pages: data writes fail after
			// k page writes. Whether the open itself writes a page back
			// depends on background eviction (task 3480 FINDING 5314), so an
			// open that completes is followed by a checkpoint, which must
			// write back every page redo dirtied: the failure is then
			// deterministic for k = 0, and the store is abandoned as after a
			// crash.
			for _, k := range []int{0, 4} {
				fsys := testfs.NewFS(testfs.FSOptions{})
				fsys.Arm(testfs.Rule{Ops: testfs.Ops(testfs.OpWrite), Path: testfs.PathBase("*.bin"), Err: testfs.ErrInjected, Skip: k})
				popts := pagedOpts(paged.MinPageCacheBytes)
				popts.FS = testfs.NewPageFS(fsys)
				o, err := openPagedStore(t.Context(), dir, popts)
				if err == nil {
					err = o.Paged().Components().Checkpoint.RunOnce(t.Context())
					// The store's writes fail: its close error is expected.
					_ = o.CloseCtx(context.Background())
				}
				_ = fsys.Close()
				if k == 0 && err == nil {
					t.Fatalf("k=0: recovery and a checkpoint completed although every data write failed")
				}
				if err != nil && len(fsys.Injected()) == 0 {
					t.Fatalf("k=%d: the open or its checkpoint failed without an injected write: %v", k, err)
				}
			}
			r := mustOpenPaged(t, dir, pagedOpts(paged.MinPageCacheBytes))
			checkState(t, r, want)
			closePaged(t, r)
		})
	}
}

// TestPagedRecovery_InvalidOpsFailStop rewrites, in a crash image, the first
// op code of an op block of a WRITE record in the middle of the tail and
// re-seals its frame (valid CRC): the record is corrupt, not torn. Recovery
// fails stop with the typed corruption error, after redo has dirtied the
// pages of the records before it, and the refused open leaves every file of
// the store unchanged (no page written back, no WAL change).
func TestPagedRecovery_InvalidOpsFailStop(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	w := newWorkload(o.Paged(), 10)
	w.run(t, 16)
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	closePaged(t, o)

	recs := scanWAL(t, img)
	floor := redoFloor(t, img, recs)
	var targets []walRec
	for _, r := range recs {
		if r.typ == wal.RecWrite && r.pos >= floor {
			targets = append(targets, r)
		}
	}
	if len(targets) < 3 {
		t.Fatalf("only %d WRITE records after the redo floor", len(targets))
	}
	target := targets[len(targets)/2]
	resealFrame(t, img, target.pos, func(payload []byte) {
		rv, err := wal.DecodeRecord(payload)
		if err != nil {
			t.Fatal(err)
		}
		bc := rv.Blocks()
		for b, ok := bc.Next(); ok; b, ok = bc.Next() {
			if b.Flags&wal.BlockOps != 0 && len(b.Ops) > 0 {
				b.Ops[0] = 0xFF // aliases payload; no op has code 0xFF
				if wal.ValidateOps(b.Ops, 0) == nil {
					t.Fatal("the rewritten op stream still validates")
				}
				return
			}
		}
		t.Fatal("the WRITE record carries no op block")
	})
	before := snapshotFiles(t, img)
	_, err := openPagedStore(t.Context(), img, pagedOpts(0))
	if err == nil {
		t.Fatal("a store whose WAL holds a corrupt op stream opened")
	}
	if !errors.Is(err, recovery.ErrPagedCorrupt) || !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("open error %v does not wrap recovery.ErrPagedCorrupt and pagefile.ErrCorrupt", err)
	}
	if after := snapshotFiles(t, img); !maps2Equal(before, after) {
		t.Fatal("the refused open changed the store directory")
	}
}

// resealFrame rewrites the payload of the WAL frame at logical position pos
// of dir with edit and recomputes the frame's two checksums (storage format §14.1).
func resealFrame(t *testing.T, dir string, pos uint64, edit func(payload []byte)) {
	t.Helper()
	segs := segmentsOf(t, dir)
	sg := segs[segmentAt(t, segs, pos)]
	f, err := os.OpenFile(sg.path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	off := int64(segHeaderBytes + pos - sg.first)
	var hdr [wal.PagedHeaderSize]byte
	if _, err := f.ReadAt(hdr[:], off); err != nil {
		t.Fatal(err)
	}
	n := binary.LittleEndian.Uint32(hdr[8:12])
	payload := make([]byte, n)
	if _, err := f.ReadAt(payload, off+wal.PagedHeaderSize); err != nil {
		t.Fatal(err)
	}
	edit(payload[:n:n])
	castagnoli := crc32.MakeTable(crc32.Castagnoli)
	binary.LittleEndian.PutUint32(hdr[40:44], crc32.Checksum(payload, castagnoli))
	binary.LittleEndian.PutUint32(hdr[44:48], crc32.Checksum(hdr[:44], castagnoli))
	if _, err := f.WriteAt(payload, off+wal.PagedHeaderSize); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(hdr[:], off); err != nil {
		t.Fatal(err)
	}
}
