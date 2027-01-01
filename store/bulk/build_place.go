package bulk

import (
	"bytes"
	"fmt"
	"math/bits"
	"sort"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// build_place.go — the node ids of a build that does not preserve them (rmp #4257).
//
// A node id fixes the page of the node's record, and step 3 writes the bodies in id order, so
// the ids decide which nodes share pages. A statement about one label should not read pages full
// of other nodes. So the nodes of a frequent first label (Node.Labels[0]) take their ids from
// ranges of whole record pages that hold no other label, while the input streams: no sort.
//
// Groups. Group 0 takes every node until its label has given it a page of nodes and another
// label has come too; from then on the label has a group of its own, while there are groups left
// (maxNodeGroups, fewer in a small budget). So the ids of a small graph, or of a graph with one
// label, run 1, 2, 3, … in stream order, and a rare label wastes no page.
//
// Ranges. A group opens its ranges one after the other, of 1, 2, 4, 8 and then always
// maxRangePages pages: a run that a scan can read ahead, while the last range of a group, the only
// one that can stay partly empty, is never much larger than what the group already holds. The ids
// that stay unused below the high-water go to the free-id tree, like the holes between preserved
// ids, and the engine hands them out first.
//
// Positions. The input names nodes by their position in the stream (Rel.Src), and so do the
// errors. The placement keeps the group of each node, one byte, and the size of every group at
// each block of placeBlockNodes nodes; the rest is arithmetic. This memory has a bound (room).
// When it is used up, grouping ends: the nodes that follow take one range without an end, in
// stream order. A build therefore never fails because of the grouping.

const (
	// maxNodeGroups is the largest number of groups, group 0 included.
	maxNodeGroups = 64
	// minNodeGroups is the smallest number of groups worth the memory: a budget with room for
	// fewer keeps the stream order.
	minNodeGroups = 4
	// maxRangePages is the size of a range once its group is large: 16 pages (256 KiB), the
	// longest run of the read-ahead.
	maxRangePages = 16
	// growingRanges is the number of ranges of a group before the first of maxRangePages.
	growingRanges = 4
	// nodesOwnGroup is the number of nodes of a label in group 0 that earns it a group: one page.
	nodesOwnGroup = record.NodeSlotsPerPage
	// placeBlockNodes is the number of nodes of a [placeBlock].
	placeBlockNodes = 1024
	// placeBlockCharge is the budget charge of a block: itself, its pointer, and its share of the
	// ranges it can open.
	placeBlockCharge = placeBlockNodes + 4*maxNodeGroups + 64
	// labelCountCharge is the budget charge of one counted label.
	labelCountCharge = 32
)

// groupCharge is the budget charge of a group: its spool buffer of extent bytes, its dynamic page and
// the fixed rest.
func groupCharge(extent int) int64 { return int64(extent) + pagefile.PageSize + 4<<10 }

// rangeStart returns the number of slots of a group before its range k.
func rangeStart(k int) uint64 {
	if k <= growingRanges {
		return (1<<k - 1) * record.NodeSlotsPerPage
	}
	return uint64(maxRangePages-1+maxRangePages*(k-growingRanges)) * record.NodeSlotsPerPage //nolint:gosec // G115: k > growingRanges
}

// rangeSlots returns the number of slots of range k of a group.
func rangeSlots(k int) uint64 { return record.NodeSlotsPerPage << min(k, growingRanges) }

// rangeOf returns the range of a group that holds its slot n.
func rangeOf(n uint64) int {
	page := n / record.NodeSlotsPerPage
	if page < maxRangePages-1 {
		return bits.Len64(page+1) - 1
	}
	return growingRanges + int((page-(maxRangePages-1))/maxRangePages) //nolint:gosec // G115: at most MaxNodeID / 2032
}

// nodeGroup is the nodes that share ranges.
type nodeGroup struct {
	dyn   *dynCursor // the page that takes the group's packed chains in step 1
	bases []uint64   // first id of each range from solid on
	spool spoolStream
	n     uint64 // slots taken; in group 0 the first is id 0, which names no node
	solid int    // ranges that lie one after the other from id 0: those group 0 opened alone
}

// base returns the first id of range k.
func (g *nodeGroup) base(k int) uint64 {
	if k < g.solid {
		return rangeStart(k)
	}
	return g.bases[k-g.solid]
}

// placeBlock records the groups of placeBlockNodes consecutive nodes.
type placeBlock struct {
	before [maxNodeGroups]uint32 // slots each group had taken before the block
	group  [placeBlockNodes]uint8
}

// placement assigns the node ids and translates between them and stream positions. It is owned
// by the build goroutine and is not safe for concurrent use.
type placement struct {
	acct      *memtrack.Account
	groups    []*nodeGroup
	byLabel   map[uint32]uint8 // label id (0 for a node without labels) → its own group
	counts    map[uint32]uint8 // nodes of each label in group 0, up to nodesOwnGroup
	blocks    []*placeBlock    // nodes from position solo on
	order     []uint8          // group of each range after the solid ones, in id order
	n         uint64           // nodes placed
	solo      uint64           // nodes placed before the second group
	next      uint64           // first id no range covers, once there are two groups
	tail      uint64           // first id of the range without an end
	tailFrom  uint64           // nodes placed before it
	room      int64            // budget the placement may still take
	extent    int              // bytes of an extent of the spool, and so of a group's buffer
	maxGroups int
	mixed     bool // group 0 has seen two labels
	tailed    bool
}

// newPlacement returns an empty placement that takes at most room bytes from acct. Without group
// every id is the position in the stream; ids that the input preserves never go through take.
func newPlacement(acct *memtrack.Account, room int64, group bool) *placement {
	p := &placement{acct: acct, room: room, maxGroups: 1, extent: maxSpoolExtentBytes, groups: []*nodeGroup{{n: 1}}}
	// The groups come first: extents above the smallest size only while there is room for all.
	for p.extent > minSpoolExtentBytes && room/2/groupCharge(p.extent) < maxNodeGroups {
		p.extent /= 2
	}
	if n := room / 2 / groupCharge(p.extent); group && n >= minNodeGroups {
		p.maxGroups = int(min(n, maxNodeGroups))
		p.byLabel = make(map[uint32]uint8)
		p.counts = make(map[uint32]uint8)
	}
	return p
}

// charge takes n bytes from the room and the budget; false when either has not got them.
func (p *placement) charge(n int64) bool {
	if p.room < n || p.acct.Reserve(n) != nil {
		return false
	}
	p.room -= n
	return true
}

// take places the next node of the stream, whose first label is label (0 for none): its id and
// its group.
func (p *placement) take(label uint32) (id uint64, g int, err error) {
	if !p.tailed {
		g = p.groupOf(label)
		if len(p.groups) > 1 && !p.mark(g) {
			p.tailed, p.tail, p.tailFrom, g = true, p.next, p.n, 0
		}
	}
	switch {
	case p.tailed:
		id = p.tail + p.n - p.tailFrom
	case len(p.groups) == 1:
		id = p.groups[0].n
		p.groups[0].n++
	default:
		id = p.advance(g)
	}
	if id > record.MaxNodeID {
		return 0, 0, fmt.Errorf("%w: more nodes than ids up to %d", ErrInvalidInput, uint64(record.MaxNodeID))
	}
	p.n++
	return id, g, nil
}

// advance takes the next slot of group g, opening a range when the last one is full.
func (p *placement) advance(g int) uint64 {
	gr := p.groups[g]
	k := rangeOf(gr.n)
	if k == gr.solid+len(gr.bases) {
		gr.bases = append(gr.bases, p.next)
		p.order = append(p.order, uint8(g)) //nolint:gosec // G115: below maxNodeGroups
		p.next += rangeSlots(k)
	}
	id := gr.base(k) + gr.n - rangeStart(k)
	gr.n++
	return id
}

// groupOf returns the group of the next node, which has first label label.
func (p *placement) groupOf(label uint32) int {
	if p.maxGroups == 1 {
		return 0
	}
	if g, ok := p.byLabel[label]; ok {
		return int(g)
	}
	if len(p.groups) == p.maxGroups {
		return 0
	}
	c, seen := p.counts[label]
	if !seen {
		p.mixed = p.mixed || len(p.counts) > 0
		if !p.charge(labelCountCharge) {
			return 0
		}
	}
	if c < nodesOwnGroup {
		p.counts[label] = c + 1
		return 0
	}
	if !p.mixed || !p.charge(groupCharge(p.extent)) {
		return 0
	}
	if len(p.groups) == 1 {
		g0 := p.groups[0]
		g0.solid = rangeOf(g0.n-1) + 1
		p.solo, p.next = p.n, rangeStart(g0.solid)
	}
	g := len(p.groups)
	p.groups = append(p.groups, &nodeGroup{dyn: new(dynCursor)})
	p.byLabel[label] = uint8(g) //nolint:gosec // G115: below maxNodeGroups
	return g
}

// mark records that the next node belongs to group g; false when the room for it is used up.
func (p *placement) mark(g int) bool {
	i := (p.n - p.solo) % placeBlockNodes
	if i == 0 {
		if !p.charge(placeBlockCharge) {
			return false
		}
		b := new(placeBlock)
		for j, gr := range p.groups {
			if gr.n > 1<<32-1-placeBlockNodes {
				return false
			}
			b.before[j] = uint32(gr.n)
		}
		p.blocks = append(p.blocks, b)
	}
	p.blocks[len(p.blocks)-1].group[i] = uint8(g) //nolint:gosec // G115: below maxNodeGroups
	return true
}

// id returns the id of the node at position pos of the stream (from 1); false when the stream
// had no such node.
func (p *placement) id(pos uint64) (uint64, bool) {
	i := pos - 1
	switch {
	case i >= p.n: // also position 0
		return 0, false
	case len(p.groups) == 1 || i < p.solo:
		return pos, true
	case p.tailed && i >= p.tailFrom:
		return p.tail + i - p.tailFrom, true
	}
	i -= p.solo
	b := p.blocks[i/placeBlockNodes]
	i %= placeBlockNodes
	g := b.group[i]
	n := uint64(b.before[g]) + uint64(bytes.Count(b.group[:i], []byte{g})) //nolint:gosec // G115: a count
	k := rangeOf(n)
	gr := p.groups[g]
	return gr.base(k) + n - rangeStart(k), true
}

// position returns the position in the stream of the node with id id, which take has returned. It
// walks the ranges: it serves the errors only.
func (p *placement) position(id uint64) uint64 {
	if p.tailed && id >= p.tail {
		return p.tailFrom + id - p.tail + 1
	}
	c := segmentCursor{p: p}
	s, ok := c.next()
	for ok && id >= s.base+s.size {
		s, ok = c.next()
	}
	n := s.start + id - s.base // the node's slot in its group
	if s.group == 0 && (len(p.groups) == 1 || n <= p.solo) {
		return n
	}
	// The last block before which the group had not passed the slot holds the node.
	at := sort.Search(len(p.blocks), func(i int) bool { return uint64(p.blocks[i].before[s.group]) > n }) - 1
	b := p.blocks[at]
	left := n - uint64(b.before[s.group])
	for i, g := range &b.group {
		if int(g) != s.group {
			continue
		}
		if left == 0 {
			return p.solo + uint64(at)*placeBlockNodes + uint64(i) + 1 //nolint:gosec // G115: indexes
		}
		left--
	}
	return 0 // no node has this id
}

// segment is a run of ids of one group: [base, base+used) are taken, id 0 included, and
// [base+used, base+size) are free. start is the slot of the group at base.
type segment struct {
	base, used, size, start uint64
	group                   int
}

// segmentCursor walks the segments of a placement in id order. In each group the nodes lie in
// the order of the stream.
type segmentCursor struct {
	p      *placement
	ranges [maxNodeGroups]int // ranges of each group already walked
	i      int
}

// next returns the next segment.
func (c *segmentCursor) next() (segment, bool) {
	p, i := c.p, c.i
	c.i++
	switch {
	case i == 0 && len(p.groups) == 1:
		return segment{used: p.groups[0].n, size: p.groups[0].n}, true
	case i == 0:
		g0 := p.groups[0]
		c.ranges[0] = g0.solid
		size := rangeStart(g0.solid)
		return segment{used: min(g0.n, size), size: size}, true
	case i <= len(p.order):
		g := int(p.order[i-1])
		k := c.ranges[g]
		c.ranges[g]++
		gr := p.groups[g]
		s := segment{group: g, base: gr.base(k), size: rangeSlots(k), start: rangeStart(k)}
		s.used = min(gr.n-s.start, s.size)
		return s, true
	case i == len(p.order)+1 && p.tailed:
		n := p.n - p.tailFrom
		return segment{base: p.tail, used: n, size: n, start: p.groups[0].n}, true
	}
	return segment{}, false
}

// finishIDs feeds the free ids of the placement to the index stream and returns the id
// high-water: one above the last id taken.
func (b *builder) finishIDs() (uint64, error) {
	c := segmentCursor{p: b.place}
	s, _ := c.next()
	for {
		following, ok := c.next()
		if !ok {
			return s.base + s.used, nil
		}
		if err := b.addFreeRange(&b.freeNode, s.base+s.used, s.base+s.size); err != nil {
			return 0, err
		}
		s = following
	}
}

// inputNodeID returns the id by which the input names the node with id id: its position in the
// stream, or the id itself when the build preserves ids.
func (b *builder) inputNodeID(id uint64) uint64 {
	if b.cfg.preserveIDs {
		return id
	}
	return b.place.position(id)
}
