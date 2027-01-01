package checkpoint_test

// Tests of the fuzzy checkpointer of the paged engine (sprint 382 task 3499;
// implementation task 3446, options task 3449; storage format §14.6, §15.2,
// §15.3, §15.8; sprint decisions D24, D27, DECISION 553). Every test drives a
// real paged store (paged_harness_test.go) whose data files live on the RAM
// drive the test command selects.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// waitFor polls cond every millisecond until it holds or d elapses.
func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", d, what)
		}
		time.Sleep(time.Millisecond)
	}
}

// openTx begins an explicit transaction and writes one node, so that it holds
// a txid with a TX_BEGIN and a WRITE in the log; the caller ends it.
func openTx(t *testing.T, g *testGraph) *paged.Tx[string, struct{}] {
	t.Helper()
	ctx := context.Background()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.CreateNode(ctx, []string{"Open"}, nil); err != nil {
		t.Fatalf("create node: %v", err)
	}
	if tx.TxID() == 0 {
		t.Fatal("a transaction that wrote holds no txid")
	}
	return tx
}

// TestPagedStepOrder proves the order of one fuzzy checkpoint (format §15.3):
// the redo point P0 is published as the FPI horizon before the first page
// write-back; every data file is fsynced after the last write-back and before
// the control file names P0 (MarkCheckpoint); the txid high-water and the ATT
// are captured after P0 was read — a transaction that begins while the data
// files are being synced (after P0, before the capture) is in both.
func TestPagedStepOrder(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	committed := openTx(t, s.g)
	committedID := committed.TxID()
	ts, err := committed.CommitTS(ctx)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	commitNodes(t, s.g, 40, 2000)
	before := readControl(t, s.walPath())

	type writeEv struct {
		seq     int64
		horizon int64
		path    string
		off     int64
	}
	type syncEv struct {
		seq      int64
		ctlRedo  uint64
		ctlMoved bool
	}
	var (
		mu       sync.Mutex
		seq      int64
		writes   []writeEv
		syncs    []syncEv
		inFlight *paged.Tx[string, struct{}]
	)
	s.fs.set(&ioHooks{
		onWrite: func(path string, off int64) {
			mu.Lock()
			seq++
			writes = append(writes, writeEv{seq: seq, horizon: s.c.WAL.FPIHorizon(), path: path, off: off})
			mu.Unlock()
		},
		onSync: func(string) error {
			ctl := readControl(t, s.walPath())
			mu.Lock()
			seq++
			syncs = append(syncs, syncEv{seq: seq, ctlRedo: ctl.CheckpointRedoPos, ctlMoved: ctl != before})
			first := inFlight == nil
			mu.Unlock()
			if first {
				// A transaction minted after P0 and before the capture.
				tx := openTx(t, s.g)
				mu.Lock()
				inFlight = tx
				mu.Unlock()
			}
			return nil
		},
	})
	defer func() {
		// Every path ends the transaction: Close waits for open writers.
		mu.Lock()
		tx := inFlight
		mu.Unlock()
		if tx != nil {
			if err := tx.Rollback(ctx); err != nil {
				t.Errorf("rollback: %v", err)
			}
		}
	}()
	if err := s.c.Checkpoint.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	s.fs.set(nil)

	st := s.c.Checkpoint.Stats()
	p0 := st.RedoLSN
	if p0 <= before.CheckpointRedoPos {
		t.Fatalf("redo LSN %d did not advance past %d", p0, before.CheckpointRedoPos)
	}
	if len(writes) == 0 || uint64(len(writes)) != st.LastPagesFlushed {
		t.Fatalf("observed %d page writes, Stats.LastPagesFlushed %d (want equal, > 0)", len(writes), st.LastPagesFlushed)
	}
	for i, w := range writes {
		if uint64(w.horizon) != p0 {
			t.Fatalf("write %d ran with FPI horizon %d, want P0 %d: the redo point was not published before the write-back", i, w.horizon, p0)
		}
	}
	if len(syncs) == 0 {
		t.Fatal("no data file was fsynced")
	}
	for i, sy := range syncs {
		if sy.seq < writes[len(writes)-1].seq {
			t.Fatalf("fsync %d preceded the last write-back", i)
		}
		if sy.ctlMoved || sy.ctlRedo == p0 {
			t.Fatalf("fsync %d ran after the control file moved (redo %d): MarkCheckpoint preceded syncFile", i, sy.ctlRedo)
		}
	}
	if after := readControl(t, s.walPath()); after.CheckpointRedoPos != p0 {
		t.Fatalf("control redo %d after the checkpoint, want P0 %d", after.CheckpointRedoPos, p0)
	}

	_, ckpts := readLog(t, s.walPath())
	rec := ckpts[len(ckpts)-1]
	if rec.redo != p0 || rec.pos < p0 {
		t.Fatalf("CHECKPOINT at %d has redo %d, want P0 %d below it", rec.pos, rec.redo, p0)
	}
	for i, cp := range rec.capture {
		if cp < p0 || cp > rec.pos {
			t.Fatalf("shard %d capture position %d outside [P0 %d, record %d]", i, cp, p0, rec.pos)
		}
	}
	if rec.maxCommitTS < ts {
		t.Fatalf("MaxCommitTS %d below a commit ts %d allocated before P0", rec.maxCommitTS, ts)
	}
	late := inFlight.TxID()
	for _, id := range []uint64{committedID, late} {
		if hw := rec.hw[mvcc.TxIDStream(id)]; hw < mvcc.TxIDSeq(id) {
			t.Fatalf("high-water %d of stream %d misses txid %#x (seq %d): captured before the txid was minted", hw, mvcc.TxIDStream(id), id, mvcc.TxIDSeq(id))
		}
	}
	i := slices.IndexFunc(rec.att, func(e wal.ATTEntry) bool { return e.TxID == late })
	if i < 0 {
		t.Fatalf("ATT %v misses txid %#x that began after P0 and before the capture", rec.att, late)
	}
	if e := rec.att[i]; e.State != wal.ATTActive || int(e.Shard) != mvcc.TxIDStream(late)%s.c.ATT.Shards() || e.LastUndoPtr == 0 {
		t.Fatalf("ATT entry %+v: want ACTIVE in shard %d with an undo chain head", e, mvcc.TxIDStream(late)%s.c.ATT.Shards())
	}
	// No change from before P0 is in memory only. A page that changed again while it was
	// written stays dirty with its old recLSN (pagecache.FrameTable.CleanIfUnchanged): then
	// the checkpoint must have written it, after P0 was published (checked above).
	for f, recLSN := range s.c.Frames.DirtyFrames() {
		b := s.c.Frames.Binding(f)
		written := slices.ContainsFunc(writes, func(w writeEv) bool {
			return filepath.Base(w.path) == pagefile.FileKind(b.File()).String() && w.off == int64(b.Page())*pagefile.PageSize
		})
		if recLSN < p0 && !written {
			t.Fatalf("frame %d still dirty with recLSN %d below P0 %d, and the checkpoint did not write its page", f, recLSN, p0)
		}
	}
}

// TestPagedCommitDuringBlockedFlush proves that the checkpoint takes no commit
// lock: with its write-back blocked inside a page write, a transaction begins,
// writes and commits durably under a deadline.
func TestPagedCommitDuringBlockedFlush(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	commitNodes(t, s.g, 40, 2000)

	blocked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.fs.set(&ioHooks{onWrite: func(string, int64) {
		once.Do(func() {
			close(blocked)
			<-release
		})
	}})
	done := make(chan error, 1)
	go func() { done <- s.c.Checkpoint.RunOnce(ctx) }()
	select {
	case <-blocked:
	case err := <-done:
		t.Fatalf("checkpoint finished (%v) without writing a page", err)
	case <-time.After(10 * time.Second):
		t.Fatal("checkpoint never reached its first write-back")
	}

	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := s.g.UpdateTS(cctx, func(tx *paged.Tx[string, struct{}]) error {
		_, err := tx.CreateNode(cctx, []string{"During"}, []paged.Property{{Key: "k", Value: lpg.Int64Value(1)}})
		return err
	})
	close(release)
	if err != nil {
		t.Fatalf("commit during a blocked checkpoint flush: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if n, err := s.g.Order(ctx); err != nil || n != 41 {
		t.Fatalf("Order = %d, %v; want 41", n, err)
	}
}

// errAbort makes a writer's transaction roll back.
var errAbort = errors.New("test: abort")

// TestPagedRecordModel checks the contents of every CHECKPOINT record written
// while writers commit and roll back concurrently against a model derived
// from the log itself (format §14.6, §15.3, §15.7 step 3):
//   - redoLSN = P0 lies below the record and below every shard's capture
//     position, which lies at or below the record;
//   - the high-water of every stream covers every txid with a record below P0;
//   - MaxCommitTS covers every COMMIT below P0;
//   - per shard, the ATT lists exactly the transactions with a record below
//     the shard's capture position, the UNDO_PAGE_INIT that may precede its
//     TX_BEGIN excepted, and no COMMIT or END below it — ABORTING
//     with an undo-next when a CLR precedes the capture — each with its
//     TXHDR and undo chain head.
func TestPagedRecordModel(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	const writers, checkpoints = 4, 4
	var (
		stop atomic.Bool
		wg   sync.WaitGroup
		errs = make(chan error, writers)
	)
	// Every path stops the writers: Close waits for open writers.
	defer func() {
		stop.Store(true)
		wg.Wait()
	}()
	for w := range writers {
		wg.Go(func() {
			for i := 0; !stop.Load(); i++ {
				err := s.g.Update(ctx, func(tx *paged.Tx[string, struct{}]) error {
					for range 2 {
						if _, err := tx.CreateNode(ctx, []string{"W"}, []paged.Property{{Key: "w", Value: lpg.Int64Value(int64(w))}}); err != nil {
							return err
						}
					}
					if i%3 == 2 {
						return errAbort
					}
					return nil
				})
				if err != nil && !errors.Is(err, errAbort) {
					errs <- fmt.Errorf("writer %d: %w", w, err)
					return
				}
			}
		})
	}
	for range checkpoints {
		// One transaction held open across the checkpoint, so that every
		// record has an ATT entry whatever the writers' timing.
		held := openTx(t, s.g)
		time.Sleep(5 * time.Millisecond)
		err := s.c.Checkpoint.RunOnce(ctx)
		if rerr := held.Rollback(ctx); rerr != nil {
			t.Fatalf("rollback: %v", rerr)
		}
		if err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
	}
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	recs, ckpts := readLog(t, s.walPath())
	shards := s.c.ATT.Shards()
	checked := 0
	for _, c := range ckpts {
		if len(c.capture) == 0 {
			continue // the store creation's checkpoint carries no ATT shards
		}
		checked++
		if len(c.capture) != shards {
			t.Fatalf("CHECKPOINT at %d: %d capture positions, want %d", c.pos, len(c.capture), shards)
		}
		if c.redo >= c.pos {
			t.Fatalf("CHECKPOINT at %d: redo %d not below the record", c.pos, c.redo)
		}
		type txState struct {
			seen, clr, ended bool
		}
		for sh, cp := range c.capture {
			if cp < c.redo || cp > c.pos {
				t.Fatalf("CHECKPOINT at %d: shard %d capture %d outside [%d, %d]", c.pos, sh, cp, c.redo, c.pos)
			}
		}
		model := map[uint64]*txState{}
		for _, r := range recs {
			if r.pos >= c.pos {
				break
			}
			if r.txid == 0 || r.typ == wal.RecPurge || r.typ == wal.RecCheckpoint {
				continue
			}
			stream := mvcc.TxIDStream(r.txid)
			if r.pos < c.redo {
				if hw := c.hw[stream]; hw < mvcc.TxIDSeq(r.txid) {
					t.Fatalf("CHECKPOINT at %d: high-water %d of stream %d misses txid %#x logged at %d below P0 %d", c.pos, hw, stream, r.txid, r.pos, c.redo)
				}
				if r.typ == wal.RecCommit {
					v, err := wal.DecodeCommitMain(r.main)
					if err != nil {
						t.Fatalf("decode COMMIT at %d: %v", r.pos, err)
					}
					if v.CommitTS() > c.maxCommitTS {
						t.Fatalf("CHECKPOINT at %d: MaxCommitTS %d below commit ts %d at %d", c.pos, c.maxCommitTS, v.CommitTS(), r.pos)
					}
				}
			}
			if !begunBelow(r, c.capture[stream%shards]) {
				continue
			}
			st := model[r.txid]
			if st == nil {
				st = &txState{}
				model[r.txid] = st
			}
			st.seen = true
			switch r.typ {
			case wal.RecCLR:
				st.clr = true
			case wal.RecCommit, wal.RecEnd:
				st.ended = true
			}
		}
		got := map[uint64]wal.ATTEntry{}
		for _, e := range c.att {
			if int(e.Shard) != mvcc.TxIDStream(e.TxID)%shards {
				t.Fatalf("CHECKPOINT at %d: entry %#x in shard %d, want %d", c.pos, e.TxID, e.Shard, mvcc.TxIDStream(e.TxID)%shards)
			}
			got[e.TxID] = e
		}
		for id, st := range model {
			e, in := got[id]
			if live := st.seen && !st.ended; live != in {
				t.Fatalf("CHECKPOINT at %d: txid %#x in ATT = %v, model live = %v (seen %v, ended %v)", c.pos, id, in, live, st.seen, st.ended)
			}
			if !in {
				continue
			}
			// A rollback marks its entry ABORTING with no undo-next
			// before its first CLR (store/undo setAborting); recovery
			// then undoes from the newest record, as for ACTIVE.
			switch {
			case st.clr && (e.State != wal.ATTAborting || e.UndoNxtPtr == 0):
				t.Fatalf("CHECKPOINT at %d: entry %+v after a CLR, want ABORTING with an undo-next", c.pos, e)
			case !st.clr && e.State == wal.ATTAborting && e.UndoNxtPtr != 0:
				t.Fatalf("CHECKPOINT at %d: entry %+v has an undo-next but no CLR precedes the capture", c.pos, e)
			case e.TxHdrPtr == 0 || e.LastUndoPtr == 0:
				t.Fatalf("CHECKPOINT at %d: entry %+v without its TXHDR or undo chain head", c.pos, e)
			}
		}
		for id := range got {
			if model[id] == nil {
				t.Fatalf("CHECKPOINT at %d: ATT lists %#x, which logged nothing below its capture position", c.pos, id)
			}
		}
		if len(got) == 0 {
			t.Fatalf("CHECKPOINT at %d: empty ATT although a transaction was held open across it", c.pos)
		}
	}
	if checked != checkpoints {
		t.Fatalf("checked %d paged CHECKPOINT records, want %d", checked, checkpoints)
	}
}

// begunBelow reports whether r is a record of a transaction that has begun below the capture
// position. An UNDO_PAGE_INIT is none: it can come before the TX_BEGIN, with which the entry
// comes (graph/lpg/paged TestCheckpointBeforeTxBegin), and in a transaction that has begun
// other records come before it.
func begunBelow(r logRecord, capture uint64) bool {
	return r.pos < capture && r.typ != wal.RecUndoPageInit
}

// TestPagedTriggers proves each trigger of the checkpointer: the WAL-size
// trigger, the age trigger, an idle log that never triggers by age, the
// explicit Trigger, and the final checkpoint of Close.
func TestPagedTriggers(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		cfg  checkpoint.PagedConfig
		run  func(t *testing.T, s *store, cp *checkpoint.Paged)
	}{
		{"wal bytes", checkpoint.PagedConfig{WALBytes: 64 << 10, Interval: 2 * time.Millisecond}, func(t *testing.T, s *store, cp *checkpoint.Paged) {
			time.Sleep(20 * time.Millisecond)
			if n := cp.Stats().Checkpoints; n != 0 {
				t.Fatalf("%d checkpoints before the WAL grew by WALBytes", n)
			}
			commitNodes(t, s.g, 40, 2000)
			waitFor(t, 10*time.Second, "the WAL-size trigger", func() bool { return cp.Stats().Checkpoints > 0 })
		}},
		{"wal bytes with the default age", checkpoint.PagedConfig{WALBytes: 64 << 10, MaxAge: 5 * time.Minute}, func(t *testing.T, s *store, cp *checkpoint.Paged) {
			// No Interval: the poll derived from MaxAge alone was MaxAge/4
			// = 75 s, so the size trigger waited that long whatever the log
			// grew (task 3484 FINDING 5349). It must fire within the size
			// poll interval of the log crossing WALBytes.
			commitNodes(t, s.g, 40, 2000)
			waitFor(t, 5*time.Second, "the WAL-size trigger at the default age", func() bool { return cp.Stats().Checkpoints > 0 })
		}},
		{"max age", checkpoint.PagedConfig{MaxAge: 30 * time.Millisecond}, func(t *testing.T, s *store, cp *checkpoint.Paged) {
			commitNodes(t, s.g, 2, 10)
			waitFor(t, 10*time.Second, "the age trigger", func() bool { return cp.Stats().Checkpoints > 0 })
		}},
		{"idle log never triggers by age", checkpoint.PagedConfig{MaxAge: 5 * time.Millisecond}, func(t *testing.T, s *store, cp *checkpoint.Paged) {
			commitNodes(t, s.g, 2, 10)
			waitFor(t, 10*time.Second, "the age trigger", func() bool { return cp.Stats().Checkpoints > 0 })
			// Let the background services settle; then nothing is appended.
			waitFor(t, 10*time.Second, "an idle log", func() bool {
				// Nothing is logged for a while, and no checkpoint runs: one takes longer than that while
				// it syncs, and shows neither in the count nor in the log.
				pos := s.c.WAL.InsertPos()
				time.Sleep(40 * time.Millisecond)
				return s.c.WAL.InsertPos() == pos && cp.Settled()
			})
			n := cp.Stats().Checkpoints
			time.Sleep(50 * time.Millisecond) // ten MaxAge periods
			if got := cp.Stats().Checkpoints; got != n {
				t.Fatalf("idle log checkpointed %d more times by age", got-n)
			}
		}},
		{"idle log never triggers by size", checkpoint.PagedConfig{WALBytes: 1, Interval: time.Millisecond}, func(t *testing.T, s *store, cp *checkpoint.Paged) {
			// WALBytes below one checkpoint's own log volume: before the fix
			// each CHECKPOINT record re-armed the size trigger, so an idle
			// store checkpointed back to back forever (task 3499 NOTE 5112).
			commitNodes(t, s.g, 2, 10)
			waitFor(t, 10*time.Second, "the WAL-size trigger", func() bool { return cp.Stats().Checkpoints > 0 })
			waitFor(t, 5*time.Second, "an idle log", func() bool {
				pos := s.c.WAL.InsertPos()
				time.Sleep(20 * time.Millisecond)
				return s.c.WAL.InsertPos() == pos && cp.Settled()
			})
			n := cp.Stats().Checkpoints
			time.Sleep(30 * time.Millisecond) // thirty polls
			if got := cp.Stats().Checkpoints; got != n {
				t.Fatalf("idle log checkpointed %d more times by size", got-n)
			}
			commitNodes(t, s.g, 1, 1)
			waitFor(t, 10*time.Second, "the WAL-size trigger after new growth", func() bool { return cp.Stats().Checkpoints > n })
		}},
		{"explicit trigger", checkpoint.PagedConfig{}, func(t *testing.T, s *store, cp *checkpoint.Paged) {
			commitNodes(t, s.g, 2, 10)
			if err := cp.Trigger(); err != nil {
				t.Fatalf("Trigger: %v", err)
			}
			if err := cp.TriggerCtx(ctx); err != nil {
				t.Fatalf("TriggerCtx: %v", err)
			}
			if n := cp.Stats().Checkpoints; n != 2 {
				t.Fatalf("%d checkpoints after two triggers, want 2", n)
			}
		}},
		{"close runs the final checkpoint", checkpoint.PagedConfig{}, func(t *testing.T, s *store, cp *checkpoint.Paged) {
			commitNodes(t, s.g, 2, 10)
			if err := cp.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if n := cp.Stats().Checkpoints; n != 1 {
				t.Fatalf("%d checkpoints after Close, want 1", n)
			}
			if got := readControl(t, s.walPath()).CheckpointRedoPos; got != cp.Stats().RedoLSN {
				t.Fatalf("control redo %d, want the final checkpoint's %d", got, cp.Stats().RedoLSN)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			cfg := tc.cfg
			cp := ownCheckpointer(t, s, &cfg)
			if err := cp.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			tc.run(t, s, cp)
			if st := cp.Stats(); st.Failures != 0 {
				t.Fatalf("Stats %+v: unexpected failure", st)
			}
		})
	}
}

// pagedRate is the write-back rate limit of the rate tests: 160 pages per
// second, so that a paced flush of ~60 pages takes ~0.4 s, 400 times the
// pacing slack of 1 ms.
const pagedRate = 160 * pagefile.PageSize

// TestPagedRateLimit proves the rate limit (D27, DECISION 553): a background
// checkpoint — started by the trigger loop on its own — writes back at most
// RateBytesPerSec (+10 %), measured from the page writes themselves, while
// the checkpoints somebody waits for (RunOnce, TriggerCtx, Close) are never
// paced. The background case is also the quiet-WAL half of D619 (task 3525):
// nothing is appended during its flush, so even the smallest size trigger
// (WALBytes 1) keeps the configured rate.
func TestPagedRateLimit(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		paced bool
		cfg   checkpoint.PagedConfig
		run   func(t *testing.T, cp *checkpoint.Paged)
	}{
		{"background", true, checkpoint.PagedConfig{WALBytes: 1, Interval: time.Millisecond}, func(t *testing.T, cp *checkpoint.Paged) {
			if err := cp.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			waitFor(t, 30*time.Second, "a background checkpoint", func() bool { return cp.Stats().Checkpoints > 0 })
			cp.Stop()
		}},
		{"RunOnce", false, checkpoint.PagedConfig{}, func(t *testing.T, cp *checkpoint.Paged) {
			if err := cp.RunOnce(ctx); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
		}},
		{"TriggerCtx", false, checkpoint.PagedConfig{}, func(t *testing.T, cp *checkpoint.Paged) {
			if err := cp.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := cp.TriggerCtx(ctx); err != nil {
				t.Fatalf("TriggerCtx: %v", err)
			}
		}},
		{"Close", false, checkpoint.PagedConfig{}, func(t *testing.T, cp *checkpoint.Paged) {
			if err := cp.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := cp.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			// Values over half a page cannot share a page (format 1.1 packs
			// smaller ones together), so each node dirties its own page and
			// the checkpoint writes back at least the 32 pages measured below.
			commitNodes(t, s.g, 50, 9000)
			// Purge comes some time after a commit, and its record during the flush would end the
			// pacing (D619): a quiet WAL needs it to be over.
			s.c.Purger.Drain(ctx)
			s.c.Purger.Close()
			var (
				mu     sync.Mutex
				stamps []time.Time
				synced bool
			)
			s.fs.set(&ioHooks{
				onWrite: func(string, int64) {
					mu.Lock()
					if !synced {
						stamps = append(stamps, time.Now())
					}
					mu.Unlock()
				},
				onSync: func(string) error {
					mu.Lock()
					synced = true // the first checkpoint's flush is over
					mu.Unlock()
					return nil
				},
			})
			cfg := tc.cfg
			limit := int64(pagedRate)
			if !tc.paced {
				limit /= 20 // seconds if paced: a busy host does not look like pacing (rmp #3939)
			}
			cfg.RateBytesPerSec = limit
			cp := ownCheckpointer(t, s, &cfg)
			tc.run(t, cp)
			s.fs.set(nil)

			mu.Lock()
			defer mu.Unlock()
			n := len(stamps)
			if n < 32 {
				t.Fatalf("only %d pages written back; the measurement needs at least 32", n)
			}
			window := stamps[n-1].Sub(stamps[0])
			paced := time.Duration(float64(n-1) * pagefile.PageSize / float64(limit) * float64(time.Second))
			if !tc.paced {
				if window > paced/4 {
					t.Fatalf("%d write-backs took %v; an unthrottled checkpoint was paced (schedule %v)", n, window, paced)
				}
				return
			}
			rate := float64(n-1) * pagefile.PageSize / window.Seconds()
			t.Logf("%d write-backs in %v: %.0f B/s, limit %d B/s", n, window, rate, pagedRate)
			if rate > 1.1*pagedRate {
				t.Fatalf("background write-back at %.0f B/s exceeds the limit %d B/s by more than 10%%", rate, pagedRate)
			}
		})
	}
}

// TestPagedPacingYieldsToWALGrowth is the regression test of task 3525 (sprint
// decision D619): under a WAL that grows faster than a paced flush, background
// checkpoints stop sleeping once they fall behind their WAL schedule, so the
// WAL retained past the redo point stays within twice the size trigger plus
// twice what one unpaced checkpoint lets it grow, measured first under the same
// load with RunOnce (three times: a later one can be slower), plus one commit (the size trigger fires between commits,
// so it overshoots by up to one). With
// fixed-rate pacing — 20 pages per second over ~100 dirty pages, several
// seconds per checkpoint — a writer committing all the while retained many
// times the trigger. The quiet-WAL half of D619 (the rate still holds when
// nothing is appended during the flush) is TestPagedRateLimit/background.
func TestPagedPacingYieldsToWALGrowth(t *testing.T) {
	ctx := context.Background()
	const walBytes = 512 << 10
	s := newStore(t)
	commitNodes(t, s.g, 300, 3000) // pages for the checkpoints to flush
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{
		WALBytes: walBytes, Interval: time.Millisecond, RateBytesPerSec: 20 * pagefile.PageSize,
	})

	stop := make(chan struct{})
	done := make(chan struct{})
	var commits, maxCommit atomic.Int64
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			before := s.c.WAL.InsertPos()
			commitNodes(t, s.g, 5, 3000)
			if d := s.c.WAL.InsertPos() - before; d > maxCommit.Load() {
				maxCommit.Store(d)
			}
			commits.Add(1)
		}
	}()
	// The WAL growth during one unpaced checkpoint under this load.
	var unpaced int64
	for range 3 {
		before := s.c.WAL.InsertPos()
		if err := cp.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		unpaced = max(unpaced, s.c.WAL.InsertPos()-before)
	}
	if err := cp.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	n0 := cp.Stats().Checkpoints
	// The peak is sampled once the first checkpoint has retired the WAL of
	// the setup commit, which predates the trigger loop.
	var peak uint64
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && cp.Stats().Checkpoints < n0+5 {
		if st := cp.Stats(); st.Checkpoints > n0 {
			peak = max(peak, st.RedoDistance)
		}
		time.Sleep(time.Millisecond)
	}
	close(stop)
	<-done
	cp.Stop()
	st := cp.Stats()
	t.Logf("%d background checkpoints, %d commits, peak retained WAL %d bytes (trigger %d, unpaced checkpoint growth %d, largest commit %d)", st.Checkpoints-n0, commits.Load(), peak, walBytes, unpaced, maxCommit.Load())
	// Stop cancels the checkpoint in progress: at most that one failed.
	if st.Failures > 1 || st.Failures == 1 && !strings.Contains(st.LastError, "cancel") {
		t.Fatalf("Stats %+v: unexpected failure", st)
	}
	if st.Checkpoints-n0 < 3 {
		t.Fatalf("only %d background checkpoints completed in 6 s under a fast WAL", st.Checkpoints-n0)
	}
	if limit := uint64(2*walBytes + 2*unpaced + maxCommit.Load()); peak > limit {
		t.Fatalf("peak retained WAL %d bytes exceeds %d (2× the %d-byte trigger + 2× the growth of an unpaced checkpoint, %d + one commit's %d)", peak, limit, walBytes, unpaced, maxCommit.Load())
	}
}

// TestPagedCloseCancelsPacedCheckpoint proves the Close order (format §15.8):
// Close stops the trigger loop — cancelling a paced background checkpoint in
// its flush instead of waiting out its schedule — then runs the final
// checkpoint unthrottled; afterwards Start, Trigger, TriggerCtx and Close
// return ErrPagedClosed.
func TestPagedCloseCancelsPacedCheckpoint(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	commitNodes(t, s.g, 50, 2000)
	var writes atomic.Int64
	s.fs.set(&ioHooks{onWrite: func(string, int64) { writes.Add(1) }})
	// 20 pages per second: the paced flush would last ~3 s.
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{WALBytes: 1, Interval: time.Millisecond, RateBytesPerSec: 20 * pagefile.PageSize})
	if err := cp.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, 10*time.Second, "the paced flush", func() bool { return writes.Load() >= 3 })
	start := time.Now()
	if err := cp.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("Close took %v: it waited out the paced background checkpoint", d)
	}
	st := cp.Stats()
	if st.Checkpoints != 1 || st.Failures != 1 || st.LastError != "" {
		t.Fatalf("Stats %+v: want the cancelled background checkpoint failed and the final one completed", st)
	}
	if got := readControl(t, s.walPath()).CheckpointRedoPos; got != st.RedoLSN {
		t.Fatalf("control redo %d, want the final checkpoint's %d", got, st.RedoLSN)
	}
	for name, err := range map[string]error{
		"Start":      cp.Start(ctx),
		"Trigger":    cp.Trigger(),
		"TriggerCtx": cp.TriggerCtx(ctx),
		"Close":      cp.Close(ctx),
	} {
		if !errors.Is(err, checkpoint.ErrPagedClosed) {
			t.Errorf("%s after Close = %v, want ErrPagedClosed", name, err)
		}
	}
}

// TestPagedLifecycle proves Stop's idempotence and the trigger errors of a
// checkpointer whose loop is not running.
func TestPagedLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{})
	cp.Stop() // never started
	if err := cp.Trigger(); !errors.Is(err, checkpoint.ErrCheckpointerStopped) {
		t.Fatalf("Trigger before Start = %v, want ErrCheckpointerStopped", err)
	}
	if err := cp.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := cp.Start(ctx); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	cp.Stop()
	cp.Stop()
	if err := cp.TriggerCtx(ctx); !errors.Is(err, checkpoint.ErrCheckpointerStopped) {
		t.Fatalf("TriggerCtx after Stop = %v, want ErrCheckpointerStopped", err)
	}
	// Restartable after Stop.
	if err := cp.Start(ctx); err != nil {
		t.Fatalf("Start after Stop: %v", err)
	}
	if err := cp.Trigger(); err != nil {
		t.Fatalf("Trigger after restart: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := cp.TriggerCtx(cctx); !errors.Is(err, context.Canceled) && err != nil {
		t.Fatalf("TriggerCtx with a cancelled context = %v", err)
	}
	cp.Stop()
}

// TestPagedSyncFailureIsFailStop proves that a failed data-file fsync is
// fail-stop: the checkpoint returns the error, appends no CHECKPOINT record,
// leaves the control file (redo point and oldest retained position) and the
// segments untouched, and a later checkpoint fails again instead of retrying
// the fsync.
func TestPagedSyncFailureIsFailStop(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		cp   func(t *testing.T, s *store) *checkpoint.Paged
	}{
		// The store's checkpointer folds counts through the page cache,
		// which the failed fsync poisoned.
		{"store checkpointer", func(_ *testing.T, s *store) *checkpoint.Paged { return s.c.Checkpoint }},
		// Without a count fold nothing after the fsync touches the page
		// cache: only the checkpointer's own check stops it.
		{"no count fold", func(t *testing.T, s *store) *checkpoint.Paged {
			return ownCheckpointer(t, s, &checkpoint.PagedConfig{})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			commitNodes(t, s.g, 20, 2000)
			cp := tc.cp(t, s)
			before := readControl(t, s.walPath())
			_, ckBefore := readLog(t, s.walPath())

			errFsync := errors.New("injected fsync failure")
			var syncs atomic.Int64
			s.fs.set(&ioHooks{onSync: func(string) error {
				syncs.Add(1)
				return errFsync
			}})
			for i := range 2 {
				err := cp.RunOnce(ctx)
				if err == nil {
					t.Fatalf("checkpoint %d succeeded over a failing fsync", i)
				}
				if !errors.Is(err, errFsync) {
					t.Fatalf("checkpoint %d error %v does not wrap the fsync error", i, err)
				}
			}
			if n := syncs.Load(); n != 1 {
				t.Fatalf("%d fsync attempts, want 1: a failed fsync was retried", n)
			}
			st := cp.Stats()
			if st.Failures != 2 || st.Checkpoints != 0 || st.LastError == "" || st.WALReclaimedBytes != 0 {
				t.Fatalf("Stats %+v: want 2 failures, no checkpoint, no reclaimed bytes", st)
			}
			if after := readControl(t, s.walPath()); after != before {
				t.Fatalf("control file changed by a failed checkpoint: %+v -> %+v", before, after)
			}
			if _, ck := readLog(t, s.walPath()); len(ck) != len(ckBefore) {
				t.Fatalf("%d CHECKPOINT records after the failure, want %d", len(ck), len(ckBefore))
			}
			s.close(t, true)
		})
	}
}

// foldRecorder is a CountFolder that records its calls.
type foldRecorder struct {
	t      *testing.T
	s      *store
	events *eventLog
	err    error
	upTo   []uint64
	posAt  []int64
}

func (f *foldRecorder) FoldCounts(_ context.Context, upTo uint64) error {
	f.events.add("fold")
	f.upTo = append(f.upTo, upTo)
	f.posAt = append(f.posAt, f.s.c.WAL.InsertPos())
	return f.err
}

// TestPagedCountFold proves the count-fold hook (D24, format §15.3 step 3):
// it runs after every data file was fsynced and before the CHECKPOINT record
// is appended, with upTo covering every commit made before the checkpoint;
// its error fails the checkpoint before any record or mark.
func TestPagedCountFold(t *testing.T) {
	ctx := context.Background()
	t.Run("ordered and covering", func(t *testing.T) {
		s := newStore(t)
		ts := commitNodes(t, s.g, 10, 2000)
		ev := &eventLog{}
		rec := &foldRecorder{t: t, s: s, events: ev}
		s.fs.set(&ioHooks{onSync: func(string) error { ev.add("sync"); return nil }})
		cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{Counts: rec})
		if err := cp.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		s.fs.set(nil)
		got := ev.list()
		if len(got) < 2 || got[len(got)-1] != "fold" || slices.Index(got, "fold") != len(got)-1 {
			t.Fatalf("events %v: want every data-file fsync before one fold", got)
		}
		if rec.upTo[0] < ts {
			t.Fatalf("fold upTo %d below the commit ts %d of a commit before the checkpoint", rec.upTo[0], ts)
		}
		_, ck := readLog(t, s.walPath())
		if last := ck[len(ck)-1]; uint64(rec.posAt[0]) > last.pos || last.redo != cp.Stats().RedoLSN {
			t.Fatalf("fold at log position %d, CHECKPOINT at %d: the record preceded the fold", rec.posAt[0], last.pos)
		}
	})
	t.Run("error fails the checkpoint", func(t *testing.T) {
		s := newStore(t)
		commitNodes(t, s.g, 10, 2000)
		before := readControl(t, s.walPath())
		_, ckBefore := readLog(t, s.walPath())
		errFold := errors.New("injected fold failure")
		cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{Counts: &foldRecorder{t: t, s: s, events: &eventLog{}, err: errFold}})
		if err := cp.RunOnce(ctx); !errors.Is(err, errFold) {
			t.Fatalf("RunOnce = %v, want the fold error", err)
		}
		if after := readControl(t, s.walPath()); after != before {
			t.Fatalf("control file changed by a failed fold: %+v -> %+v", before, after)
		}
		if _, ck := readLog(t, s.walPath()); len(ck) != len(ckBefore) {
			t.Fatalf("%d CHECKPOINT records after the failed fold, want %d", len(ck), len(ckBefore))
		}
	})
}

// TestPagedStats proves the counters: pages and bytes flushed per checkpoint
// and in total, the redo point, the redo distance (WAL written past the redo
// point) and the duration.
func TestPagedStats(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	var writes atomic.Uint64
	s.fs.set(&ioHooks{onWrite: func(string, int64) { writes.Add(1) }})
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{})
	var total uint64
	for i := range 2 {
		commitNodes(t, s.g, 20, 2000)
		w0 := writes.Load()
		if err := cp.RunOnce(ctx); err != nil {
			t.Fatalf("RunOnce %d: %v", i, err)
		}
		st := cp.Stats()
		flushed := writes.Load() - w0
		total += flushed
		if st.LastPagesFlushed != flushed || st.PagesFlushed != total || st.BytesFlushed != total*pagefile.PageSize {
			t.Fatalf("checkpoint %d: Stats %+v, observed %d write-backs (%d in total)", i, st, flushed, total)
		}
		if st.Checkpoints != uint64(i+1) || st.Failures != 0 || st.LastDurationNS == 0 {
			t.Fatalf("checkpoint %d: Stats %+v", i, st)
		}
		if got := readControl(t, s.walPath()).CheckpointRedoPos; got != st.RedoLSN {
			t.Fatalf("Stats.RedoLSN %d, control redo %d", st.RedoLSN, got)
		}
	}
	s.fs.set(nil)
	commitNodes(t, s.g, 5, 100)
	st := cp.Stats()
	if want := uint64(s.c.WAL.InsertPos()) - st.RedoLSN; st.RedoDistance > want || st.RedoDistance == 0 {
		t.Fatalf("RedoDistance %d, want (0, %d]", st.RedoDistance, want)
	}
}

// TestNewPagedConfig proves the validation of NewPaged.
func TestNewPagedConfig(t *testing.T) {
	s := newStore(t)
	legacy, err := wal.OpenWithOptions(t.TempDir()+"/legacy", wal.Options{})
	if err != nil {
		t.Fatalf("open legacy WAL: %v", err)
	}
	t.Cleanup(func() {
		if err := legacy.Close(); err != nil {
			t.Errorf("close legacy WAL: %v", err)
		}
	})
	full := func() checkpoint.PagedConfig {
		return checkpoint.PagedConfig{
			WAL: s.c.WAL, Pager: s.c.Pager, Frames: s.c.Frames,
			Status: s.c.Status, Clock: s.c.Clock, ATT: s.c.ATT,
		}
	}
	cases := []struct {
		name string
		mut  func(c *checkpoint.PagedConfig)
		ok   bool
	}{
		{"complete", func(*checkpoint.PagedConfig) {}, true},
		{"no WAL", func(c *checkpoint.PagedConfig) { c.WAL = nil }, false},
		{"no Pager", func(c *checkpoint.PagedConfig) { c.Pager = nil }, false},
		{"no Frames", func(c *checkpoint.PagedConfig) { c.Frames = nil }, false},
		{"no Status", func(c *checkpoint.PagedConfig) { c.Status = nil }, false},
		{"no Clock", func(c *checkpoint.PagedConfig) { c.Clock = nil }, false},
		{"no ATT", func(c *checkpoint.PagedConfig) { c.ATT = nil }, false},
		{"legacy WAL", func(c *checkpoint.PagedConfig) { c.WAL = legacy }, false},
		{"negative MaxAge", func(c *checkpoint.PagedConfig) { c.MaxAge = -1 }, false},
		{"negative WALBytes", func(c *checkpoint.PagedConfig) { c.WALBytes = -1 }, false},
		{"negative Interval", func(c *checkpoint.PagedConfig) { c.Interval = -1 }, false},
		{"negative rate", func(c *checkpoint.PagedConfig) { c.RateBytesPerSec = -1 }, false},
		{"invalid file kind", func(c *checkpoint.PagedConfig) { c.Files = []pagefile.FileKind{200} }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := full()
			tc.mut(&cfg)
			_, err := checkpoint.NewPaged(&cfg)
			if tc.ok != (err == nil) || (err != nil && !errors.Is(err, checkpoint.ErrPagedConfig)) {
				t.Fatalf("NewPaged = %v, want ok=%v or ErrPagedConfig", err, tc.ok)
			}
		})
	}
	if _, err := checkpoint.NewPaged(nil); !errors.Is(err, checkpoint.ErrPagedConfig) {
		t.Fatalf("NewPaged(nil) = %v, want ErrPagedConfig", err)
	}
}

// readyClock is the real clock whose tickers are always ready: their channel
// is closed, so every receive succeeds at once.
type readyClock struct{ clock.Clock }

type readyTicker struct{ c chan time.Time }

func (t readyTicker) C() <-chan time.Time { return t.c }
func (readyTicker) Stop()                 {}

func (readyClock) NewTicker(time.Duration) clock.Ticker {
	c := make(chan time.Time)
	close(c)
	return readyTicker{c: c}
}

// TestPagedNoCheckpointAfterCancel is the regression test of a trigger-loop
// defect found by this task: select picks at random among ready cases, so a
// loop whose ctx was cancelled (Stop, Close) while a tick or a trigger was
// also ready started another checkpoint — raising the FPI horizon and
// counting a spurious failure, or completing after Stop. With a ticker that is
// always ready, a checkpoint in flight at the cancellation is completed and
// no other may begin: the FPI horizon stays at the in-flight one's P0. The
// old loop passed each round with probability 1/2; twenty rounds make it
// fail with probability 1 - 2^-20.
func TestPagedNoCheckpointAfterCancel(t *testing.T) {
	s := newStore(t)
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{WALBytes: 1, TimeSource: readyClock{clock.Real()}})
	for round := range 20 {
		// New log growth arms the size trigger for this round: the previous
		// round's CHECKPOINT record alone does not (idle log, decision 557).
		commitNodes(t, s.g, 1, 1)
		blocked, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		s.fs.set(&ioHooks{onSync: func(string) error {
			once.Do(func() {
				close(blocked)
				<-release
			})
			return nil
		}})
		ctx, cancel := context.WithCancel(context.Background())
		if err := cp.Start(ctx); err != nil {
			cancel()
			t.Fatalf("round %d: Start: %v", round, err)
		}
		<-blocked
		p0 := s.c.WAL.FPIHorizon()
		cancel()
		close(release)
		cp.Stop()
		if h := s.c.WAL.FPIHorizon(); h != p0 {
			t.Fatalf("round %d: FPI horizon %d after Stop, want the in-flight checkpoint's P0 %d: a checkpoint began after the cancellation", round, h, p0)
		}
	}
	s.fs.set(nil)
}
