// Package readahead reads ahead the pages of nodes whose ids an operation knows before it reads
// them: the candidates of a label scan, the neighbours of an expansion (rmp #4227, #4228).
//
// A node lies on two pages, that of its slot and that of the dynamic run of its body. When the
// operation comes to a node with an absent page, [Nodes] looks which pages the next ids need, and
// reads those that are neighbours of it with one read (store/pagecache, run.go), in the goroutine
// of the operation. Every page passes its checksum there.
//
// # When it reads ahead
//
// Not while the store fits in the page cache: until the cache has evicted a page, an operation
// asks for nothing but that ([Source.Crowded]). After that an operation looks at the pages it
// comes to, and starts only when it finds one absent. An operation that finds many pages
// resident one after the other goes back to looking.
//
// # How far
//
// One page at first, twice as many each time, and never more than maxDepth pages. An operation that
// stops early, as one under a LIMIT does, therefore leaves at most that many pages read in vain,
// however many ids it knew.
//
// # Hints
//
// Pages that are no neighbours need a read each. On a medium that answers slowly the reads are
// then given to the goroutines of the prefetcher ([pagecache.Ring.Prefetch]), some at a time. Where
// a read takes no longer than it takes to wake a goroutine (slowRead) that would only cost
// processor time, and the operation reads each page when it comes to it.
package readahead

import (
	"context"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	// Cap is the number of ids a [Nodes] holds at once.
	Cap = 512
	// maxDepth bounds the pages of one kind read ahead and not yet reached: half a ring of 16
	// frames, so that none is recycled before it is reached. It is the most that one read of
	// neighbours takes (store/pagecache, runPages).
	maxDepth = 8
	// idlePages is the number of pages found resident in a row that ends the read-ahead.
	idlePages = 64
	// slowRead is the time of a read of one page from which on a hint is worth its cost: a
	// hand-over between goroutines costs 5 to 10 µs of processor time.
	slowRead = 50 * time.Microsecond
	// loneReads is the number of slow reads in a row, each of a page without a neighbour, after
	// which the pages are hinted, and nearHints the number of neighbours hinted in a row after
	// which they are read together again.
	loneReads = 4
	nearHints = 8
	// maxSpans is the number of runs of neighbours that are followed at once: the nodes of one
	// operation may take turns between places, as those that grew and moved and those that did not.
	maxSpans = 4
	// trust is the most by which the pages that were read after they had been read ahead may
	// outnumber those that were not, and distrust the least by which the others must to end the
	// read-ahead.
	trust    = 3
	distrust = -4
	// confirmations is the number of watched nodes whose pages must have been read before
	// an expansion reads ahead, and watchTries the times a watched node is looked at.
	confirmations = 2
	watchTries    = 64
	// watchMisses is the number of watched nodes in a row that were not read which ends the
	// watch: the far nodes are not read, or much later.
	watchMisses = 8
	// watchEvery is the number of nodes of one slot page between two that are watched.
	watchEvery = 8

	// nodesPerPage is the estimate of [Source.Small]: 1 KiB for each node.
	nodesPerPage = 16
	// smallShare is the part of the cache, one in smallShare, that a small scan may fill
	// (PostgreSQL gives a sequential scan a ring above a quarter of its buffers).
	smallShare = 4
)

var (
	peek      = readseam.Func[func(*pagecache.Pager, pagefile.FileKind, uint64, int, []uint64) (bool, bool)](readseam.PagePeek)
	pageRun   = readseam.Func[func(context.Context, *pagecache.Ring, pagefile.FileKind, uint64, uint8)](readseam.PageRun)
	pageUse   = readseam.Func[func(*pagecache.Pager, pagefile.FileKind, uint64) (bool, bool)](readseam.PageUse)
	cacheFull = readseam.Func[func(*pagecache.Evictor) (bool, uint32)](readseam.CacheFull)
)

// LabelCounter returns the number of nodes that carry label at s, and false when it is not known.
type LabelCounter func(ctx context.Context, s mvcc.Snapshot, label uint32) (int64, bool)

// Source is the read-ahead of one store. It is safe for concurrent use. A nil Source never
// reads ahead.
type Source struct {
	pager  *pagecache.Pager
	ev     *pagecache.Evictor
	pf     *pagecache.Prefetcher
	labels LabelCounter

	noRings, noHints atomic.Bool // set by tests alone
}

// NewSource returns the read-ahead over the page cache of p and ev with the prefetcher pf, or nil
// when one of them is missing. labels may be nil.
func NewSource(p *pagecache.Pager, ev *pagecache.Evictor, pf *pagecache.Prefetcher, labels LabelCounter) *Source {
	if p == nil || ev == nil || pf == nil {
		return nil
	}
	return &Source{pager: p, ev: ev, pf: pf, labels: labels}
}

// SwitchForTest turns the rings of label scans and the hints of all operations on or off, so that
// a test or a benchmark can compare a store with and without them. Both are on in a new Source.
// Operations that run already may keep what they had.
func (s *Source) SwitchForTest(rings, hints bool) {
	s.noRings.Store(!rings)
	s.noHints.Store(!hints)
}

// Crowded reports whether the page cache has had to evict pages. It costs two atomic loads.
func (s *Source) Crowded() bool {
	if s == nil {
		return false
	}
	full, _ := cacheFull(s.ev)
	return full
}

// ScanRing returns the ring for a scan of the nodes that carry every one of labels at snap, or
// nil when the scan is small: its pages may then stay in the cache like those of any other read,
// for a small label that is scanned often would not become resident in a ring.
func (s *Source) ScanRing(ctx context.Context, snap mvcc.Snapshot, labels []uint32) *pagecache.Ring {
	if s.noRings.Load() {
		return nil
	}
	if s.labels != nil {
		_, frames := cacheFull(s.ev)
		for _, l := range labels {
			if n, ok := s.labels(ctx, snap, l); ok && n/nodesPerPage <= int64(frames/smallShare) {
				return nil
			}
		}
	}
	return s.ring()
}

// ring returns a new ring, or nil when none can be made: the operation then goes on without.
func (s *Source) ring() *pagecache.Ring {
	r, err := pagecache.NewRing(&pagecache.RingConfig{
		Pager: s.pager, Evictor: s.ev, Strategy: pagecache.BulkRead, Prefetcher: s.pf,
	})
	if err != nil {
		return nil
	}
	return r
}

// span is a run of neighbouring pages: bit i of pages is for page first+i.
type span struct {
	first uint64
	pages uint8
}

// Nodes is the read-ahead of one operation: a queue of the ids of the nodes that it is about to
// read, in that order. While [Nodes.Active], the operation puts in the ids it knows
// ([Nodes.Push]) and takes out the one that it reads next ([Nodes.Pop]), which moves the hints
// on. While it is not, the operation reads its ids directly and shows them to [Nodes.Missed] or
// [Nodes.Watch]. Ids left in the queue when it becomes inactive are still to be taken out.
//
// Nodes is owned by the goroutine of its operation. The zero value reads nothing ahead; it takes
// memory for the queue only when it becomes active. Close ends it.
type Nodes struct {
	src  *Source
	ring *pagecache.Ring // nil until active, unless the operation gave one
	// slots is a ring of its own for slot pages, each of which is needed for as long as many
	// body pages.
	slots *pagecache.Ring
	q     *queue

	// Positions in the sequence of all ids put in: [head, tail) are in the queue. The slot
	// pages of the ids below slotAt and the run pages of those below bodyAt were looked at.
	head, tail     uint64
	slotAt, bodyAt uint64
	// slotWin and bodyWin are the pages that the next read of neighbours may span, and lone
	// the slow reads of a page without a neighbour in a row.
	slotWin, bodyWin int
	lone             int

	// The rest down to near is of the hints, which are given while hinting.
	// marks are the positions of the ids for which a page was hinted, and marked those of the
	// pages that hold bodies, 0 for a slot page.
	marks  [maxDepth]uint64
	marked [maxDepth]uint64
	nmarks int
	depth  int // the most marks at present
	max    int

	slotPage, bodyPage uint64 // looked at last; page 0 holds no record
	near               int    // neighbours hinted in a row

	idle int // pages found resident since the last read or hint

	// An operation that only gives its nodes away ([Nodes.Watch]) goes on to ask whether they are
	// read: spans are the body pages of the last read, those of ids below bodyAt; given is the
	// position of the first id whose reader has not had its turn, and balance the pages found
	// read less those found unread.
	spans   [maxSpans]span
	given   uint64
	balance int
	doubt   bool

	seen uint64 // slot page looked at last while not active

	watched  uint64 // id of a node with an absent page, plus 1; 0: none
	tries    int
	hits     int
	misses   int
	skipped  int
	slotGone bool // the absent page of watched was that of its slot

	active  bool
	hinting bool
	bodies  bool // the operation reads the bodies of the nodes, not their slots alone

	slot [record.NodeSlotWords]uint64 // scratch of body
}

// queue holds the ids of a [Nodes], each with a value of the operation, at their positions modulo Cap.
type queue struct{ ids, values [Cap]uint64 }

// queues holds queues between operations: ephemeral memory without logical state.
var queues = sync.Pool{New: func() any { return new(queue) }}

// Nodes returns the read-ahead of an operation that reads through ring r, or through no ring when
// r is nil. Closing it closes r. s may be nil.
func (s *Source) Nodes(r *pagecache.Ring) Nodes {
	if s == nil || s.noHints.Load() {
		return Nodes{ring: r}
	}
	return Nodes{src: s, ring: r}
}

// ShareRing makes the slot pages go through the ring that the operation gave, not one of their own.
// It is for an operation that never puts in ids of more than one slot page at a time.
func (n *Nodes) ShareRing() { n.slots = n.ring }

// Given is told that the reader of the nodes has had its turn with all that were taken out.
func (n *Nodes) Given() { n.given = n.head }

// Active reports whether the operation is to put the ids it knows into the queue.
func (n *Nodes) Active() bool { return n.active }

// Len returns the number of ids in the queue.
func (n *Nodes) Len() int { return int(n.tail - n.head) } //nolint:gosec // G115: at most Cap

// Free returns the number of ids the queue has room for.
func (n *Nodes) Free() int { return Cap - n.Len() }

// Push puts id into the queue, which must be active and have room, with a value that [Nodes.Pop]
// gives back.
func (n *Nodes) Push(id, value uint64) {
	n.q.ids[n.tail%Cap], n.q.values[n.tail%Cap] = id, value
	n.tail++
}

// Pop takes the next id out of the queue, which must hold one, with its value. While active it
// first makes the pages of that node resident, and those of the nodes behind it as far as they are
// neighbours; this waits for the read, or for ctx, as the read of the node would. A failure is left
// to that read.
func (n *Nodes) Pop(ctx context.Context) (id, value uint64) {
	at := n.head
	if n.active && !n.hinting && (at >= n.slotAt || n.bodies && at >= n.bodyAt) {
		n.cover(ctx)
	}
	n.head++
	if n.active && n.hinting {
		n.step()
	}
	return n.q.ids[at%Cap], n.q.values[at%Cap]
}

// Ready reports whether the pages of the next id were looked at, or the queue is empty.
func (n *Nodes) Ready() bool {
	at := n.slotAt
	if n.bodies {
		at = min(at, n.bodyAt)
	}
	return n.head == n.tail || at > n.head
}

// Missed is told of the next id by an operation that will read its body now. It becomes active
// when a page of that node is absent.
func (n *Nodes) Missed(id uint64) {
	if n.src == nil || n.active {
		return
	}
	page, _, ok := record.NodeLocation(id)
	if !ok || page == n.seen {
		return
	}
	n.seen = page
	if slot, body := n.absent(id); slot || body {
		n.activate(true)
		n.doubt = false
	}
}

// Watch is told of a node that the operation gives away, to a reader that may read it or not. It
// becomes active when nodes whose pages were absent have been read by the time of a later call.
// The body pages are read ahead only if the bodies were read too.
func (n *Nodes) Watch(id uint64) {
	if n.src == nil || n.active {
		return
	}
	if n.watched != 0 {
		read, body := n.wasRead()
		if !read {
			n.tries++
			if n.tries < watchTries {
				return
			}
			n.hits = 0
			n.misses++
			if n.misses >= watchMisses {
				n.Disable()
				return
			}
		} else {
			n.misses = 0
			n.hits++
			if n.hits >= confirmations {
				n.activate(body)
				return
			}
		}
		n.watched = 0
	}
	page, _, ok := record.NodeLocation(id)
	if !ok {
		return
	}
	if page == n.seen && n.skipped < watchEvery {
		n.skipped++
		return
	}
	n.seen, n.skipped = page, 0
	if slot, body := n.absent(id); slot || body {
		n.watched, n.slotGone, n.tries = id+1, slot, 0
	}
}

// Watching reports whether a node waits to be read.
func (n *Nodes) Watching() bool { return n.watched != 0 }

// wasRead reports whether the absent page of the watched node is there now, and whether its body
// is.
func (n *Nodes) wasRead() (read, body bool) {
	slot, gone := n.absent(n.watched - 1)
	if n.slotGone {
		return !slot, !slot && !gone
	}
	return !slot && !gone, true
}

// activate starts the read-ahead with the next id put in.
func (n *Nodes) activate(bodies bool) {
	if n.ring == nil {
		n.ring = n.src.ring()
	}
	if n.ring == nil || n.ring.Len() < 2 {
		n.src = nil // no room for a page that is not read yet
		return
	}
	if n.slots == nil {
		if n.slots = n.src.ring(); n.slots == nil {
			n.src = nil
			return
		}
	}
	if n.q == nil {
		n.q, _ = queues.Get().(*queue)
	}
	n.active, n.hinting, n.bodies = true, false, bodies
	n.slotAt, n.bodyAt, n.slotWin, n.bodyWin = n.tail, n.tail, 1, 1
	n.max, n.idle, n.lone = min(maxDepth, n.ring.Len()/2), 0, 0
	n.watched, n.hits, n.balance, n.doubt = 0, 0, 0, true
	n.spans = [maxSpans]span{}
}

// Disable ends the read-ahead for good. Ids in the queue stay there.
func (n *Nodes) Disable() { n.src, n.active, n.watched = nil, false, 0 }

// Close ends the read-ahead: hints that wait are dropped, and the ring is closed. It is
// idempotent.
func (n *Nodes) Close() {
	for _, r := range [...]*pagecache.Ring{n.ring, n.slots} {
		if r != nil {
			r.Close()
		}
	}
	if n.q != nil {
		queues.Put(n.q)
	}
	*n = Nodes{}
}

// absent reports whether the slot page of node id is absent, and, when it is not, whether the
// page of its run is. What cannot be told without waiting counts as resident.
func (n *Nodes) absent(id uint64) (slot, body bool) {
	page, _, ok := record.NodeLocation(id)
	if !ok {
		return false, false
	}
	if !n.resident(pagefile.FileKindNodes, page) {
		return true, false
	}
	run, _ := n.run(id)
	return false, run != 0 && !n.resident(pagefile.FileKindProps, run)
}

func (n *Nodes) resident(k pagefile.FileKind, page uint64) bool {
	ok, _ := peek(n.src.pager, k, page, 0, nil)
	return ok
}

// run returns the page of the run of the newest version of node id, 0 when it has none. known is
// false when the slot cannot be read at once.
func (n *Nodes) run(id uint64) (page uint64, known bool) {
	slotPage, slot, ok := record.NodeLocation(id)
	if !ok {
		return 0, true
	}
	if _, ok := peek(n.src.pager, pagefile.FileKindNodes, slotPage, record.NodeSlotOffset(slot)/8, n.slot[:]); !ok {
		return 0, false
	}
	s, err := record.DecodeNodeSlot(&n.slot)
	if err != nil || s.Header.Flags&record.FlagHasDyn == 0 {
		return 0, true // the read of the node reports the damage
	}
	return s.DynRef.Page(), true
}

// cover looks at the pages of the next id, and at those of the ids behind it as far as they are
// neighbours, and reads the absent ones.
func (n *Nodes) cover(ctx context.Context) {
	n.slotAt = max(n.slotAt, n.head)
	if !n.bodies {
		n.coverSlots(ctx)
	} else {
		n.bodyAt = max(n.bodyAt, n.head)
		if n.doubt && !n.useful() {
			n.active, n.seen = false, 0
			return
		}
		n.coverBodies(ctx)
	}
	if n.idle >= idlePages {
		n.active, n.seen = false, 0
	}
}

// coverSlots reads the slot pages from that of the id at slotAt on.
func (n *Nodes) coverSlots(ctx context.Context) {
	var s span
	for ; n.slotAt < n.tail; n.slotAt++ {
		page, _, _ := record.NodeLocation(n.q.ids[n.slotAt%Cap]) // 0 for no node
		if page == 0 {
			continue
		}
		if s.first == 0 {
			s.first = page
		}
		if page-s.first >= uint64(n.slotWin) { //nolint:gosec // G115: positive; a smaller page wraps
			break
		}
		s.pages |= 1 << (page - s.first)
	}
	if s.pages != 0 && n.read(ctx, n.slots, pagefile.FileKindNodes, s) {
		n.slotWin = min(2*n.slotWin, n.max)
	}
}

// coverBodies reads the body pages from that of the id at bodyAt on, bodyWin of them at most.
func (n *Nodes) coverBodies(ctx context.Context) {
	n.spans = [maxSpans]span{}
	pages, spans, last := 0, 0, uint64(0)
	start := n.bodyAt
	for ; n.bodyAt < n.tail; n.bodyAt++ {
		if n.bodyAt == n.slotAt {
			n.coverSlots(ctx)
			if n.bodyAt == n.slotAt { // no more slot pages
				break
			}
		}
		page, known := n.run(n.q.ids[n.bodyAt%Cap])
		if !known {
			break // the slot page is latched, or could not be read
		}
		if page == 0 || page == last {
			continue
		}
		at := 0
		for at < spans && page-n.spans[at].first >= maxDepth { // a smaller page wraps
			at++
		}
		if at < spans && n.spans[at].pages&(1<<(page-n.spans[at].first)) != 0 {
			last = page
			continue
		}
		if pages == n.bodyWin || at == maxSpans {
			break
		}
		if at == spans {
			n.spans[at].first = page
			spans++
		}
		n.spans[at].pages |= 1 << (page - n.spans[at].first)
		pages++
		last = page
	}
	n.bodyAt = max(n.bodyAt, start+1)
	if pages == 0 {
		return
	}
	began := time.Now()
	read, lone := 0, true
	for i := range n.spans[:spans] {
		lone = lone && n.spans[i].pages == 1
		if n.read(ctx, n.ring, pagefile.FileKindProps, n.spans[i]) {
			read++
		}
	}
	if read == 0 {
		return
	}
	n.lone++
	if n.bodyWin == 1 || !lone || time.Since(began) < time.Duration(read)*slowRead {
		n.lone = 0
	}
	if n.lone >= loneReads {
		n.hinting = true
		n.slotPage, n.bodyPage, n.depth, n.nmarks, n.near = 0, 0, 1, 0, 0
	}
	n.bodyWin = min(2*n.bodyWin, n.max)
}

// read reads the absent pages of s, of file k, at once, and reports whether there was one.
func (n *Nodes) read(ctx context.Context, r *pagecache.Ring, k pagefile.FileKind, s span) bool {
	absent := s.pages
	for m := s.pages; m != 0; m &= m - 1 {
		if i := bits.TrailingZeros8(m); n.resident(k, s.first+uint64(i)) { //nolint:gosec // G115: 0 to 7
			absent &^= 1 << i
		}
	}
	if absent == 0 {
		n.idle += bits.OnesCount8(s.pages)
		return false
	}
	n.idle = 0
	pageRun(ctx, r, k, s.first, absent)
	return true
}

// useful reports whether the body pages read ahead are worth it: whether most of them are read
// once the reader of their nodes has had its turn.
func (n *Nodes) useful() bool {
	if n.given >= n.bodyAt {
		for _, s := range n.spans {
			for m := s.pages; m != 0; m &= m - 1 {
				n.judge(s.first + uint64(bits.TrailingZeros8(m))) //nolint:gosec // G115: 0 to 7
			}
		}
	}
	return n.balance > distrust
}

// judge puts body page, whose nodes were given to their reader, on the balance.
func (n *Nodes) judge(page uint64) {
	switch used, resident := pageUse(n.src.pager, pagefile.FileKindProps, page); {
	case !resident:
	case used:
		n.balance = min(n.balance+1, trust)
	default:
		n.balance--
	}
}

// step hints pages for the ids in the queue until depth of them are not reached yet.
func (n *Nodes) step() {
	kept := 0
	for i, at := range n.marks[:n.nmarks] {
		if at >= n.head {
			n.marks[kept], n.marked[kept] = at, n.marked[i]
			kept++
		} else if page := n.marked[i]; n.doubt && page != 0 && at < n.given {
			n.judge(page)
		}
	}
	if kept < n.nmarks {
		n.nmarks, n.depth = kept, min(2*n.depth, n.max)
	}
	n.slotAt, n.bodyAt = max(n.slotAt, n.head), max(n.bodyAt, n.head)
	for n.nmarks < n.depth {
		if n.bodies && n.bodyAt < n.slotAt {
			// Nearer than the next slot page. Unknown: the slot page is being read.
			if page, known := n.run(n.q.ids[n.bodyAt%Cap]); known {
				n.bodyAt++
				n.hint(pagefile.FileKindProps, page, &n.bodyPage, n.bodyAt-1)
				continue
			}
		}
		if n.slotAt == n.tail {
			break
		}
		page, _, _ := record.NodeLocation(n.q.ids[n.slotAt%Cap]) // 0 for no node
		n.slotAt++
		n.hint(pagefile.FileKindNodes, page, &n.slotPage, n.slotAt-1)
	}
	if n.idle >= idlePages || n.balance <= distrust {
		n.active, n.seen = false, 0
	}
}

// hint asks for page of file k, which the node at position at needs, when it is absent and is not
// last, the page looked at before.
func (n *Nodes) hint(k pagefile.FileKind, page uint64, last *uint64, at uint64) {
	if page == 0 || page == *last {
		return
	}
	n.near++
	if page != *last+1 {
		n.near = 0
	}
	if n.near >= nearHints {
		n.hinting, n.lone = false, 0
	}
	*last = page
	if n.resident(k, page) {
		n.idle++
		return
	}
	n.idle = 0
	if n.ring.Prefetch(k, page, 1) {
		n.marks[n.nmarks], n.marked[n.nmarks] = at, 0
		if k == pagefile.FileKindProps {
			n.marked[n.nmarks] = page
		}
		n.nmarks++
	}
}
