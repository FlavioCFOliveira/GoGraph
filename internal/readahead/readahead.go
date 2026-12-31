// Package readahead reads ahead the pages of nodes whose ids an operation knows before it reads
// them: the candidates of a label scan, the neighbours of an expansion (rmp #4227, #4228).
//
// A node lies on two pages, that of its slot and that of the dynamic run of its body. [Nodes]
// hints the slot pages of the next ids to the prefetcher of the store and, when a slot page has
// arrived, the pages of the runs that its slots name. The hints are those of
// [pagecache.Ring.Prefetch]: advisory, bounded, read by the goroutines of the prefetcher into the
// frames of a ring, and every page passes its checksum there.
//
// # When it hints
//
// Not while the store fits in the page cache: until the cache has evicted a page, an operation
// asks for nothing but that ([Source.Crowded]). After that an operation looks at the pages it
// comes to, and starts to hint only when it finds one absent. Only absent pages are hinted, and
// an operation that finds many pages resident one after the other goes back to looking.
//
// # How far
//
// One page at first, twice as many each time the operation reaches a page hinted for it, and
// never more than maxDepth pages that it has not reached. An operation that stops early, as one
// under a LIMIT does, therefore leaves at most that many pages read in vain, however many ids it
// knew.
package readahead

import (
	"context"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	// Cap is the number of ids a [Nodes] holds at once.
	Cap = 512
	// maxDepth bounds the pages hinted and not yet reached: half a ring of 16 frames, so that
	// no hinted page is recycled before it is reached.
	maxDepth = 8
	// idlePages is the number of pages found resident in a row that ends the hints.
	idlePages = 64
	// confirmations is the number of watched nodes whose pages must have been read before
	// an expansion hints, and watchTries the times a watched node is looked at.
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
	ids  *[Cap]uint64

	// Positions in the sequence of all ids put in: [head, tail) are in the queue. The slot
	// pages of the ids below slotAt and the run pages of those below bodyAt were looked at.
	head, tail     uint64
	slotAt, bodyAt uint64
	// marks are the positions of the ids for which a page was hinted.
	marks  [maxDepth]uint64
	nmarks int
	depth  int // the most marks at present
	max    int

	slotPage, bodyPage uint64 // looked at last; page 0 holds no record
	idle               int    // pages found resident since the last hint
	seen               uint64 // slot page looked at last while not active

	watched  uint64 // id of a node with an absent page, plus 1; 0: none
	tries    int
	hits     int
	misses   int
	skipped  int
	slotGone bool // the absent page of watched was that of its slot

	active bool
	bodies bool // the operation reads the bodies of the nodes, not their slots alone

	slot [record.NodeSlotWords]uint64 // scratch of body
}

// Nodes returns the read-ahead of an operation that reads through ring r, or through no ring when
// r is nil. Closing it closes r. s may be nil.
func (s *Source) Nodes(r *pagecache.Ring) Nodes {
	if s == nil || s.noHints.Load() {
		return Nodes{ring: r}
	}
	return Nodes{src: s, ring: r}
}

// Active reports whether the operation is to put the ids it knows into the queue.
func (n *Nodes) Active() bool { return n.active }

// Len returns the number of ids in the queue.
func (n *Nodes) Len() int { return int(n.tail - n.head) } //nolint:gosec // G115: at most Cap

// Free returns the number of ids the queue has room for.
func (n *Nodes) Free() int { return Cap - n.Len() }

// Head returns the position of the next id to take out.
func (n *Nodes) Head() uint64 { return n.head }

// Tail returns the position of the next id to put in.
func (n *Nodes) Tail() uint64 { return n.tail }

// Push puts id into the queue, which must be active and have room.
func (n *Nodes) Push(id uint64) {
	n.ids[n.tail%Cap] = id
	n.tail++
}

// Pop takes the next id out of the queue, which must hold one, and hints the pages of those
// behind it.
func (n *Nodes) Pop() uint64 {
	id := n.ids[n.head%Cap]
	n.head++
	if n.active {
		n.step()
	}
	return id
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
	}
}

// Watch is told of a node that the operation gives away, to a reader that may read it or not. It
// becomes active when nodes whose pages were absent have been read by the time of a later call.
// The body pages are hinted only if the bodies were read too.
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

// activate starts the hints with the next id taken out.
func (n *Nodes) activate(bodies bool) {
	if n.ring == nil {
		n.ring = n.src.ring()
	}
	if n.ring == nil || n.ring.Len() < 2 {
		n.src = nil // no room for a page that is not read yet
		return
	}
	if n.ids == nil {
		n.ids = new([Cap]uint64)
	}
	n.active, n.bodies = true, bodies
	n.slotAt, n.bodyAt, n.slotPage, n.bodyPage = n.tail, n.tail, 0, 0
	n.depth, n.max, n.nmarks, n.idle = 1, min(maxDepth, n.ring.Len()/2), 0, 0
	n.watched, n.hits = 0, 0
}

// Disable ends the hints for good. Ids in the queue stay there.
func (n *Nodes) Disable() { n.src, n.active, n.watched = nil, false, 0 }

// Close ends the read-ahead: hints that wait are dropped, and the ring is closed. It is
// idempotent.
func (n *Nodes) Close() {
	if n.ring != nil {
		n.ring.Close()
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

// step hints pages for the ids in the queue until depth of them are not reached yet.
func (n *Nodes) step() {
	kept := 0
	for _, at := range n.marks[:n.nmarks] {
		if at >= n.head {
			n.marks[kept] = at
			kept++
		}
	}
	if kept < n.nmarks {
		n.nmarks, n.depth = kept, min(2*n.depth, n.max)
	}
	n.slotAt, n.bodyAt = max(n.slotAt, n.head), max(n.bodyAt, n.head)
	for n.nmarks < n.depth {
		if n.bodies && n.bodyAt < n.slotAt {
			// Nearer than the next slot page. Unknown: the slot page is being read.
			if page, known := n.run(n.ids[n.bodyAt%Cap]); known {
				n.bodyAt++
				n.hint(pagefile.FileKindProps, page, &n.bodyPage, n.bodyAt-1)
				continue
			}
		}
		if n.slotAt == n.tail {
			break
		}
		page, _, _ := record.NodeLocation(n.ids[n.slotAt%Cap]) // 0 for no node
		n.slotAt++
		n.hint(pagefile.FileKindNodes, page, &n.slotPage, n.slotAt-1)
	}
	if n.idle >= idlePages {
		n.active, n.seen = false, 0
	}
}

// hint asks for page of file k, which the node at position at needs, when it is absent and is not
// last, the page looked at before.
func (n *Nodes) hint(k pagefile.FileKind, page uint64, last *uint64, at uint64) {
	if page == 0 || page == *last {
		return
	}
	*last = page
	if n.resident(k, page) {
		n.idle++
		return
	}
	n.idle = 0
	if n.ring.Prefetch(k, page, 1) {
		n.marks[n.nmarks] = at
		n.nmarks++
	}
}
