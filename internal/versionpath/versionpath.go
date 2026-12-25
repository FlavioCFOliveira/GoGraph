// Package versionpath finds, for the purge of a version, the undo record that replaced it, at a
// cost that does not depend on the length of the version chain (rmp #3959, #4059).
//
// # Why
//
// Purge retires versions in commit order, oldest first, and a version chain is linked
// from the newest version to the oldest. To find the undo record that replaced the
// version it retires, purge walked the chain from the head. On a record that every
// transaction writes — a counter, a hub node — that walk is as long as purge is behind,
// so each purged transaction cost as much as the whole backlog: the further purge fell
// behind, the slower it got.
//
// # How
//
// One walk from the head remembers marks, steps at regular distances, and the window, every step
// from the lowest mark down to the record being purged. The next purges of the record find their
// place in the window and the record that replaced it one step before. When the window is used up,
// a walk from the next mark down gives the next window; when the marks are used up, a walk from
// the head gives new ones. So each record is read three times at most, whatever the length of the
// chain: by the walk from the head, by the one from a mark, and to check what replaced it. The
// steps kept grow with the square root of the chain, up to maxMarks times maxWindow versions, and
// the walk from the head is repeated once for each such part of a longer chain.
//
// # Why a kept step may be read
//
// Only steps of committed transactions are kept. Their undo records do not change while they are
// not purged, except for the back-link that purge itself cuts behind the version it retires. A
// step of the transaction that may be in flight, the writer of the head, is left out: its
// rollback takes it out of the chain. An undo record that purge has freed must never be read, so a
// step is used only when it is newer than the record being purged:
//
//   - it stands above that record in a window or among the marks above the window, or
//   - its transaction is the purged one, whose undo is freed after its last record only, and it was
//     appended later, or
//   - its transaction has a commit timestamp above that of the purged one: purge goes in commit
//     order.
//
// The second and the third are needed when purge skips versions, which it does where a write left
// it nothing to do. After a restart the commit timestamps of older transactions are not known;
// the walk then begins at the head. The record a step names must still be of its transaction and
// lead to the purged one, each time: whether the chain is cut below it is not remembered.
//
// The steps kept over all records are bounded by maxSteps. With many long chains at once each gets
// fewer marks and a longer window, and past the bound some are forgotten, which costs new walks.
package versionpath

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

const (
	// maxSteps bounds the steps kept over all records: 3 MiB.
	maxSteps = 1 << 17
	// maxMarks and minMarks bound the marks of one chain, maxWindow the distance between
	// two of them. maxMarks and minMarks are even ([walk.add]).
	maxMarks, minMarks = 512, 8
	maxWindow          = 1 << 14
	// minSteps is the shortest path worth keeping: a shorter walk costs little more
	// than a lookup.
	minSteps = 4
)

// ErrMore reports that [Paths.Find] has read as many records as its caller allowed. The next call
// for the same record goes on from there.
var ErrMore = errors.New("versionpath: the walk goes on")

// ErrCycle reports a version chain with more versions than there are undo records.
// It is a dead link too: undo pages used again can lead back to each other (rmp #4111).
var ErrCycle = fmt.Errorf("version chain longer than the undo history: a cycle: %w", undo.ErrDeadLink)

// Undo is what a Paths reads: the undo store.
type Undo interface {
	Read(ctx context.Context, ptr undo.Ptr, want undo.Expect, buf *undo.ReadBuffer) (undo.Record, error)
	ReadLive(ctx context.Context, ptr undo.Ptr, want undo.Expect, buf *undo.ReadBuffer) (undo.Record, error)
	RecordBound() int64
}

// Status is the commit-status table.
type Status interface {
	Resolve(stamp uint64) (mvcc.TxStatus, uint64)
}

// Step is one undo record of a chain.
type Step struct {
	Ptr undo.Ptr
	Tx  uint64
	seq uint64 // of its undo page: with the offset, the order within a transaction
}

type target struct {
	id   uint64
	kind undo.TargetKind
}

// path is what is kept of one chain, newest first.
type path struct {
	marks []Step // above the window
	win   []Step // without a gap; the last one is the record purged last
	every int    // the distance of the marks, at most
}

func (c *path) size() int { return len(c.marks) + len(c.win) }

// walk is a walk in progress.
type walk struct {
	on    bool
	of    target
	rec   Step // the record it looks for
	next  undo.Ptr
	by    uint64 // the transaction of the record at next, 0 when not known
	fly   uint64 // the transaction that may be in flight at the head, 0 for none
	safe  bool   // next is settled: no rollback takes it away
	reads int64
	// above are the marks the walk began below; marks and tail are its own.
	above, marks, tail []Step
	n, every           int // steps added, distance of the marks
	most               int // number of marks
	dist               int // path.every of above
}

// Paths is the set of kept paths of one purger. The zero value is not usable; see [New].
//
// A Paths belongs to the purge goroutine; it is not safe for concurrent use.
type Paths struct {
	undo     Undo
	status   Status // may be nil
	inserted func(prevHeader [undo.RecordHeaderWords]uint64) bool

	kept map[target]*path
	n    int // steps in kept
	w    walk

	// Reads counts the undo records read.
	Reads uint64
}

// New returns an empty set over u. status tells the commit timestamps; without it a chain of which
// purge skips versions is walked from the head more often. inserted reports whether a version
// header is that of the first version of its entity, whose undo pointer leads out of the chain.
func New(u Undo, status Status, inserted func([undo.RecordHeaderWords]uint64) bool) Paths {
	return Paths{undo: u, status: status, inserted: inserted}
}

func stepOf(r *undo.Record) Step { return Step{Ptr: r.Ptr, Tx: r.TxID, seq: r.PageSeq} }

func (s Step) is(r *undo.Record) bool { return s.Ptr == r.Ptr && s.Tx == r.TxID }

// newer reports whether s is known to be newer than rec, a record of the transaction tx, which
// purge is working on (see the package documentation).
func (p *Paths) newer(s Step, tx undo.PurgeTx, rec *undo.Record) bool {
	if mvcc.SameTx(s.Tx, rec.TxID) {
		return rec.PageSeq != 0 && s.seq != 0 &&
			(s.seq > rec.PageSeq || s.seq == rec.PageSeq && s.Ptr.Offset() > rec.Ptr.Offset())
	}
	if p.status == nil || tx.CommitTS == 0 {
		return false
	}
	st, ts := p.status.Resolve(s.Tx)
	return st == mvcc.StatusCommitted && ts > tx.CommitTS
}

// Find returns the UPDATE record that replaced the version the write of rec produced, where rec
// is a record of tx that purge is retiring, and false when the chain no longer leads to rec. It is
// read into buf. ptr and stamp are the undo pointer and the stamp of the head of the chain, which
// is not the version of rec itself.
//
// When an earlier process may have purged tx (undo.PurgeTx.Earlier), the undo above rec may be
// purged as well: every link is then checked before it is used, and one that leads to no
// live record gives an error that wraps [undo.ErrDeadLink].
//
// Find returns [ErrMore] after steps records of committed transactions (0: no limit). The chain
// below them does not change, so the caller may let writers of the entity go on in between.
func (p *Paths) Find(ctx context.Context, tx undo.PurgeTx, rec *undo.Record, ptr undo.Ptr, stamp uint64, steps int, buf *undo.ReadBuffer) (undo.Record, bool, error) {
	k := target{id: rec.TargetID, kind: rec.TargetKind}
	if w := &p.w; !w.on || w.of != k || !w.rec.is(rec) {
		w.on = false
		c := p.kept[k]
		if by, ok := c.superseder(rec, &p.n); ok {
			r, err := p.read(ctx, k, by.Ptr, by.Tx, tx.Earlier, buf)
			if err != nil {
				return undo.Record{}, false, err
			}
			switch r.BackLink() {
			case rec.Ptr:
				return r, true, nil
			case 0:
				// The purge of rec has cut the chain, and is repeated. What rec's version
				// names may belong to others by now.
				return undo.Record{}, false, nil
			}
			p.drop(k)
			c = nil
		}
		p.begin(k, c, tx, rec, ptr, stamp)
	}
	return p.walk(ctx, rec, tx.Earlier, steps, buf)
}

// superseder returns the step above rec in the window, and forgets what is older than rec.
func (c *path) superseder(rec *undo.Record, n *int) (Step, bool) {
	if c == nil {
		return Step{}, false
	}
	for i := len(c.win) - 1; i > 0; i-- {
		if c.win[i].is(rec) {
			*n -= len(c.win) - 1 - i
			c.win = c.win[:i+1]
			return c.win[i-1], true
		}
	}
	return Step{}, false
}

// begin starts the walk for rec: from the lowest mark of c above it, or from the head.
func (p *Paths) begin(k target, c *path, tx undo.PurgeTx, rec *undo.Record, ptr undo.Ptr, stamp uint64) {
	w := &p.w
	*w = walk{on: true, of: k, rec: stepOf(rec), marks: w.marks[:0], tail: w.tail[:0], above: w.above[:0]}
	if c != nil {
		m := c.marks
		if len(c.win) == 0 || !c.win[0].is(rec) { // purge has skipped the rest of the window
			for len(m) > 0 && !p.newer(m[len(m)-1], tx, rec) {
				m = m[:len(m)-1]
			}
			if len(c.win) > 0 && p.newer(c.win[0], tx, rec) {
				m = nil // rec is older than the window: not the order of purge
			}
		}
		if len(m) > 0 {
			from := m[len(m)-1]
			w.above = append(w.above, m[:len(m)-1]...)
			w.next, w.by = from.Ptr, from.Tx
			// One stretch between two marks: all of it is the next window.
			w.every, w.most, w.dist, w.safe = maxWindow, minMarks, c.every, true
			p.drop(k)
			return
		}
		p.drop(k)
	}
	w.next, w.every, w.safe = ptr, 1, true
	w.most = min(max(maxSteps/(4*(len(p.kept)+1)), minMarks), maxMarks) &^ 1
	if stamp >= mvcc.TxIDBase {
		w.by, w.fly = stamp, stamp
		if p.status != nil {
			// A committed head does not roll back, whatever the form of its stamp. One the table
			// does not know was committed before a restart.
			if st, _ := p.status.Resolve(stamp); st == mvcc.StatusCommitted || st == mvcc.StatusAbsent {
				w.fly = 0
			}
		}
		w.safe = w.fly == 0
	}
}

func (p *Paths) read(ctx context.Context, k target, at undo.Ptr, by uint64, check bool, buf *undo.ReadBuffer) (undo.Record, error) {
	p.Reads++
	want := undo.Expect{Kind: undo.KindUpdate, TargetKind: k.kind, TargetID: k.id, TxID: by}
	if check {
		return p.undo.ReadLive(ctx, at, want, buf)
	}
	return p.undo.Read(ctx, at, want, buf)
}

// walk goes on with the walk of p.w.
func (p *Paths) walk(ctx context.Context, rec *undo.Record, check bool, steps int, buf *undo.ReadBuffer) (undo.Record, bool, error) {
	w := &p.w
	for left := steps; ; {
		if err := ctx.Err(); err != nil {
			return undo.Record{}, false, err
		}
		if w.next.IsNull() {
			w.on = false
			return undo.Record{}, false, nil
		}
		if w.reads > p.undo.RecordBound() {
			w.on = false
			return undo.Record{}, false, ErrCycle
		}
		r, err := p.read(ctx, w.of, w.next, w.by, check, buf)
		if err != nil {
			w.on = w.on && w.safe // the next call reads the same record
			return undo.Record{}, false, err
		}
		w.reads++
		settled := w.fly == 0 || !mvcc.SameTx(w.fly, r.TxID)
		if settled {
			w.add(stepOf(&r))
			w.safe = true
		}
		if r.BackLink() == rec.Ptr {
			w.on = false
			p.keep()
			return r, true, nil
		}
		w.next, w.by = r.BackLink(), 0
		if s := r.PrevHeader[0]; s >= mvcc.TxIDBase {
			w.by = s // the stamp of a version names the transaction that wrote it
		}
		if p.inserted(r.PrevHeader) {
			w.next = 0 // the first version
		}
		if !settled {
			continue // a rollback may take the rest away: no stop here
		}
		left--
		if left == 0 {
			return undo.Record{}, false, ErrMore
		}
	}
}

// add notes s, the next step down.
func (w *walk) add(s Step) {
	defer func() { w.n++ }()
	if w.n%w.every != 0 {
		w.tail = append(w.tail, s)
		return
	}
	if len(w.marks) == w.most {
		if 2*w.every <= maxWindow {
			for i := range w.most / 2 { // every second one; s is at a distance of 2*every, too
				w.marks[i] = w.marks[2*i]
			}
			w.every *= 2
		} else { // purge needs the oldest ones first
			copy(w.marks, w.marks[w.most/2:])
		}
		w.marks = w.marks[:w.most/2]
	}
	w.marks, w.tail = append(w.marks, s), w.tail[:0]
}

// keep keeps what the walk that has met its record noted.
func (p *Paths) keep() {
	w := &p.w
	if len(w.marks) == 0 || len(w.above) == 0 && w.n < minSteps {
		return
	}
	low := len(w.marks) - 1
	c := &path{
		marks: append(append(make([]Step, 0, len(w.above)+low), w.above...), w.marks[:low]...),
		win:   append(append(append(make([]Step, 0, len(w.tail)+2), w.marks[low]), w.tail...), w.rec),
		every: w.every,
	}
	if len(w.above) > 0 {
		c.every = w.dist
	}
	for k := range p.kept { // any of them
		if p.n+c.size() <= maxSteps {
			break
		}
		p.drop(k)
	}
	if p.kept == nil {
		p.kept = make(map[target]*path)
	}
	p.kept[w.of] = c
	p.n += c.size()
	if cap(w.tail) > maxWindow/4 {
		w.tail = nil
	}
}

func (p *Paths) drop(k target) {
	if c := p.kept[k]; c != nil {
		p.n -= c.size()
		delete(p.kept, k)
	}
}

// Above returns a step of the chain of rec that is about n versions newer than the version the
// write of rec produced, or the newest one that is kept, and false when none is. rec is the record
// the last [Paths.Find] was called for.
func (p *Paths) Above(rec *undo.Record, n int) (Step, bool) {
	c := p.kept[target{id: rec.TargetID, kind: rec.TargetKind}]
	if c == nil || len(c.win) < 2 || !c.win[len(c.win)-1].is(rec) {
		return Step{}, false
	}
	if n < len(c.win) || len(c.marks) == 0 {
		return c.win[max(len(c.win)-1-n, 0)], true
	}
	up := (n - len(c.win) + 1) / c.every
	return c.marks[max(len(c.marks)-1-up, 0)], true
}
