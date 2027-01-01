package wal

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// The insertion path of a [PagedVersion] writer (sprint 382 task 3411; spike
// 3390 C6, FINDING 4218; storage format §14.1, §15.1).
//
// Under WAL v5 a record is appended once per page change, inside the exclusive
// latch of the pages it changes. The current engine's append path — one mutex
// held across the bufio copy, its write(2) when the buffer fills, and the
// rollover fsync — would serialise every writer of the store on that mutex
// while it holds a page latch, and hold a hot page's latch across I/O. The
// paged writer therefore splits the append the way PostgreSQL REL_18_7 does
// (src/backend/access/transam/xlog.c: ReserveXLogInsertLocation :1110-1141,
// CopyXLogRecordToWAL, WaitXLogInsertionsToFinish, XLogWrite):
//
//   - Reservation. Under resMu, held for a constant number of instructions
//     with no syscall and no wait (but see the frames larger than half the
//     ring, below), a frame gets its log position, its
//     predecessor's position (so prevLen is fixed before the copy), its offset
//     in the in-memory WAL buffer, and — when the active segment has reached
//     its target size — the start of a new segment. The FPI horizon is
//     re-checked in the same critical section, which is what keeps
//     [Writer.AppendRecordFPI]'s decision atomic with [Writer.BeginCheckpoint].
//   - Copy. Outside every writer lock, each inserter CRCs its payload before
//     the reservation and copies header and payload into its reserved buffer
//     range after it, in parallel with every other inserter.
//   - Completion. An inserter counts itself in one of two epochs (striped
//     counters) at reservation and uncounts itself after the copy. A writer of
//     the log flips the epoch under resMu and waits for the old epoch to
//     drain: every frame reserved below the position it read is then fully
//     copied, so it writes only the completed prefix.
//   - Write, sync and rollover. Whoever needs the log to advance — a
//     [Writer.SyncGroup] caller, the page write-back gate
//     ([Writer.EnsureDurable]), or an inserter waiting for buffer space — takes
//     writeMu, writes the completed prefix, switches segments where the
//     reservations planned them (fsyncing the old segment first, so every
//     non-tail segment is durable before its successor receives a byte), and
//     fsyncs when durability was asked for. Inserters never take writeMu.
//   - Group commit. A syncer that finds writeMu taken parks in a wait list
//     with its target position instead of queueing on writeMu. Every release
//     of writeMu wakes exactly the parked syncers whose target is now durable,
//     plus one other as the next round's leader; a poisoned or closing writer
//     wakes them all. A durable syncer so never waits behind a later round's
//     fsync (task 3521; MariaDB group_commit_lock::release,
//     storage/innobase/log/log0sync.cc).
//   - Publication (rmp #4250). The leader of a round hands the commits that its fsync
//     covered, its own among them, to [GroupMember.PublishGroup] after it has released
//     writeMu, then wakes the followers, and last the next leader
//     ([pagedLog.endRound]). See docs/design-group-publication.md.
//   - Buffer space (credits). The WAL buffer is a fixed ring. A frame's ring
//     bytes are taken from the free pool before it is reserved, and returned
//     when the bytes are written, so the copy never waits. A page writer takes
//     credits with [Writer.AcquireCredits] before it latches anything (3390
//     C8); the plain append methods take them at the call. Pre-acquired
//     credits are capped at half the ring, so an append that holds a latch and
//     needs credits waits only for write progress — which depends on no latch
//     — never for a credit holder that may be waiting for that latch.
//   - Frames larger than half the ring bypass it: their appender takes
//     writeMu, reserves, writes the completed prefix and then its own frame
//     directly. Such frames (very large COMMIT or CHECKPOINT records) are rare;
//     their appender does I/O, and later appenders that run out of buffer
//     space wait for it. Before it reserves its position it allocates the disk
//     space of the frame ([pagedLog.makeRoom]), so a full disk refuses the
//     append with [ErrNoRoom] and leaves the log as it was.
//
// # A log that nobody reads (rmp #4188)
//
// The writer of an in-memory graph ([logDropper]) keeps no record. An append adds
// [droppedRecordBytes] to the insert position with one atomic addition, and returns the sum, which is
// durable at once: every record has a position of its own, above every position handed out before
// it, as the page LSNs, the recLSNs and the trigger of the checkpoint need, and nothing waits for
// a write. No lock is taken (rmp #4219): the position is all that appenders share. A structure
// modification of a B+tree takes an equal page LSN for an unchanged page (store/btree, lockAt), so
// two records must never get one position. [Writer.AppendRecordFPIWith] does not even call the
// function that builds the record, and [OpBuffer.ResetFor] makes the buffers of the callers check
// their ops without encoding them. There is no buffer, no write and no new segment, and a
// checkpoint publishes no control file.
//
// No goroutine is started: the log is written by the goroutines that need it
// written, exactly as before.

// WAL buffer sizes of a [PagedVersion] writer ([Options.BufferBytes]).
const (
	// DefaultBufferBytes is the WAL buffer of a paged writer when
	// [Options.BufferBytes] is 0: 16 MiB, PostgreSQL's wal_buffers ceiling.
	DefaultBufferBytes int64 = 16 << 20
	// MinBufferBytes is the smallest WAL buffer [Options] accepts. Half of it
	// exceeds a frame of [MaxSMORecordBytes], so every SMO record is copied
	// through the buffer.
	MinBufferBytes int64 = 4 << 20
	// MaxBufferBytes is the largest WAL buffer [Options] accepts.
	MaxBufferBytes int64 = 1 << 30
)

// droppedRecordBytes is the distance between the positions of two records that are not kept
// ([pagedLog.drop]): about the size of a record of a load, so that checkpoints, whose trigger
// is the growth of the log, come about as often as with a log. Those of such a log write no page; they
// fold the count deltas (store/checkpoint).
const droppedRecordBytes = 512

// epochStripes is the number of striped completion counters per epoch. Eight
// matches PostgreSQL's NUM_XLOGINSERT_LOCKS (xlog.c:151): the decrement after
// the copy is spread over eight cache lines.
const epochStripes = 8

// drainSpins is the number of scheduler yields a log writer makes while it
// waits for in-flight copies before it sleeps between checks; drainSleep is
// that sleep. A copy is a bounded memcpy with no wait, so the wait is short.
const (
	drainSpins = 64
	drainSleep = 20 * time.Microsecond
)

// ErrLSNBeyondLog is returned by [Writer.SyncGroup] on a paged writer and by
// [Writer.EnsureDurable] when the requested position lies beyond every frame
// reserved so far: no append produced it, so it is corruption or a caller bug.
var ErrLSNBeyondLog = errors.New("wal: position beyond the end of the log")

// ErrCreditsTooLarge is returned by [Writer.AcquireCredits] when the credits
// held would exceed half of the WAL buffer, the share pre-acquired credits are
// capped at.
var ErrCreditsTooLarge = errors.New("wal: credit request exceeds the pre-acquirable share of the WAL buffer")

// ErrNoRoom is returned by an append whose frame is larger than half of the WAL
// buffer when the disk has no space for it. It wraps the error of the file
// system (ENOSPC). Nothing is appended and the writer stays usable, whereas a
// smaller frame that meets a full disk poisons it.
var ErrNoRoom = errors.New("wal: no disk space for a frame larger than half of the WAL buffer")

// Credits is WAL buffer space taken ahead of a page latch (storage format §15.1,
// 3390 C8): [Writer.AcquireCredits] adds to it, the credited append methods
// ([Writer.AppendRecordFPIWith]) consume it, and [Writer.ReleaseCredits]
// returns what is left. An append whose frame fits in the remaining credits
// never waits.
//
// A Credits value belongs to one goroutine at a time; it is not safe for
// concurrent use. The zero value holds no credits.
type Credits struct {
	n int64
}

// Bytes returns the credits held, in bytes.
func (c *Credits) Bytes() int64 { return c.n }

// segBoundary is a segment start planned by a reservation: the position of its
// first frame and the position of the frame before it.
type segBoundary struct {
	pos          int64
	prevFramePos int64
}

// epochStripe is one padded completion counter.
type epochStripe struct {
	n atomic.Int64
	_ [56]byte
}

// pagedLog is the insertion state of a [PagedVersion] writer. Lock order:
// writeMu, then resMu, then credMu; segMu, ctlMu and spareMu of the Writer are
// taken under writeMu only. Inserters take resMu and credMu, never writeMu
// (except for a frame that bypasses the buffer). waitMu is a leaf: it is taken
// with no other lock held.
//
// Concurrency: safe for concurrent use under the locks above; the Writer
// methods that reach it state their own contracts.
type pagedLog struct {
	w *Writer

	// drop says that no record is kept ([logDropper]); set once. ring is nil then, every
	// position handed out is durable ([Writer.durableEnd]), and the insert position of the Writer
	// takes the place of resPos, which stays where the log was opened.
	drop bool

	// ring is the WAL buffer; ringCap its size; directOver the largest frame
	// copied through it (half the ring) and the cap of pre-acquired credits.
	ring       []byte
	ringCap    int64
	directOver int64

	// Reservation state, guarded by resMu.
	resMu        sync.Mutex
	resPos       int64 // start of the next frame
	resLast      int64 // start of the last reserved frame, -1 for none
	ringRes      int64 // ring cursor of the next buffered byte (monotonic)
	planSegBytes int64 // size the planned active segment has at resPos
	oneSegment   bool  // no new segment is planned meanwhile ([pagedLog.lockSegment])
	bounds       []segBoundary
	epoch        uint32
	rr           uint32
	closing      bool
	_            [64]byte

	counts [2][epochStripes]epochStripe

	// Credit pool, guarded by credMu: free bytes of the ring not yet promised.
	credMu sync.Mutex
	free   int64
	wake   chan struct{} // closed when credits return; nil without a waiter
	// held is the sum of pre-acquired credits not yet consumed; raised only
	// under credMu, lowered atomically by the consumer.
	held    atomic.Int64
	waiters atomic.Int32

	// Write state, guarded by writeMu, together with the Writer's f, segNo,
	// segStart and fileBase.
	writeMu     sync.Mutex
	written     int64  // log position written to the active segment
	ringWritten int64  // ring cursor of the next byte to write
	block       []byte // the block that joins two parts of a write (writePair)
	fill        logFill
	shut        bool

	// Group-commit wait list, guarded by waitMu: the syncTo callers parked
	// until a release of writeMu covers their target or elects them. Its
	// length is bounded by the number of goroutines inside syncTo.
	waitMu   sync.Mutex
	syncWait []*syncWaiter
	grouped  uint64 // commits that the leader of their round published, its own included
	// waiterPool recycles syncWaiters, so parking allocates nothing in the
	// steady state.
	waiterPool sync.Pool
	roundPool  sync.Pool     // *groupRound
	parks      atomic.Uint64 // how often a syncer slept

	failed atomic.Pointer[error]
}

// GroupMember is a commit that waits for the fsync of its record ([Writer.SyncMember]).
//
// Concurrency: a member is not safe for concurrent use. Its owner has it until it calls SyncMember, and the
// leader of the round until the owner wakes.
type GroupMember interface {
	// PublishGroup publishes the commits members, whose records are durable. The leader of the round
	// calls it on its own member; members holds that one and at least one other, in no order, all given to the
	// same Writer. Their owners are asleep until it has returned or panicked, so it may read and write
	// what they own, and must leave there whether it has published each: an owner that was not
	// reached publishes its commit itself. It holds no lock of the Writer. It must not append to the log
	// nor wait for a commit. members is valid during the call only.
	PublishGroup(members []GroupMember)
}

// syncWaiter is one syncTo caller parked in the wait list. ch has capacity 1.
// Whoever takes the waiter out of the list sends to it, once, unless it is the waiter
// itself; so a send never blocks, and a waiter that is no longer in the list has a send coming.
type syncWaiter struct {
	target int64
	member GroupMember // nil when its owner publishes, or has nothing to publish
	ch     chan struct{}
}

// groupRound is the working memory of [pagedLog.endRound].
type groupRound struct {
	waiters []*syncWaiter
	members []GroupMember
}

// newPagedLog returns the insertion state of w, whose open-time scan has set
// the end of the log. It runs before w is shared.
func newPagedLog(w *Writer, bufBytes int64) *pagedLog {
	d, ok := w.fsys.(logDropper)
	p := &pagedLog{
		w:            w,
		drop:         ok && bool(d.DropsLog()),
		ringCap:      bufBytes,
		directOver:   bufBytes / 2,
		resPos:       w.appendedPos,
		resLast:      w.lastFramePos,
		planSegBytes: w.fileBase + (w.appendedPos - w.segStart),
		free:         bufBytes,
		written:      w.appendedPos,
	}
	if !p.drop {
		p.ring = make([]byte, bufBytes)
	}
	p.fill.end = w.activeOffset(p.written)
	p.waiterPool.New = func() any { return &syncWaiter{ch: make(chan struct{}, 1)} }
	p.roundPool.New = func() any { return new(groupRound) }
	w.durableAt.Store(w.durablePos)
	return p
}

// err returns the sticky poison error, or nil.
func (p *pagedLog) err() error {
	if e := p.failed.Load(); e != nil {
		return *e
	}
	return nil
}

// usable returns ErrWriterClosed after Close, the sticky error of a poisoned
// writer, or nil.
func (p *pagedLog) usable() error {
	if p.w.closed.Load() {
		return ErrWriterClosed
	}
	return p.err()
}

// admitLocked is usable for a caller holding resMu, which also sees Close's
// closing mark.
func (p *pagedLog) admitLocked() error {
	if p.closing {
		return ErrWriterClosed
	}
	return p.err()
}

// notify wakes every goroutine waiting for credits.
func (p *pagedLog) notify() {
	p.credMu.Lock()
	if p.wake != nil {
		close(p.wake)
		p.wake = nil
	}
	p.credMu.Unlock()
}

// release returns n bytes to the free pool.
func (p *pagedLog) release(n int64) {
	if n <= 0 {
		return
	}
	p.credMu.Lock()
	p.free += n
	if p.wake != nil {
		close(p.wake)
		p.wake = nil
	}
	p.credMu.Unlock()
}

// acquire takes n bytes from the free pool, waiting while it is short. A
// pre-acquisition (pre) is also held to the cap of half the ring. While it
// waits the caller writes the completed prefix itself when no other goroutine
// holds writeMu, which is the progress the pool waits for.
func (p *pagedLog) acquire(ctx context.Context, n int64, pre bool) error {
	if n <= 0 {
		return nil
	}
	for {
		if err := p.usable(); err != nil {
			return err
		}
		p.credMu.Lock()
		if p.free >= n && (!pre || p.held.Load()+n <= p.directOver) {
			p.free -= n
			if pre {
				p.held.Add(n)
			}
			p.credMu.Unlock()
			return nil
		}
		if p.wake == nil {
			p.wake = make(chan struct{})
		}
		wake := p.wake
		p.waiters.Add(1)
		p.credMu.Unlock()
		if !p.tryFlush() {
			select {
			case <-wake:
			case <-ctx.Done():
				p.waiters.Add(-1)
				return ctx.Err()
			}
		}
		p.waiters.Add(-1)
	}
}

// tryFlush writes the completed prefix when writeMu is free, and reports
// whether it wrote anything.
//
// On release it wakes the other credit waiters only when it wrote something or
// frames were reserved after its drain: a waiter that found writeMu taken may
// then write them. Waking them unconditionally would make a waiter that cannot
// progress (every free byte promised to credit holders) close its own wake
// channel and spin.
func (p *pagedLog) tryFlush() bool {
	if !p.writeMu.TryLock() {
		return false
	}
	if p.shut || p.err() != nil {
		p.releaseWrite()
		return false
	}
	before := p.written
	upto := p.drain()
	_ = p.writeLocked(upto) // a failure poisons the writer; the waiter sees it next
	progressed := p.written > before
	p.resMu.Lock()
	more := p.resPos > upto
	p.resMu.Unlock()
	p.releaseWrite()
	if (progressed || more) && p.waiters.Load() > 0 {
		p.notify()
	}
	return progressed
}

// unlockWrite releases writeMu and wakes credit waiters, so a waiter that found
// writeMu taken writes the prefix that accumulated meanwhile.
func (p *pagedLog) unlockWrite() {
	p.releaseWrite()
	if p.waiters.Load() > 0 {
		p.notify()
	}
}

// releaseWrite releases writeMu and wakes the parked syncers it concerns. Every
// release of writeMu goes through it: a syncer parks only after it failed to
// take writeMu, so a release that skipped the wake could strand it.
func (p *pagedLog) releaseWrite() {
	p.writeMu.Unlock()
	p.wakeSyncers()
}

// endRound releases writeMu after a round that made the record of m durable. The commits that the round
// covered are published together, on this goroutine, and their owners woken after that, so each of them
// finds its commit published. With no such owner nothing is published: the caller does it.
//
// The next leader is woken last. A committer that is running may lead before that, and otherwise the next
// round waits for the publication, a few microseconds, in which more commits come to share it: to wake
// the leader first cost one fsync in sixteen commits more (docs/design-group-publication.md).
func (p *pagedLog) endRound(m GroupMember) {
	r, _ := p.roundPool.Get().(*groupRound)
	p.writeMu.Unlock()
	p.takeMembers(r)
	defer func() { // also when PublishGroup panics
		for _, sw := range r.waiters {
			sw.ch <- struct{}{}
		}
		clear(r.waiters)
		clear(r.members)
		r.waiters, r.members = r.waiters[:0], r.members[:0]
		p.roundPool.Put(r)
		p.wakeSyncers()
		if p.waiters.Load() > 0 {
			p.notify()
		}
	}()
	if len(r.waiters) == 0 {
		return
	}
	r.members = append(r.members, m)
	for _, sw := range r.waiters {
		r.members = append(r.members, sw.member)
	}
	m.PublishGroup(r.members)
}

// takeMembers moves the durable syncers that are group members from the wait list to r. The caller, which
// holds no lock, wakes them.
func (p *pagedLog) takeMembers(r *groupRound) {
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	durable := p.w.durableEnd()
	keep := p.syncWait[:0]
	for _, sw := range p.syncWait {
		if sw.member != nil && sw.target <= durable {
			r.waiters = append(r.waiters, sw)
		} else {
			keep = append(keep, sw)
		}
	}
	clear(p.syncWait[len(keep):])
	p.syncWait = keep
	if len(r.waiters) > 0 {
		p.grouped += uint64(len(r.waiters)) + 1
	}
}

// wakeSyncers wakes, and removes from the wait list, every parked syncer whose
// target is durable and the oldest other one, which leads the next round
// (MariaDB main 3527e3bc, storage/innobase/log/log0sync.cc
// group_commit_lock::release, l. 285-399). On a poisoned or closed writer it
// wakes every parked syncer: each then returns its outcome itself. The caller
// holds no lock.
func (p *pagedLog) wakeSyncers() {
	p.waitMu.Lock()
	if len(p.syncWait) == 0 {
		p.waitMu.Unlock()
		return
	}
	durable := p.w.durableEnd()
	all := p.w.closed.Load() || p.err() != nil
	keep := p.syncWait[:0]
	led := false
	for _, sw := range p.syncWait {
		switch {
		case all || sw.target <= durable:
			sw.ch <- struct{}{}
		case !led:
			led = true
			sw.ch <- struct{}{}
		default:
			keep = append(keep, sw)
		}
	}
	clear(p.syncWait[len(keep):])
	p.syncWait = keep
	p.waitMu.Unlock()
}

// park appends sw to the wait list.
func (p *pagedLog) park(sw *syncWaiter) {
	p.waitMu.Lock()
	p.syncWait = append(p.syncWait, sw)
	p.waitMu.Unlock()
}

// unpark takes sw, whose owner calls it, out of the wait list. When a release has already done so it
// waits for the word of that release, which may be publishing the commit of sw meanwhile.
func (p *pagedLog) unpark(sw *syncWaiter) {
	p.waitMu.Lock()
	i := slices.Index(p.syncWait, sw)
	if i >= 0 {
		p.syncWait = slices.Delete(p.syncWait, i, i+1)
	}
	p.waitMu.Unlock()
	if i < 0 {
		<-sw.ch
	}
}

// reservation is one reserved frame.
type reservation struct {
	stripe  *atomic.Int64
	start   int64
	ringOff int64
	prevLen uint32
}

// reserveLocked reserves a frame of n bytes at the end of the log. The caller
// holds resMu and has admitted the append. A buffered frame (ringed) also gets
// its ring offset and is counted in the current epoch until its copy ends.
func (p *pagedLog) reserveLocked(n int64, ringed bool) reservation {
	w := p.w
	if p.planSegBytes >= w.segSize && !p.oneSegment {
		// The active segment is at its target size: the next segment starts at
		// this frame (docs/design-wal-v2.md §2.3). The log writer performs the
		// switch when the written prefix reaches it.
		p.bounds = append(p.bounds, segBoundary{pos: p.resPos, prevFramePos: p.resLast})
		p.planSegBytes = segHeaderSize
	}
	r := reservation{start: p.resPos}
	if p.resLast >= 0 {
		//nolint:gosec // G115: the distance is one frame, at most PagedHeaderSize + maxFrameSize (< 2^31)
		r.prevLen = uint32(p.resPos - p.resLast)
	}
	p.resLast = p.resPos
	p.resPos += n
	p.planSegBytes += n
	w.insertPos.Store(p.resPos)
	if ringed {
		r.ringOff = p.ringRes
		p.ringRes += n
		r.stripe = &p.counts[p.epoch][p.rr%epochStripes].n
		p.rr++
		r.stripe.Add(1)
	}
	w.frames.Add(1)
	w.bytes.Add(uint64(n)) //nolint:gosec // G115: n is a positive frame size
	return r
}

// flipLocked starts a new completion epoch and returns the old one. The caller
// holds resMu and writeMu.
func (p *pagedLog) flipLocked() uint32 {
	old := p.epoch
	p.epoch ^= 1
	return old
}

// waitDrained waits until every frame counted in epoch old is copied. No new
// frame enters old: reservations count themselves in the current epoch under
// resMu, and the epoch flips only under writeMu after the previous flip's
// epoch drained.
func (p *pagedLog) waitDrained(old uint32) {
	for spin := 0; ; spin++ {
		var sum int64
		for i := range p.counts[old] {
			sum += p.counts[old][i].n.Load()
		}
		if sum == 0 {
			return
		}
		if spin < drainSpins {
			runtime.Gosched()
		} else {
			time.Sleep(drainSleep)
		}
	}
}

// drain returns the end of the reserved log after waiting until every frame
// below it is copied. The caller holds writeMu.
func (p *pagedLog) drain() int64 {
	p.resMu.Lock()
	upto := p.resPos
	old := p.flipLocked()
	p.resMu.Unlock()
	p.waitDrained(old)
	return upto
}

// dropFrame is the append of a log that keeps no record: it returns the position after a record of
// [droppedRecordBytes], by one atomic addition (rmp #4219). The caller holds the exclusive latch of
// every page that gets the position, so the positions of one page rise in the order of its changes.
//
// An append that a Close overtakes between the check and the addition gets its position all the
// same, as if it had come before the Close: there is nothing that the Close would have had to write.
func (p *pagedLog) dropFrame() (int64, error) {
	if err := p.usable(); err != nil {
		return 0, err
	}
	return p.w.insertPos.Add(droppedRecordBytes), nil
}

// copyIn copies b into the ring at cursor off, wrapping at the end, XORed with the pattern mask
// of a payload that begins with b (mask.go; 0 changes nothing).
func (p *pagedLog) copyIn(off int64, b []byte, mask uint16) {
	i := off % p.ringCap
	n := int(min(int64(len(b)), p.ringCap-i))
	maskCopy(p.ring[i:], b[:n], mask, 0)
	maskCopy(p.ring, b[n:], mask, n) // what wrapped around
}

// appendFrame appends payload as one frame and returns the position after it.
// Credits come first from c (when non-nil), then from the free pool, waiting
// with ctx. With check set, the reservation is refused (ok false, nothing
// appended, nothing consumed) when the FPI horizon is no longer horizon.
func (p *pagedLog) appendFrame(ctx context.Context, c *Credits, payload []byte, check bool, horizon int64) (lsn int64, ok bool, err error) {
	if p.drop {
		lsn, err := p.dropFrame()
		return lsn, err == nil, err
	}
	if len(payload) > maxFrameSize {
		p.w.count(ctrEncodeErrors)
		return 0, false, ErrFrameTooLarge
	}
	if err := p.usable(); err != nil {
		return 0, false, err
	}
	mask, ok := maskOf(payload)
	if !ok || len(payload) == 0 {
		p.w.count(ctrEncodeErrors)
		return 0, false, fmt.Errorf("%w: a payload of %d bytes that no frame can hold", ErrRecordInvalid, len(payload))
	}
	crc := crc32.Update(0, castagnoli, payload)
	n := int64(PagedHeaderSize + len(payload))
	if n > p.directOver {
		return p.appendDirect(payload, crc, mask, n, check, horizon)
	}
	var fromC int64
	if c != nil {
		fromC = min(c.n, n)
	}
	plain := n - fromC
	if err := p.acquire(ctx, plain, false); err != nil {
		return 0, false, err
	}
	p.resMu.Lock()
	if err := p.admitLocked(); err != nil || (check && p.w.fpiHorizon.Load() != horizon) {
		p.resMu.Unlock()
		p.release(plain)
		return 0, false, err
	}
	r := p.reserveLocked(n, true)
	p.resMu.Unlock()
	if fromC > 0 {
		c.n -= fromC
		p.held.Add(-fromC)
	}
	h := p.header(&r, payload, crc, mask)
	if i := r.ringOff % p.ringCap; i+PagedHeaderSize <= p.ringCap {
		putPagedHeader(p.ring[i:], &h)
	} else {
		// The header wraps around the end of the ring: once per turn of the ring.
		b := make([]byte, PagedHeaderSize)
		putPagedHeader(b, &h)
		p.copyIn(r.ringOff, b, 0)
	}
	p.copyIn(r.ringOff+PagedHeaderSize, payload, mask)
	r.stripe.Add(-1)
	if p.waiters.Load() > 0 {
		p.notify()
	}
	return r.start + n, true, nil
}

// lockSegment locks resMu when no new segment is planned: a frame that is reserved
// under this hold, while oneSegment is set, goes to the active segment. It first writes
// the log up to the segment start that was planned last, if there is one. The caller
// holds writeMu, so nobody else switches segments; it clears oneSegment before it
// unlocks. On an error resMu is not held.
//
// An active segment that has reached its target size is left only when the next one is
// ready. The creation of a segment stops the writer when the disk is full, and the
// direct frame can as well make the active one larger; the next small frame then plans
// the switch.
func (p *pagedLog) lockSegment() error {
	p.resMu.Lock()
	if full := func() bool { return len(p.bounds) == 0 && p.planSegBytes >= p.w.segSize }; full() {
		p.resMu.Unlock()
		ready := p.w.spareReady()
		p.resMu.Lock()
		if ready && full() {
			p.bounds = append(p.bounds, segBoundary{pos: p.resPos, prevFramePos: p.resLast})
			p.planSegBytes = segHeaderSize
		}
	}
	p.oneSegment = true // also for the reservations of others during the write below
	if len(p.bounds) == 0 {
		return nil
	}
	upto, old := p.resPos, p.flipLocked()
	p.resMu.Unlock()
	p.waitDrained(old)
	err := p.writeLocked(upto)
	p.resMu.Lock()
	if err != nil {
		p.oneSegment = false
		p.resMu.Unlock()
	}
	return err
}

// makeRoom allocates disk space for a direct frame of n bytes and for the frames that are
// reserved and not written yet. It fails with [ErrNoRoom] when the disk is full; a file
// system that cannot allocate ahead gives no promise and no error. The caller holds
// writeMu and resMu, the latter from [pagedLog.lockSegment]: the file and the number of
// bytes are then exact, so no space stays allocated beyond the frame. It is the one
// system call under resMu, for a frame whose write takes far longer.
//
// It fails with ErrNoRoom, too, when the frame would make the active segment longer than a reader
// accepts ([checkSegmentLength]): that happens only while no next segment can be created.
func (p *pagedLog) makeRoom(n int64) error {
	if p.planSegBytes+n > maxDirectSegment {
		return fmt.Errorf("%w (%d bytes): the segment holds %d bytes, and the next one cannot be created", ErrNoRoom, n, p.planSegBytes)
	}
	err := preallocate(p.w.f, p.w.activeOffset(p.written), p.resPos-p.written+n)
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("%w (%d bytes): %w", ErrNoRoom, n, err)
	}
	return nil // any other error: not supported here, or the write will meet it again
}

// appendDirect appends a frame too large for the ring: under writeMu it allocates the
// disk space, reserves the frame, writes the completed prefix before it, then the frame
// itself. The frame goes to the active segment, above its target size if need be.
func (p *pagedLog) appendDirect(payload []byte, crc uint32, mask uint16, n int64, check bool, horizon int64) (int64, bool, error) {
	p.writeMu.Lock()
	defer p.unlockWrite()
	if p.shut {
		return 0, false, ErrWriterClosed
	}
	if err := p.lockSegment(); err != nil {
		return 0, false, err
	}
	err := p.admitLocked()
	stale := check && p.w.fpiHorizon.Load() != horizon
	if err == nil && !stale {
		err = p.makeRoom(n)
	}
	if err != nil || stale {
		p.oneSegment = false
		p.resMu.Unlock()
		return 0, false, err
	}
	r := p.reserveLocked(n, false)
	p.oneSegment = false
	old := p.flipLocked()
	p.resMu.Unlock()
	p.waitDrained(old)
	if err := p.writeLocked(r.start); err != nil {
		return 0, false, err
	}
	h := p.header(&r, payload, crc, mask)
	hdr := make([]byte, PagedHeaderSize)
	putPagedHeader(hdr, &h)
	if mask != 0 {
		masked := make([]byte, len(payload)) // payload belongs to the caller; rare, for so large a frame
		maskCopy(masked, payload, mask, 0)
		payload = masked
	}
	if err := p.writePair(hdr, payload); err != nil {
		return 0, false, p.poison(err)
	}
	p.written = r.start + n
	p.w.count(ctrDirectFrames)
	return r.start + n, true, nil
}

// header returns the header of the frame reserved as r. The durable position in it was
// reached before the frame can be: it proves, for ever, that the log was durable to there.
func (p *pagedLog) header(r *reservation, payload []byte, crc uint32, mask uint16) frameHeader {
	//nolint:gosec // G115: bounded by the maxFrameSize check in appendFrame; positions are non-negative
	return frameHeader{
		length: uint32(len(payload)), prevLen: r.prevLen, pos: uint64(r.start), storeID: p.w.storeID,
		durablePos: uint64(p.w.durableAt.Load()), payloadCRC: crc, mask: mask,
	}
}

// writeBlock is the unit of the file at which a write may end inside a frame.
const writeBlock = 4096

// writePair writes a and then b, whose end is the end of a frame, at the written position.
//
// A write to a segment ends at a frame or at a multiple of [writeBlock] in the file, so
// that after a power failure a sector holds all bytes of a frame that belong to it, or
// none (storage format §14.8). Where a ends anywhere else, the block around its end is put
// together in p.block and written at once.
func (p *pagedLog) writePair(a, b []byte) error {
	if len(b) > 0 {
		end := p.w.activeOffset(p.written) + int64(len(a)) // file offset at which a ends
		if over := min(end%writeBlock, int64(len(a))); over > 0 {
			head := int64(len(a)) - over
			if head > 0 {
				if err := p.writeAll(a[:head]); err != nil {
					return err
				}
			}
			rest := min(writeBlock-end%writeBlock, int64(len(b)))
			p.block = append(append(p.block[:0], a[head:]...), b[:rest]...)
			if err := p.writeAll(p.block); err != nil {
				return err
			}
			a, b = b[rest:], nil
		}
	}
	for _, x := range [2][]byte{a, b} {
		if len(x) > 0 {
			if err := p.writeAll(x); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeAll writes b to the active segment.
func (p *pagedLog) writeAll(b []byte) error {
	m, err := p.w.f.Write(b)
	if err == nil && m != len(b) {
		err = io.ErrShortWrite
	}
	return err
}

// firstBound returns the first planned segment start not yet switched to.
func (p *pagedLog) firstBound() (segBoundary, bool) {
	p.resMu.Lock()
	defer p.resMu.Unlock()
	if len(p.bounds) == 0 {
		return segBoundary{}, false
	}
	return p.bounds[0], true
}

// popBound drops the first planned segment start.
func (p *pagedLog) popBound() {
	p.resMu.Lock()
	p.bounds = p.bounds[1:]
	p.resMu.Unlock()
}

// writeLocked writes the buffered log from the written position to upto, every
// frame of which is copied, switching segments at the planned starts on the
// way and at upto. It returns the poison error on failure. The caller holds
// writeMu.
func (p *pagedLog) writeLocked(upto int64) error {
	if p.drop {
		return nil // nothing is buffered
	}
	for {
		if err := p.err(); err != nil {
			return err
		}
		b, has := p.firstBound()
		if has && b.pos == p.written {
			if err := p.switchSegment(b); err != nil {
				return err
			}
			p.popBound()
			continue
		}
		if p.written >= upto {
			return nil
		}
		end := upto
		if has && b.pos < end {
			end = b.pos
		}
		n := end - p.written
		i := p.ringWritten % p.ringCap
		first := min(n, p.ringCap-i)
		if err := p.writePair(p.ring[i:i+first], p.ring[:n-first]); err != nil {
			return p.poison(err)
		}
		p.written = end
		p.ringWritten += n
		p.release(n)
	}
}

// switchSegment makes the active segment durable and moves to the next one,
// whose first frame starts at b (docs/design-wal-v2.md §2.3). Every byte below
// b is written. The caller holds writeMu.
func (p *pagedLog) switchSegment(b segBoundary) error {
	w := p.w
	// Nothing is left to cut here (fill.go). If there were, it would have to be durable before the next
	// segment gets a byte.
	if err := p.cutFill(); err != nil {
		return p.poison(err)
	}
	crashpoint.Breakpoint("wal.rollover.old-flushed-pre-fsync")
	if err := w.dataSyncFile(); err != nil {
		return p.poison(err)
	}
	if b.pos > w.durableAt.Load() {
		w.durableAt.Store(b.pos)
	}
	w.syncs.Add(1)
	next, err := w.takeSpare(w.segNo + 1)
	if err != nil {
		// The old segment is durable, so the poison loses nothing.
		return p.poison(err)
	}
	old := w.f
	w.f = next
	_ = old.Close() // best-effort: every byte of it is durable
	w.segNo++
	w.segStart, w.fileBase = b.pos, segHeaderSize
	p.fill.end, p.fill.off = segHeaderSize, false
	w.segMu.Lock()
	w.segs = append(w.segs, segMeta{no: w.segNo, start: b.pos, prevFramePos: b.prevFramePos})
	w.segMu.Unlock()
	p.w.count(ctrRollover)
	crashpoint.Breakpoint("wal.rollover.switched-pre-first-frame")
	w.startPreparer(w.segNo + 1)
	return nil
}

// syncLocked fsyncs the active segment when the written prefix is not yet
// durable, and publishes the new durable position. Before the fsync it may write zeros ahead of the
// end of the log (fill.go). The caller holds writeMu.
func (p *pagedLog) syncLocked() error {
	w := p.w
	if w.durableAt.Load() >= p.written {
		return nil
	}
	if err := p.fillAhead(); err != nil {
		return err
	}
	crashpoint.Breakpoint("wal.sync.pre-datasync")
	if err := w.dataSyncFile(); err != nil {
		return p.poison(err)
	}
	w.durableAt.Store(p.written)
	w.syncs.Add(1)
	return nil
}

// poison fail-stops the writer after a write or fsync failure: it discards the
// non-durable suffix of the active segment (see [Writer.poison] for why the
// truncation is load-bearing) and records the sticky error. The caller holds
// writeMu. Frames reserved and copied but not yet durable are lost with the
// suffix; their appenders learn it from [Writer.SyncGroup].
func (p *pagedLog) poison(cause error) error {
	w := p.w
	w.syncFailed.Add(1)
	_ = w.f.Truncate(w.activeOffset(w.durableAt.Load())) // best-effort, as in Writer.poison
	_ = w.f.Sync()                                       // best-effort: can only confirm the reduced end
	e := fmt.Errorf("%w: %w", ErrDurabilityFailed, cause)
	p.failed.CompareAndSwap(nil, &e)
	p.notify()
	return p.err()
}

// syncTo makes the log durable at least up to target: group commit. The caller
// that takes writeMu leads a round: it writes every completed frame and fsyncs.
// A caller that finds writeMu taken parks in the wait list until a release
// either covers its target — it then returns without touching writeMu — or
// elects it to lead the next round (see [pagedLog.wakeSyncers]).
//
// A parked caller registers BEFORE it re-checks the durable position and tries
// writeMu, and every release of writeMu wakes from the list after the round's
// durable position is published, so no wake-up is lost: a release either
// precedes the registration, and the re-check or TryLock then sees its effect,
// or it finds the caller listed.
//
// m is nil, or the commit whose record ends at target: the leader of a round publishes those of the
// round ([GroupMember]). m may have been published only when syncTo returns nil.
func (p *pagedLog) syncTo(target int64, m GroupMember) error {
	w := p.w
	if w.closed.Load() {
		return ErrWriterClosed
	}
	if target <= w.durableEnd() {
		// Another round's fsync already covered target: a coalesced follower,
		// counted as on the parked path below.
		metrics.IncCounter("store.wal.SyncGroup.coalesced", 1)
		return nil
	}
	if err := p.err(); err != nil {
		return err
	}
	if end := w.insertPos.Load(); target > end {
		return fmt.Errorf("%w: %d > %d", ErrLSNBeyondLog, target, end)
	}
	if p.writeMu.TryLock() {
		return p.leadLocked(target, m)
	}
	sw, _ := p.waiterPool.Get().(*syncWaiter)
	sw.target, sw.member = target, m
	defer func() { // sw is not in the list and its channel is empty on every way out
		sw.member = nil
		p.waiterPool.Put(sw)
	}()
	for {
		p.park(sw)
		if target > w.durableAt.Load() && p.err() == nil {
			if p.writeMu.TryLock() {
				p.unpark(sw)
				return p.leadLocked(target, m)
			}
			p.parks.Add(1)
			<-sw.ch
		} else {
			p.unpark(sw)
		}
		// Out of the list. Durability is tested before the poison (rmp #2322): a round that
		// fails after the one that covered target does not fail this caller.
		if target <= w.durableAt.Load() {
			metrics.IncCounter("store.wal.SyncGroup.coalesced", 1)
			return nil
		}
		if err := p.err(); err != nil {
			return err
		}
		if p.writeMu.TryLock() {
			return p.leadLocked(target, m)
		}
	}
}

// leadLocked runs one group-commit round for target, the end of the record of m when that is not nil.
// The caller holds writeMu; leadLocked releases it.
func (p *pagedLog) leadLocked(target int64, m GroupMember) error {
	w := p.w
	led := false
	defer func() {
		if led && m != nil {
			p.endRound(m)
			return
		}
		p.unlockWrite()
	}()
	if target <= w.durableAt.Load() {
		metrics.IncCounter("store.wal.SyncGroup.coalesced", 1)
		return nil
	}
	if p.shut {
		return ErrWriterClosed
	}
	if err := p.err(); err != nil {
		return err
	}
	if err := p.writeLocked(p.drain()); err != nil {
		return err
	}
	if err := p.syncLocked(); err != nil {
		return err
	}
	// The round that fsynced is the group's leader: counted as the segmented
	// writer's SyncGroup counts it, so leaders + coalesced followers account for
	// every round on either writer kind.
	metrics.IncCounter("store.wal.SyncGroup.leader", 1)
	led = true
	return nil
}

// GroupStats is what the group commits of a [PagedVersion] writer have done.
//
// Concurrency: it is a plain value without references; copies are safe for concurrent use.
type GroupStats struct {
	// Parks counts how often a caller of [Writer.SyncGroup] or [Writer.SyncMember] slept.
	Parks uint64
	// Published counts the commits that the leader of their round published
	// ([GroupMember.PublishGroup]), its own included.
	Published uint64
}

// GroupStats returns the counts since the open, zero for another kind of writer. Safe for concurrent use.
func (w *Writer) GroupStats() GroupStats {
	p := w.pl
	if p == nil {
		return GroupStats{}
	}
	p.waitMu.Lock()
	defer p.waitMu.Unlock()
	return GroupStats{Parks: p.parks.Load(), Published: p.grouped}
}

// SyncMember is [Writer.SyncGroup] for the commit m, whose record ends at target. When an fsync covers
// it together with others, the leader of the round publishes them all
// ([GroupMember.PublishGroup]) before SyncMember returns nil; m knows then whether it was published. After an
// error it was not. It returns [ErrNotPaged] on a writer that is not a [PagedVersion] writer.
func (w *Writer) SyncMember(target int64, m GroupMember) error {
	if w.pl == nil {
		return ErrNotPaged
	}
	return w.pl.syncTo(target, m)
}

// appendRun is [Writer.AppendRun] on a paged writer: every emitted payload is
// appended as its own frame.
func (p *pagedLog) appendRun(fn func(emit func([]byte) (int64, error)) error) (int64, error) {
	done := false
	last := int64(-1)
	err := fn(func(payload []byte) (int64, error) {
		if done {
			panic("wal: AppendRun's emit closure used after the run returned")
		}
		lsn, _, aerr := p.appendFrame(context.Background(), nil, payload, false, 0)
		if aerr != nil {
			return 0, aerr
		}
		last = lsn
		return lsn, nil
	})
	done = true
	if last < 0 {
		last = p.w.insertPos.Load()
	}
	return last, err
}

// beginCheckpoint is [Writer.BeginCheckpoint] on a paged writer.
func (p *pagedLog) beginCheckpoint() (int64, error) {
	p.resMu.Lock()
	defer p.resMu.Unlock()
	if err := p.admitLocked(); err != nil {
		return 0, err
	}
	p0 := p.resPos
	if p.drop {
		p0 = p.w.insertPos.Load()
	}
	p.w.fpiHorizon.Store(p0)
	return p0, nil
}

// close is [Writer.Close] on a paged writer: reservations are refused, every
// reserved frame is written and fsynced, and the files and the lock released.
func (p *pagedLog) close() error {
	w := p.w
	if !w.closed.CompareAndSwap(false, true) {
		metrics.IncCounter("store.wal.Close.errors", 1)
		return ErrWriterClosed
	}
	p.resMu.Lock()
	p.closing = true
	p.resMu.Unlock()
	p.writeMu.Lock()
	defer p.unlockWrite()
	p.shut = true
	// Drain unconditionally: closing (set above) admits no new frame, and
	// after drain no appender is still copying into the ring.
	upto := p.drain()
	err := p.err()
	if err == nil {
		if err = p.writeLocked(upto); err == nil {
			err = p.syncLocked()
		}
	}
	// Every reserved frame is written (or the log is poisoned), so nothing
	// reads the ring again. Drop it: a closed Writer can stay reachable for
	// two collections through the sync.Pools of the store objects that
	// reference it (rmp #3620), and the ring must not stay with it.
	p.ring, p.fill.zeros = nil, nil
	if err == nil {
		// A closed log ends at its last frame. No fsync follows: zeros that come back at a power
		// failure are a clean end for the next open, which cuts them.
		_ = p.cutFill()
	}
	if err != nil {
		// Second-chance truncation of the non-durable suffix, as Writer.Close.
		_ = w.f.Truncate(w.activeOffset(w.durableAt.Load()))
		_ = w.f.Sync()
	}
	cerr := w.f.Close()
	w.prepWG.Wait()
	w.spareMu.Lock()
	if w.spare != nil {
		_ = w.spare.Close() // the prepared spare stays on disk as an empty tail segment
		w.spare = nil
	}
	w.spareMu.Unlock()
	if w.lockFile != nil {
		releaseLock(w.lockFile)
	}
	if err == nil {
		err = cerr
	}
	if err != nil {
		metrics.IncCounter("store.wal.Close.errors", 1)
	}
	return err
}

// AcquireCredits adds n bytes of WAL buffer credits to c, waiting with ctx
// while the buffer is short (storage format §15.1; 3390 C6, C8). A page writer
// calls it while it holds no latch, for [MaxWriteRecordBytes] plus
// [PagedHeaderSize] per record it is about to log, and then appends with
// [Writer.AppendRecordFPIWith], whose copy never waits while the credits cover
// the frame. While it waits it may write the completed log prefix itself.
//
// The credits held across all callers are capped at half the WAL buffer;
// a request that would take c above that cap on its own fails with
// [ErrCreditsTooLarge]. It returns [ErrNotPaged] on a writer that is not a
// [PagedVersion] writer, ctx's error, [ErrWriterClosed], or the sticky error of
// a poisoned writer. Safe for concurrent use with distinct c.
func (w *Writer) AcquireCredits(ctx context.Context, c *Credits, n int64) error {
	p := w.pl
	if p == nil {
		return ErrNotPaged
	}
	if n <= 0 {
		return nil
	}
	if c.n+n > p.directOver {
		return fmt.Errorf("%w: %d bytes requested, %d held, cap %d", ErrCreditsTooLarge, n, c.n, p.directOver)
	}
	if p.drop { // there is no buffer to wait for
		if err := p.usable(); err != nil {
			return err
		}
		c.n += n
		return nil
	}
	if err := p.acquire(ctx, n, true); err != nil {
		return err
	}
	c.n += n
	return nil
}

// ReleaseCredits returns the credits left in c to the WAL buffer and empties
// c. It never blocks. It does nothing on a writer that is not a [PagedVersion]
// writer or for an empty c. Safe for concurrent use with distinct c.
func (w *Writer) ReleaseCredits(c *Credits) {
	p := w.pl
	if p == nil || c.n == 0 {
		return
	}
	if !p.drop {
		p.held.Add(-c.n)
		p.release(c.n)
	}
	c.n = 0
}
