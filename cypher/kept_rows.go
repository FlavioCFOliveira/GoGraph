package cypher

// kept_rows.go — the inner rows of a join are read once for each hub (rmp #4143).
//
//	MATCH (s)<-[:AWARDED_TO]-(:Contract)-[:AWARDED_BY]->(b) WITH s, b, … MATCH (b)<-[:AWARDED_BY]-(other)
//
// The second MATCH runs for each row before it, and the same b comes back with every s, so the
// relationships of a hub were walked, and its neighbours read, again and again. [keptRows] stands
// over the part of the inner plan that depends on b alone ([keptPartOf]), keeps the rows of that
// part for each b, and gives them again.
//
// # Why the rows are the same
//
// The part is made of hops and of filters that give one answer for one row, its only input is the
// node b, and the statement reads one snapshot and writes nothing. What it gives for b is then the
// same each time, in the same order. The columns before the part belong to the outer row; only
// those that the part adds are kept. Nothing is kept of a run that ended early or with an error,
// and the part is never run further than its reader asks.
//
// # The nodes of the rows
//
// A filter above reads properties of the kept nodes, which costs more than the walk. The reads of
// the statement keep the nodes of the present row ([nodeReads]). When the rows of a hub are given
// from memory for the first time, the operator copies from there the nodes that were read, and from
// then on it hands them back with the rows. A hub that comes once costs no copy of a node.
//
// # Memory
//
// All of it is [memtrack.Spare]: bounded, charged to the statement, and given up when the statement
// needs memory for something else. Without it the part runs as if nothing was ever kept.

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

// The bounds of what one statement keeps, and the sizes that it is charged.
const (
	// keptRowsMax is the most of all joins of a statement together, and keptRowsShare the part of
	// the memory limit of the statement that is the most when that is less.
	keptRowsMax   = 64 << 20
	keptRowsShare = 4

	keptSlotBytes  = 24 // a [keptSlot]
	keptCellBytes  = 24 // a cell with the number behind it
	keptBlockBytes = 16 // a [keptBlock]
	// The chunks of numbers grow from the first length to the second; a longer run has its own.
	keptChunkMin = 32
	keptChunkMax = 8192
	keptSlotsMin = 16 // a power of two
)

// keptMode says where the rows of the present outer row come from.
type keptMode uint8

const (
	keptPass   keptMode = iota // from the part, and they are not kept
	keptRecord                 // from the part, and they are kept at the end
	keptReplay                 // from memory
	keptEnd                    // there are no more from memory, and the part was not started
)

// keptKind is what a column that the part adds holds. It is the same in all rows, because the
// columns are those of hops: the start, the relationship, the end and the direction of each.
type keptKind uint8

const (
	keptHub  keptKind = iota // the hub: the start of the lowest hop
	keptNull                 // a relationship that nothing reads
	keptInt                  // an id
	keptBool
)

// keptSlot says where the rows of a hub are: a place in the table of the hubs, free when chunk is
// 0. It holds no pointer, like the numbers of a run, so that a hub that comes once costs little.
type keptSlot struct {
	hub   uint64
	chunk uint32 // counted from 1
	at    uint32 // the first number in the chunk
	rows  uint32
	again uint32 // the [keptAgain] of the hub counted from 1, 0 until the hub comes again
}

// keptAgain is what a run has from the second time on: its cells as values, and the nodes of its
// rows that an expression has read.
type keptAgain struct {
	nums   []uint64
	cells  []expr.Value // for each number, nil until its row is given; nil without the memory
	blocks []keptBlock  // for each row and each of the columns nodes; nil without the memory
	props  []byte
	labels []uint32
	rows   int
}

// keptBlock says where the property block and the labels of a node are. size is keptUnread for a
// node that nothing has read yet.
type keptBlock struct{ props, size, labels, count uint32 }

const keptUnread = math.MaxUint32

// propBlock is the property block under a cursor.
var propBlock = readseam.Func[func(*kernel.PropertyCursor) ([]byte, bool)](readseam.PropBlock)

// keptRows is a pipeline operator that gives the rows of part, and gives them from memory when
// part has run for the same node before. It is driven by one goroutine; only giveUp may be called
// by another.
type keptRows struct {
	part  exec.Operator
	src   exec.PagedSource
	reads *nodeReads
	plan  *keptPart // its leaf holds the outer row
	mem   *memtrack.Spare

	ctx    context.Context //nolint:containedctx // of the present Init
	snap   mvcc.Snapshot
	outer  exec.Row
	hub    uint64
	kinds  []keptKind // of the columns that part adds, nil until its first row
	stored []int      // those of them whose numbers are kept
	nodes  []int      // the places in stored of the nodes whose properties are read
	mode   keptMode
	whole  bool // the run that nums ends with has all rows of hub, and no slot yet
	noMore bool // no room for another node

	// nums is the chunk that is filled, and start where the run of hub begins in it.
	nums  []uint64
	start int

	cur     *keptAgain
	next    int // the row of cur to give
	out     []expr.Value
	version nodeseam.Version

	kept, given uint64 // runs, for the metrics

	mu     sync.Mutex // guards what follows
	slots  []keptSlot
	hubs   int
	chunks [][]uint64
	again  []*keptAgain
	held   int64 // charged to mem
	full   bool  // no more runs are kept
}

// newKeptRows returns the operator over part, which was built for plan.
func newKeptRows(part exec.Operator, plan *keptPart, src exec.PagedSource, reads *nodeReads, mem *memtrack.Spare) *keptRows {
	op := &keptRows{part: part, plan: plan, src: src, reads: reads, mem: mem}
	mem.OnGiveUp(op.giveUp)
	return op
}

// Init implements [exec.Operator].
func (op *keptRows) Init(ctx context.Context) error {
	op.ctx = ctx
	op.mode, op.cur, op.next = keptPass, nil, 0
	// The leaf has the outer row, and the part starts it again.
	if err := op.plan.arg.Init(ctx); err != nil {
		return err
	}
	if _, err := op.plan.arg.Next(&op.outer); err != nil {
		return err
	}
	last, whole := op.hub, op.whole
	op.whole = false
	hub, ok := op.hubOf(op.outer)
	if s := op.src.PagedSnapshot(); s != op.snap {
		op.forget()
		op.snap, whole = s, false
	}
	if ok && op.snap.TxID == 0 && op.snap.CID == 0 { // else a transaction that can write
		op.hub = hub
		op.mode = op.find(last, whole, hub)
	} else if whole {
		_ = op.find(last, true, last)
	}
	if op.mode == keptReplay {
		op.given++
		op.ready()
		return nil
	}
	return op.part.Init(ctx)
}

// hubOf returns the id of the node in the hub's column of row.
func (op *keptRows) hubOf(row exec.Row) (uint64, bool) {
	if len(row) != op.plan.width {
		return 0, false
	}
	switch v := row[op.plan.col].(type) {
	case expr.IntegerValue:
		return uint64(v), true
	case expr.NodeValue:
		// A filter of the part would read the properties that the value carries.
		return v.ID, !op.plan.readsHub
	}
	return 0, false
}

// find gives the run that nums ends with to the hub last, when it is whole, and looks for the run
// of hub.
func (op *keptRows) find(last uint64, whole bool, hub uint64) keptMode {
	op.mu.Lock()
	defer op.mu.Unlock()
	if !whole {
		op.nums = op.nums[:op.start] // without what is there of a run that ended early
	} else if !op.full && !op.insert(last) {
		op.full = true
	}
	if op.full {
		op.nums, op.start = nil, 0 // what runs there are have their chunks
	}
	op.start = len(op.nums)
	if len(op.slots) > 0 {
		if s := op.slot(hub); s.chunk != 0 {
			if s.again == 0 {
				nums := op.chunks[s.chunk-1]
				n := int(s.at) + int(s.rows)*len(op.stored)
				op.again = append(op.again, &keptAgain{nums: nums[s.at:n:n], rows: int(s.rows)})
				s.again = uint32(len(op.again))
			}
			op.cur = op.again[s.again-1]
			return keptReplay
		}
	}
	if op.full {
		return keptPass
	}
	return keptRecord
}

// slot returns the place of hub, or the free one where it belongs. The caller holds mu, and there
// is a free one.
func (op *keptRows) slot(hub uint64) *keptSlot {
	mask := uint64(len(op.slots) - 1)
	for i := hub * 0x9E3779B97F4A7C15 >> 32 & mask; ; i = (i + 1) & mask {
		if s := &op.slots[i]; s.chunk == 0 || s.hub == hub {
			return s
		}
	}
}

// insert makes the run that nums ends with that of hub, and reports false when there is no memory
// for it. The caller holds mu.
func (op *keptRows) insert(hub uint64) bool {
	if 2*op.hubs >= len(op.slots) {
		n := max(2*len(op.slots), keptSlotsMin)
		if !op.chargeLocked(int64(n-len(op.slots)) * keptSlotBytes) {
			return false
		}
		old := op.slots
		op.slots = make([]keptSlot, n)
		for i := range old {
			if old[i].chunk != 0 {
				*op.slot(old[i].hub) = old[i]
			}
		}
	}
	rows := 0
	if len(op.nums) > op.start {
		rows = (len(op.nums) - op.start) / len(op.stored)
	}
	if len(op.chunks) == 0 {
		op.chunks = append(op.chunks, nil) // no run has had a row
	}
	op.chunks[len(op.chunks)-1] = op.nums // longer than it was
	s := op.slot(hub)
	if s.chunk == 0 {
		*s = keptSlot{hub: hub, chunk: uint32(len(op.chunks)), at: uint32(op.start), rows: uint32(rows)}
		op.hubs++
		op.kept++
	}
	return true
}

// Next implements [exec.Operator].
func (op *keptRows) Next(out *exec.Row) (bool, error) {
	switch op.mode {
	case keptReplay:
		return op.replay(out)
	case keptEnd:
		return false, nil
	}
	ok, err := op.part.Next(out)
	if err != nil || !ok {
		op.whole = err == nil && op.mode == keptRecord
		op.mode = keptPass
		return false, err
	}
	if op.mode == keptRecord && !op.record((*out)[op.plan.width:]) {
		op.mode = keptPass
		op.mu.Lock()
		op.full = true
		op.mu.Unlock()
	}
	return true, nil
}

// record adds the numbers of a row that part has given, and reports false when they cannot be kept.
func (op *keptRows) record(tail []expr.Value) bool {
	if op.kinds == nil {
		op.learn(tail)
	}
	if len(tail) != len(op.kinds) || len(op.stored) == 0 || len(op.nums)+len(op.stored) > cap(op.nums) && !op.grow() {
		return false
	}
	nums := op.nums
	for i, k := range op.kinds {
		switch v := tail[i].(type) {
		case expr.IntegerValue:
			if k == keptInt {
				nums = append(nums, uint64(v))
			} else if k != keptHub || uint64(v) != op.hub {
				return false
			}
		case expr.BoolValue:
			if k != keptBool {
				return false
			}
			n := uint64(0)
			if v {
				n = 1
			}
			nums = append(nums, n)
		default:
			if k != keptNull || !expr.IsNull(v) {
				return false
			}
		}
	}
	op.nums = nums
	return true
}

// learn takes the kinds of the columns from the first row.
func (op *keptRows) learn(tail []expr.Value) {
	op.kinds = make([]keptKind, len(tail))
	for i, v := range tail {
		switch v.(type) {
		case expr.IntegerValue:
			if op.kinds[i] = keptInt; i == 0 {
				op.kinds[i] = keptHub
				continue
			}
		case expr.BoolValue:
			op.kinds[i] = keptBool
		default:
			op.kinds[i] = keptNull
			continue
		}
		if op.kinds[i] == keptInt && slices.Contains(op.plan.cols, i) {
			op.nodes = append(op.nodes, len(op.stored))
		}
		op.stored = append(op.stored, i)
	}
}

// grow starts a new chunk with the run that is being recorded.
func (op *keptRows) grow() bool {
	run := op.nums[op.start:]
	size := max(min(2*cap(op.nums), keptChunkMax), keptChunkMin, 2*(len(run)+len(op.stored)))
	op.mu.Lock()
	defer op.mu.Unlock()
	if uint64(size) > math.MaxUint32 || !op.chargeLocked(int64(size)*8) {
		return false
	}
	op.nums = append(make([]uint64, 0, size), run...)
	op.start = 0
	op.chunks = append(op.chunks, op.nums)
	return true
}

// ready prepares to give the rows of cur again.
func (op *keptRows) ready() {
	op.mode = keptReplay
	r := op.cur
	if r.rows == 0 {
		return
	}
	if r.cells == nil && op.charge(int64(len(r.nums))*keptCellBytes) {
		r.cells = make([]expr.Value, len(r.nums))
	}
	if n := r.rows * len(op.nodes); r.blocks == nil && n > 0 && !op.noMore {
		if op.noMore = !op.charge(int64(n) * keptBlockBytes); !op.noMore {
			r.blocks = make([]keptBlock, n)
			for i := range r.blocks {
				r.blocks[i].size = keptUnread
			}
		}
	}
	op.out = append(op.out[:0], op.outer...)
	for _, k := range op.kinds {
		v := expr.Null
		if k == keptHub {
			v = expr.IntegerValue(op.hub)
		}
		op.out = append(op.out, v)
	}
}

// replay gives the next row of cur.
func (op *keptRows) replay(out *exec.Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	r := op.cur
	if r.blocks != nil && op.next > 0 {
		op.copyNodes(r, op.next-1)
	}
	if op.next >= r.rows {
		op.mode, op.cur = keptEnd, nil
		return false, nil
	}
	at, tail := op.next*len(op.stored), op.out[op.plan.width:]
	for i, col := range op.stored {
		if r.cells == nil {
			tail[col] = op.value(col, r.nums[at+i])
			continue
		}
		v := r.cells[at+i]
		if v == nil {
			v = op.value(col, r.nums[at+i])
			r.cells[at+i] = v
		}
		tail[col] = v
	}
	if r.blocks != nil {
		op.handNodes(r, op.next)
	}
	op.next++
	*out = op.out
	return true, nil
}

// value returns the cell of a column for its number n.
func (op *keptRows) value(col int, n uint64) expr.Value {
	if op.kinds[col] == keptBool {
		return expr.BoolValue(n != 0)
	}
	return expr.IntegerValue(n)
}

// handNodes gives the nodes of row i of r to the reads of the statement.
func (op *keptRows) handNodes(r *keptAgain, i int) {
	for c, at := range op.nodes {
		b := r.blocks[i*len(op.nodes)+c]
		if b.size == keptUnread {
			continue
		}
		op.version.Props = r.props[b.props : b.props+b.size]
		op.reads.takeKept(r.nums[i*len(op.stored)+at], op.snap, &op.version, r.labels[b.labels:b.labels+b.count])
	}
}

// copyNodes copies the nodes of row i of r that were read while it was the present row.
func (op *keptRows) copyNodes(r *keptAgain, i int) {
	for c, at := range op.nodes {
		b := &r.blocks[i*len(op.nodes)+c]
		if b.size != keptUnread || op.noMore {
			continue
		}
		id := r.nums[i*len(op.stored)+at]
		if i > 0 && r.nums[(i-1)*len(op.stored)+at] == id { // the rows of one node follow each other
			if *b = r.blocks[(i-1)*len(op.nodes)+c]; b.size != keptUnread {
				continue
			}
		}
		op.reads.copyKept(op, r, b, id)
	}
}

// copyKept copies node id to r when n keeps it, and sets b.
func (n *nodeReads) copyKept(op *keptRows, r *keptAgain, b *keptBlock, id uint64) {
	ks := n.hold()
	if ks == nil {
		return
	}
	defer ks.release()
	k := ks.find(id)
	if !n.reader(n.ps).answers(k, id, op.snap) || !k.exists {
		return
	}
	block, ok := propBlock(&k.pc)
	if !ok {
		return
	}
	var inline [16]uint32
	labels, err := k.pc.Labels(inline[:0])
	if err != nil {
		return // the read that needs them says so
	}
	if !roomFor(op, &r.props, len(block), 1) || !roomFor(op, &r.labels, len(labels), 4) {
		op.noMore = true
		return
	}
	*b = keptBlock{props: uint32(len(r.props)), size: uint32(len(block)), labels: uint32(len(r.labels)), count: uint32(len(labels))}
	r.props, r.labels = append(r.props, block...), append(r.labels, labels...)
}

// roomFor makes room for n more elements of size bytes in s, and reports false when op gets no
// memory for it.
func roomFor[E any](op *keptRows, s *[]E, n, size int) bool {
	if len(*s)+n <= cap(*s) {
		return true
	}
	grown := max(2*cap(*s), len(*s)+n, 64)
	if !op.charge(int64(grown-cap(*s)) * int64(size)) {
		return false
	}
	next := make([]E, len(*s), grown)
	copy(next, *s)
	*s = next
	return true
}

// takeKept makes node id a kept node of n: v and labels are its version at s, which a read of this
// statement has found.
func (n *nodeReads) takeKept(id uint64, s mvcc.Snapshot, v *nodeseam.Version, labels []uint32) {
	ks := n.hold()
	if ks == nil {
		return
	}
	defer ks.release()
	r := n.reader(n.ps)
	k := ks.place(id)
	if r.answers(k, id, s) {
		return
	}
	k.drop()
	k.take(n.ps)
	if nodeseam.Adopt(r.ctx, &k.pc, s, id, v, labels) == nil {
		k.hold(id, s, true)
	}
}

// charge takes n bytes of the spare memory.
func (op *keptRows) charge(n int64) bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.chargeLocked(n)
}

func (op *keptRows) chargeLocked(n int64) bool {
	if !op.mem.Grow(n) {
		return false
	}
	op.held += n
	return true
}

// forget drops every run, and lets the operator keep others.
func (op *keptRows) forget() {
	op.drop(false)
	op.nums, op.start, op.noMore = nil, 0, false
}

// giveUp drops every run for good. It is called by the goroutine whose statement was refused memory,
// this one or another, so it touches nothing but the fields under mu. What the operator works with
// belongs to its own goroutine and stays in memory, no longer charged, until it goes on to the next
// outer row: the chunk that is filled (nums) and the run that is given (cur). Both are parts of what
// was charged, so together at most the limit of the spare memory, [keptRowsMax] or the share of the
// statement. Nothing grows meanwhile, because every charge is refused.
func (op *keptRows) giveUp() { op.drop(true) }

func (op *keptRows) drop(full bool) {
	op.mu.Lock()
	defer op.mu.Unlock()
	op.slots, op.hubs, op.chunks, op.again, op.full = nil, 0, nil, nil, full
	op.mem.Release(op.held)
	op.held = 0
}

// Close implements [exec.Operator].
func (op *keptRows) Close() error {
	err := op.part.Close()
	op.forget()
	op.cur, op.outer, op.out, op.mode, op.whole = nil, nil, nil, keptPass, false
	op.snap = mvcc.Snapshot{}
	if op.kept > 0 {
		cmetrics.IncCounter("cypher.kept_rows.stored", op.kept)
	}
	if op.given > 0 {
		cmetrics.IncCounter("cypher.kept_rows.replayed", op.given)
	}
	op.kept, op.given = 0, 0
	return err
}

// PlanChildren reports the part, whose figures are those of the runs that took place.
func (op *keptRows) PlanChildren() []exec.Operator { return []exec.Operator{op.part} }

// PlanName implements [exec.PlanNamer].
func (op *keptRows) PlanName() string { return "KeptRows" }

// PlanDetail names the variable that the rows are kept for.
func (op *keptRows) PlanDetail() string {
	if strings.HasPrefix(op.plan.hub, "__") {
		return ""
	}
	return "for each " + op.plan.hub
}
