package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Fuzzy checkpoint of the paged engine (sprint 382 task 3446, catalogue need
// N63; docs/storage-format-v1.md §14.6, §15.2, §15.3; spike 3390 C7, C13;
// FINDING 4271 on task 3394; sprint decisions D4a, D13a, D24, D27).
//
// The previous engine's snapshot checkpointer (deleted) captured the whole graph
// under commit serialisation, so its time, I/O and RAM grew with the graph and
// commits stalled during the capture. The paged engine keeps its data in page files, so a
// checkpoint only has to bound recovery: flush the pages dirtied before a redo
// point, record that point, and let the WAL below it go. [Paged] does that
// without ever taking a commit lock — commits run during every step; only the
// WAL append of the CHECKPOINT record is ordered with them, by the WAL itself.
//
// One checkpoint, in the order the format fixes (§15.3):
//
//  1. Redo point. [wal.Writer.BeginCheckpoint] reads P0, the WAL insert
//     position, under the reservation lock and sets the full-page-image
//     horizon to P0 before any page is written: every page changed after P0
//     is logged with an image on its first change (§15.2, D13a), so a page
//     torn by the flush below is repaired by redo from P0.
//  2. Flush. Every frame whose recLSN is below P0 is written back through
//     [pagecache.Pager.WriteBack] (WAL-before-data, §15.1), in file and page
//     order — rate-limited to [PagedConfig.RateBytesPerSec] (D27) when the
//     checkpoint is a background one (see below); then every
//     data file is fsynced ([pagecache.Pager.SyncFile]; F_FULLFSYNC on
//     Darwin). Each write-back copies the frame after P0 was read, so every
//     change logged before P0 is on disk once the fsyncs return, even for a
//     frame re-dirtied during its write (3390 C7): the redo LSN is P0, never
//     below it (FINDING 4271).
//  3. Count fold (D24). The commits appended before P0 have commit
//     timestamps at or below the clock's allocation counter read after P0;
//     once the visible frontier reaches it, every such commit is final and
//     [CountFolder.FoldCounts] folds their RAM deltas into the count store.
//  4. Record. The per-stream txid high-water ([mvcc.CommitStatus.HighWater])
//     and the active-transaction table ([ATT.Capture]) are captured — after
//     P0 was read, so a txid minted before the capture is covered by the
//     high-water and one minted after has its TX_BEGIN at or after P0 (3430
//     FINDING 4407). The CHECKPOINT record {redoLSN = P0, max commit ts,
//     high-waters, ATT} is appended and made durable ([wal.Writer.SyncGroup]).
//  5. Mark. [wal.Writer.MarkCheckpoint](P0) publishes the recovery start in
//     the WAL control file — only after the data-file fsyncs and the record are
//     durable — and [wal.Writer.ReclaimSegments] unlinks the segments below it.
//
// Only background checkpoints are rate-limited (sprint DECISION 553): those
// the trigger loop starts on its own because the WAL-size or age trigger
// fired. A checkpoint somebody waits for runs unthrottled: [Paged.Close]'s
// final one, [Paged.RunOnce] (the WAL's truncation hook, which a writer short
// of log space waits on, and explicit callers) and [Paged.TriggerCtx]. Pacing
// a background checkpoint spreads its write-back so it does not starve
// foreground page I/O; pacing a waited-for one would only lengthen the wait.
//
// The pacing is WAL-aware (sprint decision D619, task 3525): a background
// checkpoint sleeps only while it is ahead of schedule on both axes — the byte
// rate, and the WAL growth since P0 measured against [PagedConfig.WALBytes]
// (its write-back progress, written/targets, at least the fraction
// (insert position − P0)/WALBytes). This is the rule of PostgreSQL's
// IsCheckpointOnSchedule (src/backend/postmaster/checkpointer.c,
// REL_17_STABLE), which compares the checkpoint's progress with the WAL
// consumed since its start and with the time elapsed, and naps only when on
// schedule on both. A quiet WAL keeps DECISION 553's rate; a WAL growing
// faster than the paced flush drops the sleeps, so the checkpoint completes
// by the time the WAL has grown about one more WALBytes, and the retained WAL
// stays near twice the trigger plus what one unpaced flush lets it grow
// (task 3525 measured 2.7 GiB retained against a 256 MiB trigger under
// fixed-rate pacing). Each sleep is at most paceSlice, so a WAL that starts to
// grow mid-sleep is noticed within it.
//
// A crash at any point leaves either the previous checkpoint in force (the
// control file still names its redo point, whose segments are retained) or the
// new one complete. A checkpoint abandoned after step 1 leaves the FPI horizon
// raised, which costs only extra images until the next one. An fsync failure
// is fail-stop in the Pager and the WAL and is never retried
// (docs/isolation-design.md fsync policy).
//
// An in-memory graph deletes its data files at its Close, and its log keeps no record
// ([wal.Writer.KeepsRecords]): no open will ever recover from a checkpoint. A checkpoint of such a
// graph leaves step 2 out, so it writes no page (rmp #4239). It runs for step 3, which bounds the
// memory of the count deltas. The page cache does not need it: its evictor writes back the dirty
// pages it takes, in the background, to keep its reserve of free frames ([pagecache.Evictor]), and that is
// the only reason why a page of an in-memory graph is written.
//
// Crash-injection points ([crashpoint.Breakpoint]) follow the flush, the
// data-file sync, the durable record and the control-file mark.

// Metrics of the fuzzy checkpoint (task 3472, catalogue need N89), each emitted
// once per checkpoint by [Paged.RunOnce] and the trigger loop:
//
//   - store.checkpoint.paged (latency histogram): checkpoint duration;
//   - store.checkpoint.paged.errors (counter): failed checkpoints;
//   - store.checkpoint.paged.pages_flushed (counter): frames written back;
//   - store.checkpoint.paged.redo_distance_bytes (gauge): WAL bytes past the
//     redo point at completion, what recovery would replay.
const (
	metricPaged             = "store.checkpoint.paged"
	metricPagedErrors       = "store.checkpoint.paged.errors"
	metricPagedPagesFlushed = "store.checkpoint.paged.pages_flushed"
	metricPagedRedoDistance = "store.checkpoint.paged.redo_distance_bytes"
)

// Crashpoint names of the fuzzy checkpoint, one after each of the flush, sync,
// record and mark steps (task 3446; consumed by the crash-injection battery).
const (
	// CrashpointPagedFlushed fires after every frame below P0 was written
	// back, before any data file is fsynced.
	CrashpointPagedFlushed = "checkpoint.paged.flushed"
	// CrashpointPagedSynced fires after every data file was fsynced, before
	// the CHECKPOINT record is appended.
	CrashpointPagedSynced = "checkpoint.paged.synced"
	// CrashpointPagedRecorded fires after the CHECKPOINT record is durable,
	// before the control file names P0.
	CrashpointPagedRecorded = "checkpoint.paged.recorded"
	// CrashpointPagedMarked fires after the control file names P0, before the
	// segments below it are reclaimed.
	CrashpointPagedMarked = "checkpoint.paged.marked"
)

// Defaults of [PagedConfig].
const (
	// DefaultPagedInterval is the trigger poll interval when neither
	// [PagedConfig.Interval] nor [PagedConfig.MaxAge] sets one.
	DefaultPagedInterval = time.Second
	// minPagedInterval bounds the derived poll interval from below.
	minPagedInterval = time.Millisecond
	// sizePollInterval bounds the derived poll interval from above while the
	// size trigger is armed (WALBytes > 0): the trigger is a check of the
	// WAL insert position, so it must not wait for the age trigger's pace —
	// MaxAge/4 is 75 s at the default 5-minute MaxAge, long enough for the
	// log to grow GiBs past WALBytes (sprint 382 task 3484, FINDING 5349). At
	// this pace the log overshoots WALBytes by at most what it grows in
	// 100 ms; an idle poll is one atomic load.
	sizePollInterval = 100 * time.Millisecond
	// paceSlack is the lead over the rate limit tolerated before the flush
	// sleeps: shorter sleeps cost more in timer overhead than they smooth.
	paceSlack = time.Millisecond
	// paceSlice bounds one sleep of a paced flush, after which the WAL
	// schedule is re-checked (D619); PostgreSQL's checkpointer naps 100 ms
	// (CheckpointWriteDelay), a coarser bound than a fast WAL allows here.
	paceSlice = 10 * time.Millisecond
)

// ErrPagedConfig is wrapped by [NewPaged] for an invalid configuration.
var ErrPagedConfig = errors.New("checkpoint: invalid paged checkpointer configuration")

// ErrPagedClosed is returned by [Paged.Start], [Paged.Trigger] and
// [Paged.TriggerCtx] after [Paged.Close].
var ErrPagedClosed = fmt.Errorf("checkpoint: paged checkpointer closed: %w", pagefile.ErrStoreClosed)

// CountFolder folds the count store's RAM deltas into its on-disk entries
// (sprint 382 D24, storage format §12.7, §15.3 step 3). The durable count store
// (task 3442) implements it.
//
// Implementations are safe for concurrent use with commits.
type CountFolder interface {
	// FoldCounts folds every RAM delta whose commit timestamp is at or below
	// upTo — and no later one — into its counter, logging the change as
	// SYS COUNT_FOLD records and setting each entry's lastChangeTS to the
	// largest timestamp folded into it. Every commit with a timestamp at or
	// below upTo is final (committed or abandoned) when it is called. It
	// honours ctx while it waits for pages or WAL space.
	FoldCounts(ctx context.Context, upTo uint64) error
}

// PagedConfig configures [NewPaged]. It is a plain value read once by
// NewPaged, which does not retain it.
type PagedConfig struct {
	// WAL is the store's [wal.PagedVersion] writer. Required.
	WAL *wal.Writer
	// Pager writes frames back and fsyncs the data files. Required.
	Pager *pagecache.Pager
	// Frames is the frame metadata of Pager's arena (dirty table). Required.
	Frames *pagecache.FrameTable
	// Status supplies the per-stream txid high-water. Required.
	Status *mvcc.CommitStatus
	// Clock supplies the largest allocated commit timestamp and the visible
	// frontier the count fold waits for. Required.
	Clock *mvcc.Clock
	// ATT is the active-transaction table the writers maintain. Required.
	ATT *ATT
	// Counts folds the count deltas (step 3); nil skips the fold.
	Counts CountFolder
	// Files lists the data files fsynced by step 2; empty selects every
	// kind (nodes, rels, props, dense, index, undo).
	Files []pagefile.FileKind
	// Stamp records in page 0 of a data file that every change below redoPos is in it
	// (pagefile.DataFiles.WriteStamp). A store opened by graph/lpg/paged needs it; nil
	// writes no stamp.
	Stamp func(k pagefile.FileKind, seq, lineage, redoPos uint64) error
	// MaxAge triggers a checkpoint when this long has passed since the last
	// one and the WAL has grown since; 0 disables the age trigger.
	MaxAge time.Duration
	// WALBytes triggers a checkpoint once the WAL has grown by this many
	// bytes past the last redo point and something was appended after the
	// last CHECKPOINT record (that record alone never re-arms the trigger,
	// task 3499 NOTE 5112, sprint decision 557 option b); 0 disables the size
	// trigger.
	WALBytes int64
	// Interval is the trigger poll interval; 0 selects MaxAge/4 (at least
	// 1 ms) or [DefaultPagedInterval] when MaxAge is 0, and at most 100 ms
	// when WALBytes is set, so the size trigger fires promptly.
	Interval time.Duration
	// RateBytesPerSec bounds the page write-back rate of a background
	// checkpoint (D27, CheckpointRateBytesPerSec; sprint DECISION 553): one
	// the trigger loop starts on its own. Checkpoints run by Close, RunOnce
	// and TriggerCtx are never paced. 0 leaves it unbounded. With WALBytes
	// set, the limit holds only while the WAL grows slower than the
	// checkpoint's progress (D619, see the file comment).
	RateBytesPerSec int64
	// Label names the checkpointer's goroutine in pprof labels (for example
	// the store directory); empty selects "paged".
	Label string
	// Clock source of the trigger loop and the rate limiter; nil selects the
	// real clock.
	TimeSource clock.Clock
}

// PagedStats is a point-in-time copy of a [Paged] checkpointer's counters. It
// is a plain value, safe for concurrent reads.
type PagedStats struct {
	// LastError is the error of the most recent checkpoint, empty when it
	// succeeded.
	LastError string
	// Checkpoints counts completed checkpoints; Failures failed ones.
	Checkpoints, Failures uint64
	// PagesFlushed and BytesFlushed total the frames written back by
	// checkpoints; LastPagesFlushed is the count of the most recent one. They stay
	// 0 for an in-memory graph.
	PagesFlushed, BytesFlushed, LastPagesFlushed uint64
	// RedoLSN is the redo point of the last completed checkpoint.
	RedoLSN uint64
	// RedoDistance is the WAL written past RedoLSN: what recovery would
	// replay now.
	RedoDistance uint64
	// WALReclaimedBytes totals the log bytes reclaimed below redo points.
	WALReclaimedBytes uint64
	// LastDurationNS is the duration of the most recent checkpoint.
	LastDurationNS uint64
}

// flushTarget is one frame to write back, keyed by its binding at scan time.
type flushTarget struct {
	b pagecache.Binding
	f uint32
}

// Paged is the fuzzy checkpointer of the paged engine (see the file comment).
// Each checkpoint emits the store.checkpoint.paged latency, the
// store.checkpoint.paged.errors and store.checkpoint.paged.pages_flushed
// counters, and the store.checkpoint.paged.redo_distance_bytes gauge.
//
// Paged is safe for concurrent use: [Paged.Start], [Paged.Stop],
// [Paged.Close], [Paged.Trigger], [Paged.TriggerCtx], [Paged.RunOnce] and
// [Paged.Stats] may be called from any goroutine. Checkpoints never overlap:
// they run one at a time, on the background goroutine or on the caller of
// RunOnce and Close.
type Paged struct {
	wlog   *wal.Writer
	pager  *pagecache.Pager
	frames *pagecache.FrameTable
	status *mvcc.CommitStatus
	mclock *mvcc.Clock
	att    *ATT
	counts CountFolder
	files  []pagefile.FileKind
	stamp  func(k pagefile.FileKind, seq, lineage, redoPos uint64) error

	maxAge   time.Duration
	walBytes int64
	interval time.Duration
	rate     int64
	label    string
	clk      clock.Clock

	// runSlot serialises checkpoints: who has put a value into it owns the reusable
	// buffers below. waiting counts those who want it; a paced checkpoint stops pacing
	// for them.
	runSlot chan struct{}
	waiting atomic.Int32
	targets []flushTarget
	hw      []uint64
	attBuf  []wal.ATTEntry
	posBuf  []uint64
	mainBuf []byte
	recBuf  []byte

	// lifecycle
	lifeMu    sync.Mutex
	started   bool
	closed    bool
	cancel    context.CancelFunc
	doneCh    chan struct{}
	triggerCh chan chan error

	// counters
	lastRedo   atomic.Int64
	lastRecEnd atomic.Int64
	// settled is the end of the CHECKPOINT record of the last checkpoint, of an earlier process too, when
	// that is complete and no other was begun after it; else -1. See [Paged.idle].
	settled      atomic.Int64
	lastAt       atomic.Int64 // unix nanoseconds of the last completed checkpoint
	checkpoints  atomic.Uint64
	failures     atomic.Uint64
	pagesFlushed atomic.Uint64
	bytesFlushed atomic.Uint64
	lastPages    atomic.Uint64
	reclaimed    atomic.Uint64
	lastDuration atomic.Uint64
	lastErr      atomic.Pointer[string]
	failing      atomic.Pointer[error] // the last checkpoint's error, unless its context ended
}

// NewPaged returns a fuzzy checkpointer over cfg; call [Paged.Start] to run
// its trigger loop. It returns an error wrapping [ErrPagedConfig] when a
// required dependency is missing, the WAL is not a [wal.PagedVersion] writer,
// a duration, size or rate is negative, or a file kind is invalid.
func NewPaged(cfg *PagedConfig) (*Paged, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil configuration", ErrPagedConfig)
	case cfg.WAL == nil || cfg.Pager == nil || cfg.Frames == nil || cfg.Status == nil || cfg.Clock == nil || cfg.ATT == nil:
		return nil, fmt.Errorf("%w: WAL, Pager, Frames, Status, Clock and ATT are required", ErrPagedConfig)
	case cfg.WAL.FrameVersion() != wal.PagedVersion:
		return nil, fmt.Errorf("%w: WAL frame version %d, want %d", ErrPagedConfig, cfg.WAL.FrameVersion(), wal.PagedVersion)
	case cfg.MaxAge < 0 || cfg.WALBytes < 0 || cfg.Interval < 0 || cfg.RateBytesPerSec < 0:
		return nil, fmt.Errorf("%w: negative MaxAge, WALBytes, Interval or RateBytesPerSec", ErrPagedConfig)
	}
	files := slices.Clone(cfg.Files)
	if len(files) == 0 {
		files = []pagefile.FileKind{
			pagefile.FileKindNodes, pagefile.FileKindRels, pagefile.FileKindProps,
			pagefile.FileKindDense, pagefile.FileKindIndex, pagefile.FileKindUndo,
		}
	}
	for _, k := range files {
		if !k.Valid() {
			return nil, fmt.Errorf("%w: data file kind %d", ErrPagedConfig, k)
		}
	}
	interval := cfg.Interval
	if interval == 0 {
		interval = DefaultPagedInterval
		if cfg.MaxAge > 0 {
			interval = max(cfg.MaxAge/4, minPagedInterval)
		}
		if cfg.WALBytes > 0 {
			interval = min(interval, sizePollInterval)
		}
	}
	label := cfg.Label
	if label == "" {
		label = "paged"
	}
	clk := cfg.TimeSource
	if clk == nil {
		clk = clock.Real()
	}
	c := &Paged{
		wlog:      cfg.WAL,
		pager:     cfg.Pager,
		frames:    cfg.Frames,
		status:    cfg.Status,
		mclock:    cfg.Clock,
		att:       cfg.ATT,
		counts:    cfg.Counts,
		files:     files,
		stamp:     cfg.Stamp,
		runSlot:   make(chan struct{}, 1),
		maxAge:    cfg.MaxAge,
		walBytes:  cfg.WALBytes,
		interval:  interval,
		rate:      cfg.RateBytesPerSec,
		label:     label,
		clk:       clk,
		triggerCh: make(chan chan error, 4),
	}
	// Until the first checkpoint, the recovery start in force is the redo
	// position the control file held at open, which is the writer's horizon.
	c.lastRedo.Store(cfg.WAL.FPIHorizon())
	c.lastRecEnd.Store(-1)
	c.settled.Store(-1)
	if ctl := cfg.WAL.Control(); ctl.Flags&wal.ControlPrefixTruncated != 0 {
		c.settled.Store(int64(ctl.DurableFloor)) //nolint:gosec // G115: log positions are below 2^63
	}
	c.lastAt.Store(clk.Now().UnixNano())
	return c, nil
}

// Start launches the trigger loop on one goroutine labelled
// gograph=checkpoint-paged and store=<Label> (3390 C13). The goroutine stops
// on [Paged.Stop], [Paged.Close] or ctx's cancellation. Start returns
// [ErrPagedClosed] after Close and does nothing when already started.
func (c *Paged) Start(ctx context.Context) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.closed {
		return ErrPagedClosed
	}
	if c.started {
		return nil
	}
	lctx, cancel := context.WithCancel(ctx)
	c.started = true
	c.cancel = cancel
	c.doneCh = make(chan struct{})
	done := c.doneCh
	labels := pprof.Labels("gograph", "checkpoint-paged", "store", c.label)
	go pprof.Do(lctx, labels, func(ctx context.Context) {
		defer close(done)
		c.loopContained(ctx)
	})
	return nil
}

// errCheckpointPanic is the cause of the fail-stop a panic on the trigger
// loop raises ([Paged.loopContained]).
var errCheckpointPanic = errors.New("checkpoint: panic in the paged checkpointer")

// loopContained runs [Paged.loop] on the checkpointer's goroutine, which the
// library owns. A panic (a checkpoint calls the store's metrics backend) is
// recovered only to be reported, as CLAUDE.md allows (sprint 382 D653): it is
// logged and counted ([metrics.Contained], counter
// store.checkpoint.paged.panics), recorded as a failed checkpoint
// ([PagedStats] Failures, LastError), and the store fail-stops through its
// Pager — the interrupted checkpoint is abandoned, which is harmless (file
// comment), but no background checkpoint runs any more, so the WAL would grow
// without bound. The goroutine exits; pending and later triggers receive
// [ErrCheckpointerStopped]. The process does not crash. A runtime.Goexit is treated in the
// same way.
func (c *Paged) loopContained(ctx context.Context) {
	returned := false
	defer func() {
		if r := metrics.Ended(recover(), returned); r != nil {
			err := metrics.Contained(r, "store.checkpoint.paged.panics", errCheckpointPanic)
			c.failures.Add(1)
			msg := err.Error()
			c.lastErr.Store(&msg)
			_ = c.pager.Fail(err) // the store's fail-stop error is reported by every later Pager call
		}
	}()
	c.loop(ctx)
	returned = true
}

// Stop stops the trigger loop and waits for its goroutine to exit, cancelling
// a checkpoint in progress (an abandoned checkpoint is harmless, see the file
// comment). Pending triggers receive [ErrCheckpointerStopped]. Stop is
// idempotent; the loop can be started again unless [Paged.Close] was called.
func (c *Paged) Stop() {
	c.lifeMu.Lock()
	if !c.started {
		c.lifeMu.Unlock()
		return
	}
	cancel, done := c.cancel, c.doneCh
	c.started = false
	c.cancel, c.doneCh = nil, nil
	c.lifeMu.Unlock()
	cancel()
	<-done
}

// Close stops the trigger loop and runs the final checkpoint on the caller's
// goroutine, honouring ctx (storage format §15.8: after purge and rollback have
// stopped, before the writers, the evictor and the WAL are closed). It returns
// the final checkpoint's error. Later calls return [ErrPagedClosed].
//
// It runs no checkpoint when that could change nothing: the log ends with the record of the last
// complete checkpoint, and no page is dirty.
func (c *Paged) Close(ctx context.Context) error {
	c.lifeMu.Lock()
	if c.closed {
		c.lifeMu.Unlock()
		return ErrPagedClosed
	}
	c.closed = true
	c.lifeMu.Unlock()
	c.Stop()
	if err := c.enter(ctx); err != nil {
		return err
	}
	defer c.leave()
	if c.idle() {
		// What the hold of a backup had kept goes now, as after a checkpoint.
		n, err := c.wlog.ReclaimSegments()
		if n > 0 {
			c.reclaimed.Add(uint64(n))
		}
		if err != nil {
			return fmt.Errorf("checkpoint: reclaim segments: %w", err)
		}
		return nil
	}
	return c.runLocked(ctx, false)
}

// idle reports whether a checkpoint would find nothing to do. The caller holds runSlot.
//
// Every change that recovery needs is in the log before its page is unlatched, and a changed page is
// marked dirty before its record is appended. So when the log ends where the last checkpoint left it,
// nothing was logged since, whoever would have done it: a commit, a rollback, purge, or the open. The
// log from the redo point of that checkpoint stays, and holds what was logged while it ran. A page
// that is dirty all the same was changed by the redo of those records, or without a record (a stamp
// hint); it is written once, so that the next open does not redo it again.
//
// A store that has failed is not idle: the checkpoint reports the failure.
func (c *Paged) idle() bool {
	if c.settled.Load() != c.wlog.InsertPos() || c.pager.Err() != nil || c.wlog.Poisoned() != nil {
		return false
	}
	for range c.frames.DirtyFrames() {
		return false
	}
	return true
}

// Trigger requests a checkpoint from the trigger loop and waits for its
// result. It is [Paged.TriggerCtx] with [context.Background].
func (c *Paged) Trigger() error { return c.TriggerCtx(context.Background()) }

// TriggerCtx requests a checkpoint from the trigger loop and waits for its
// result, honouring ctx while it queues and while it waits. It returns
// [ErrPagedClosed] after Close and [ErrCheckpointerStopped] when the loop is
// not running or stops before answering.
func (c *Paged) TriggerCtx(ctx context.Context) error {
	c.lifeMu.Lock()
	if c.closed {
		c.lifeMu.Unlock()
		return ErrPagedClosed
	}
	done := c.doneCh
	c.lifeMu.Unlock()
	if done == nil {
		return ErrCheckpointerStopped
	}
	reply := make(chan error, 1)
	select {
	case c.triggerCh <- reply:
	case <-done:
		return ErrCheckpointerStopped
	case <-ctx.Done():
		return fmt.Errorf("checkpoint: trigger submit cancelled: %w", ctx.Err())
	}
	select {
	case err := <-reply:
		return err
	case <-done:
		// The loop answers every request it dequeues before it exits; a
		// request still queued at exit is answered here.
		select {
		case err := <-reply:
			return err
		default:
			return ErrCheckpointerStopped
		}
	case <-ctx.Done():
		return fmt.Errorf("checkpoint: trigger wait cancelled: %w", ctx.Err())
	}
}

// RunOnce runs one checkpoint on the calling goroutine and returns its error.
// It waits for a checkpoint already in progress (on the loop or another
// caller) to finish first. The checkpoint is not rate-limited: its caller
// waits for it (sprint DECISION 553). ctx bounds the flush and the
// count-fold wait; once the CHECKPOINT record is appended the checkpoint
// completes regardless of ctx.
func (c *Paged) RunOnce(ctx context.Context) error {
	return c.run(ctx, false)
}

// run runs one checkpoint in runSlot, for which it waits until ctx ends; paced selects the rate limit
// ([PagedConfig.RateBytesPerSec]), set only for background checkpoints.
func (c *Paged) run(ctx context.Context, paced bool) error {
	if err := c.enter(ctx); err != nil {
		return err
	}
	defer c.leave()
	return c.runLocked(ctx, paced)
}

// enter takes runSlot, for which it waits until ctx ends; leave gives it back.
func (c *Paged) enter(ctx context.Context) error {
	select {
	case c.runSlot <- struct{}{}: // free: a ctx that has ended is the checkpoint's concern
	default:
		c.waiting.Add(1)
		select {
		case c.runSlot <- struct{}{}:
			c.waiting.Add(-1)
		case <-ctx.Done():
			c.waiting.Add(-1)
			return fmt.Errorf("checkpoint: wait for the running checkpoint: %w", ctx.Err())
		}
	}
	return nil
}

func (c *Paged) leave() { <-c.runSlot }

// Stats returns the checkpointer's counters.
func (c *Paged) Stats() PagedStats {
	s := PagedStats{
		Checkpoints:       c.checkpoints.Load(),
		Failures:          c.failures.Load(),
		PagesFlushed:      c.pagesFlushed.Load(),
		BytesFlushed:      c.bytesFlushed.Load(),
		LastPagesFlushed:  c.lastPages.Load(),
		WALReclaimedBytes: c.reclaimed.Load(),
		LastDurationNS:    c.lastDuration.Load(),
	}
	redo := c.lastRedo.Load()
	s.RedoLSN = uint64(max(redo, 0))
	if d := c.wlog.InsertPos() - redo; d > 0 {
		s.RedoDistance = uint64(d)
	}
	if p := c.lastErr.Load(); p != nil {
		s.LastError = *p
	}
	return s
}

// Failing returns the error of the most recent checkpoint, or nil when it succeeded. A
// checkpoint whose context ended does not count.
func (c *Paged) Failing() error {
	if e := c.failing.Load(); e != nil {
		return *e
	}
	return nil
}

// maxFailurePause bounds the pause between a background checkpoint that failed and the next.
// Each one begins with a new redo point, after which the first change of every page is logged
// with its whole image. On a full disk, tried again at every poll, they made the log take the
// space that was left several times as fast, and a log that cannot grow stops the store (rmp #4056).
const maxFailurePause = 10 * time.Second

// loop is the trigger loop: explicit triggers, the WAL-size trigger and the
// age trigger, polled every interval. After a checkpoint of its own that failed it waits, from
// one interval doubled up to maxFailurePause.
func (c *Paged) loop(ctx context.Context) {
	defer func() {
		for {
			select {
			case reply := <-c.triggerCh:
				reply <- ErrCheckpointerStopped
			default:
				return
			}
		}
	}()
	ticker := c.clk.NewTicker(c.interval)
	defer ticker.Stop()
	var pause time.Duration // after failed checkpoints in a row
	var next time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case reply := <-c.triggerCh:
			// select picks at random among ready cases: once ctx is
			// cancelled (Stop, Close), a trigger or a tick that is also
			// ready must not start a checkpoint — it would raise the FPI
			// horizon and fail, or complete after Stop returned to its
			// caller's knowledge. The deferred drain answers the request.
			if ctx.Err() != nil {
				reply <- ErrCheckpointerStopped
				return
			}
			reply <- c.RunOnce(ctx)
		case <-ticker.C():
			if ctx.Err() != nil {
				return
			}
			if c.due() && !c.clk.Now().Before(next) {
				// A background checkpoint: the only one paced (DECISION
				// 553). The error is recorded in Stats (LastError,
				// Failures) and metrics; the loop has no caller to return
				// it to.
				if err := c.run(ctx, true); err != nil {
					pause = min(max(2*pause, c.interval), maxFailurePause)
					next = c.clk.Now().Add(pause)
				} else {
					pause = 0
				}
			}
		}
	}
}

// due reports whether a size or age trigger has fired. An idle log — nothing
// appended since the last CHECKPOINT record — triggers neither: the growth
// that ends at that record is the checkpoint's own (its record, its count
// fold) and would otherwise re-arm the size trigger forever when WALBytes is
// below one checkpoint's log volume.
func (c *Paged) due() bool {
	pos := c.wlog.InsertPos()
	if pos == c.lastRecEnd.Load() {
		return false
	}
	if c.walBytes > 0 && pos-c.lastRedo.Load() >= c.walBytes {
		return true
	}
	if c.maxAge <= 0 {
		return false
	}
	return c.clk.Now().UnixNano()-c.lastAt.Load() >= int64(c.maxAge)
}

// runLocked runs one checkpoint, paced when paced is set, and records its
// outcome. The caller holds runSlot.
func (c *Paged) runLocked(ctx context.Context, paced bool) error {
	defer metrics.Time(metricPaged).Stop()
	start := c.clk.Now()
	c.settled.Store(-1) // until this one is complete
	pages, err := c.checkpoint(ctx, paced)
	d := c.clk.Since(start)
	c.lastDuration.Store(uint64(max(d, 0)))
	c.lastPages.Store(pages)
	c.pagesFlushed.Add(pages)
	c.bytesFlushed.Add(pages * pagefile.PageSize)
	if pages > 0 {
		metrics.IncCounter(metricPagedPagesFlushed, pages)
	}
	if err != nil {
		c.failures.Add(1)
		msg := err.Error()
		c.lastErr.Store(&msg)
		if ctx.Err() == nil {
			c.failing.Store(&err)
		}
		metrics.IncCounter(metricPagedErrors, 1)
		return err
	}
	c.failing.Store(nil)
	c.settled.Store(c.lastRecEnd.Load())
	c.checkpoints.Add(1)
	c.lastErr.Store(nil)
	c.lastAt.Store(c.clk.Now().UnixNano())
	metrics.SetGaugeContext(ctx, metricPagedRedoDistance, float64(c.wlog.InsertPos()-c.lastRedo.Load()))
	return nil
}

// checkpoint performs steps 1–5 of the file comment, pacing the flush when
// paced is set, and returns the number of frames written back.
func (c *Paged) checkpoint(ctx context.Context, paced bool) (uint64, error) {
	// Step 1: redo point and FPI horizon, before any page is written.
	p0, err := c.wlog.BeginCheckpoint()
	if err != nil {
		return 0, fmt.Errorf("checkpoint: begin: %w", err)
	}

	// Step 2: flush every frame dirtied below P0, then fsync the data files.
	var pages uint64
	if c.wlog.KeepsRecords() { // else nobody will ever read the files (see the file comment)
		if pages, err = c.flush(ctx, uint64(p0), paced); err != nil { //nolint:gosec // G115: log positions are non-negative
			return pages, err
		}
		crashpoint.Breakpoint(CrashpointPagedFlushed)
		if err := SyncStamped(c.wlog, c.pager, c.files, c.stamp, p0); err != nil {
			return pages, err
		}
		crashpoint.Breakpoint(CrashpointPagedSynced)
	}

	// Step 3: fold the count deltas of every commit appended before P0.
	if c.counts != nil {
		upTo := c.mclock.Allocated()
		if err := c.mclock.AwaitVisible(ctx, upTo); err != nil {
			return pages, fmt.Errorf("checkpoint: count fold wait: %w", err)
		}
		if err := c.counts.FoldCounts(ctx, upTo); err != nil {
			return pages, fmt.Errorf("checkpoint: count fold: %w", err)
		}
	}

	// Step 4: capture high-waters and the ATT (after P0), append the record
	// and make it durable.
	recEnd, err := c.record(uint64(p0)) //nolint:gosec // G115: log positions are non-negative
	if err != nil {
		return pages, err
	}
	crashpoint.Breakpoint(CrashpointPagedRecorded)

	// Step 5: publish P0 as the recovery start, then reclaim below it.
	if err := c.wlog.MarkCheckpoint(p0, recEnd); err != nil {
		return pages, fmt.Errorf("checkpoint: mark: %w", err)
	}
	c.lastRedo.Store(p0)
	c.lastRecEnd.Store(recEnd)
	crashpoint.Breakpoint(CrashpointPagedMarked)
	n, err := c.wlog.ReclaimSegments()
	if n > 0 {
		c.reclaimed.Add(uint64(n))
	}
	if err != nil {
		return pages, fmt.Errorf("checkpoint: reclaim segments: %w", err)
	}
	return pages, nil
}

// SyncStamped ends step 2: it makes the log durable to p0, stamps each data file with the
// next checkpoint, whose redo point p0 is, and fsyncs the file. Every page dirtied below p0
// has been written back. stamp may be nil.
//
// The stamp says that the log was durable to p0, so it must be so first.
func SyncStamped(wlog *wal.Writer, pager *pagecache.Pager, files []pagefile.FileKind, stamp func(k pagefile.FileKind, seq, lineage, redoPos uint64) error, p0 int64) error {
	if stamp != nil {
		if err := wlog.SyncGroup(p0); err != nil {
			return fmt.Errorf("checkpoint: sync the log to the redo point: %w", err)
		}
	}
	seq, lineage := wlog.NextCheckpoint()
	for _, k := range files {
		if stamp != nil {
			if err := stamp(k, seq, lineage, uint64(p0)); err != nil { //nolint:gosec // G115: log positions are non-negative
				return fmt.Errorf("checkpoint: %w", err)
			}
		}
		if err := pager.SyncFile(k); err != nil {
			return fmt.Errorf("checkpoint: %w", err)
		}
	}
	return nil
}

// flush writes back every frame whose recLSN is below p0, in file and page
// order (sequential within each data file), pacing the writes to the rate
// limit when paced is set. It returns the number of write-backs issued.
func (c *Paged) flush(ctx context.Context, p0 uint64, paced bool) (uint64, error) {
	targets := c.targets[:0]
	for f, rec := range c.frames.DirtyFrames() {
		if rec < p0 {
			targets = append(targets, flushTarget{b: c.frames.Binding(f), f: f})
		}
	}
	slices.SortFunc(targets, func(x, y flushTarget) int {
		switch {
		case x.b < y.b:
			return -1
		case x.b > y.b:
			return 1
		}
		return 0
	})
	c.targets = targets

	var written uint64
	limited := paced && c.rate > 0
	start := c.clk.Now()
	for _, t := range targets {
		if err := ctx.Err(); err != nil { // a write-back that need not wait does not look at it
			return written, fmt.Errorf("checkpoint: flush cancelled: %w", err)
		}
		if err := c.pager.WriteBack(ctx, t.f); err != nil {
			return written, fmt.Errorf("checkpoint: write back frame %d: %w", t.f, err)
		}
		written++
		if limited {
			if err := c.pace(ctx, start, p0, written, uint64(len(targets))); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// pace sleeps off the lead of written write-backs, issued since start out of
// total, over the rate limit: the schedule allows written pages after
// written·PageSize/rate seconds. Leads shorter than paceSlack are not slept,
// and nothing is slept while the checkpoint is behind its WAL schedule
// (behindWAL, D619) or somebody waits for it to end: a backup, a trigger or Close. A lead is slept in slices of at most paceSlice, the WAL
// schedule re-checked before each.
func (c *Paged) pace(ctx context.Context, start time.Time, p0, written, total uint64) error {
	due := time.Duration(float64(written) * pagefile.PageSize / float64(c.rate) * float64(time.Second))
	for {
		if c.waiting.Load() > 0 || c.behindWAL(p0, written, total) {
			return nil
		}
		lead := due - c.clk.Since(start)
		if lead < paceSlack {
			return nil
		}
		t := c.clk.NewTimer(min(lead, paceSlice))
		select {
		case <-t.C():
			t.Stop()
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("checkpoint: flush cancelled: %w", ctx.Err())
		}
	}
}

// behindWAL reports whether the checkpoint that began at p0 has written back a
// smaller fraction of its total targets than the WAL has grown since p0 as a
// fraction of WALBytes — PostgreSQL's IsCheckpointOnSchedule WAL test
// (checkpointer.c, REL_17_STABLE). Without a size trigger there is no WAL
// schedule, and only the rate paces.
func (c *Paged) behindWAL(p0, written, total uint64) bool {
	if c.walBytes <= 0 || total == 0 {
		return false
	}
	grown := c.wlog.InsertPos() - int64(p0) //nolint:gosec // G115: log positions are non-negative
	if grown <= 0 {
		return false
	}
	return float64(grown)/float64(c.walBytes) > float64(written)/float64(total)
}

// record captures the high-waters and the ATT, appends the CHECKPOINT record
// with redo LSN p0 and makes it durable. It returns the record's LSN.
func (c *Paged) record(p0 uint64) (int64, error) {
	c.hw = c.status.HighWater(c.hw[:0])
	c.attBuf, c.posBuf = c.att.Capture(c.attBuf[:0], c.posBuf[:0], c.wlog.InsertPos)
	m := wal.CheckpointMain{
		StreamHighWater: c.hw,
		CapturePos:      c.posBuf,
		ATT:             c.attBuf,
		RedoLSN:         p0,
		// Read after the captures: at least every commit timestamp allocated
		// before P0 and before any captured state.
		MaxCommitTS: c.mclock.Allocated(),
	}
	// The record has no page, so the horizon does not matter to it. The log of an in-memory graph
	// does not ask for the bytes.
	lsn, err := c.wlog.AppendRecordFPIWith(nil, func(int64) ([]byte, error) {
		main, err := wal.AppendCheckpointMain(c.mainBuf[:0], &m)
		if err != nil {
			return nil, fmt.Errorf("encode record: %w", err)
		}
		c.mainBuf = main
		rec, err := wal.EncodeRecord(c.recBuf[:0], &wal.Record{Type: wal.RecCheckpoint, Main: main})
		if err != nil {
			return nil, fmt.Errorf("encode record: %w", err)
		}
		c.recBuf = rec
		return rec, nil
	})
	if err != nil {
		return 0, fmt.Errorf("checkpoint: append record: %w", err)
	}
	if err := c.wlog.SyncGroup(lsn); err != nil {
		return 0, fmt.Errorf("checkpoint: sync record: %w", err)
	}
	return lsn, nil
}

// ErrCheckpointerStopped is returned by Trigger and TriggerCtx when the
// checkpointer has stopped: its background loop has exited because Stop was
// called or because the context passed to Start was cancelled. It is a clean
// terminal signal, not a failure.
var ErrCheckpointerStopped = errors.New("checkpoint: checkpointer stopped")
