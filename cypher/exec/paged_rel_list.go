package exec

// paged_rel_list.go — a variable-length hop whose relationship variable is already
// bound: `WITH [r1, r2] AS rs MATCH (a)-[rs*]->(b)`.
//
// The list is the only path the hop can match, so nothing is searched
// ([PagedVarLengthExpand] would enumerate every trail and compare each with the
// list): the list is walked. Every relationship is read once by id, whatever the
// degree of the nodes, and must leave the node the walk has reached, in the hop's
// direction.

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
)

// PagedRelListConfig configures [NewPagedRelListWalk]. It is a plain value; the
// constructor reads it and keeps copies of its slices.
type PagedRelListConfig struct {
	// Types are the relationship type names the hop accepts; empty accepts every
	// type.
	Types []string
	// ExcludedRelCols lists input-row columns holding relationships the list may
	// not hold; see [VarLengthConfig.ExcludedRelCols].
	ExcludedRelCols []int
	// InputCol is the input-row column holding the source node, or -1 when the
	// source is not bound. The walk then starts at an end of the first relationship,
	// which the hop's direction names — at each of them when it is undirected — and
	// the operator emits the source too.
	InputCol int
	// ListCol is the input-row column holding the list.
	ListCol int
	// FlatList says that the column holds the path list of a variable-length
	// expansion (stride [VLEHopStride]) and not a list of relationship values.
	FlatList bool
	// MinHops and MaxHops bound the length of the list; math.MaxInt means unbounded.
	MinHops int
	MaxHops int
	// Direction is the hop's direction; zero means [DirOut].
	Direction Direction
}

// relListEnds is one relationship of the list as the snapshot holds it.
type relListEnds struct {
	id, source, target uint64
}

// relListEndsBytes is the size of one [relListEnds].
const relListEndsBytes = 24

// relListPoll is the number of relationships read between two checks of the context.
const relListPoll = 1024

// PagedRelListWalk is a Volcano pipeline operator that matches a variable-length hop
// against the list of relationships its variable is bound to. It emits
//
//	input row || source, when the source is not bound || path list || destination
//
// with the path list of [PagedVarLengthExpand]: at most one row per input row and
// start node. A null, and a list of which an element is null, matches nothing.
//
// PagedRelListWalk is NOT safe for concurrent use; it is driven by one goroutine.
type PagedRelListWalk struct {
	input Operator
	t     pagedTraversal
	rc    *kernel.RelCursor
	cfg   PagedRelListConfig

	inputRow Row
	pull     Row
	outBuf   []expr.Value

	ids       []uint64      // the relationships of the row's list, in order
	sorted    []uint64      // ids, sorted
	ends      []relListEnds // the first of them, as far as they have been read
	missing   bool          // the relationship after ends does not exist or has another type
	excluded  []uint64
	starts    [2]uint64
	numStarts int
	nextStart int
	idsN      chargedLen
	sortedN   chargedLen
	endsN     chargedLen
}

// NewPagedRelListWalk returns the walk of the list each row of input holds, over src.
func NewPagedRelListWalk(input Operator, src PagedSource, cfg *PagedRelListConfig) *PagedRelListWalk {
	op := &PagedRelListWalk{
		input: input,
		t:     pagedTraversal{src: src, names: slices.Clone(cfg.Types)},
		cfg:   *cfg,
	}
	op.cfg.Types = nil // the traversal holds them
	op.cfg.ExcludedRelCols = slices.Clone(cfg.ExcludedRelCols)
	if op.cfg.Direction == 0 {
		op.cfg.Direction = DirOut
	}
	return op
}

// Init captures the reader's snapshot, resolves the type names, binds the memory
// account and initialises the input.
func (op *PagedRelListWalk) Init(ctx context.Context) error {
	rebound, err := op.t.begin(ctx)
	if err != nil {
		return err
	}
	if rebound {
		op.dropState()
	}
	if op.rc == nil {
		op.rc = op.t.src.PagedKernel().RelCursor()
	}
	op.numStarts, op.nextStart = 0, 0
	return op.input.Init(ctx)
}

// dropState forgets every charged structure; the account no longer holds them.
func (op *PagedRelListWalk) dropState() {
	op.ids, op.sorted, op.ends = nil, nil, nil
	op.idsN, op.sortedN, op.endsN = 0, 0, 0
}

// Next emits the row of the next start node whose walk crosses the whole list.
func (op *PagedRelListWalk) Next(out *Row) (bool, error) {
	for {
		if err := op.t.ctx.Err(); err != nil {
			return false, err
		}
		for op.nextStart < op.numStarts {
			start := op.starts[op.nextStart]
			op.nextStart++
			end, list, err := op.walk(start)
			if err != nil {
				return false, err
			}
			if list != nil {
				op.emit(out, start, end, list)
				return true, nil
			}
		}
		row, ok, err := nextRow(op.input, &op.pull)
		if err != nil || !ok {
			return false, err
		}
		if err := op.beginRow(row); err != nil {
			return false, err
		}
	}
}

// beginRow takes a stable copy of row, reads its list and finds the start nodes.
func (op *PagedRelListWalk) beginRow(row Row) error {
	op.inputRow = append(op.inputRow[:0], row...)
	op.numStarts, op.nextStart = 0, 0
	op.ends, op.missing = op.ends[:0], false
	if ok, err := op.readList(row); err != nil || !ok {
		return err
	}
	op.excluded = op.excluded[:0]
	for _, c := range op.cfg.ExcludedRelCols {
		if c >= 0 && c < len(row) {
			op.excluded = appendExcludedFromValue(op.excluded, row[c])
		}
	}
	slices.Sort(op.excluded)
	for _, id := range op.ids {
		if _, found := slices.BinarySearch(op.excluded, id); found {
			return nil
		}
	}

	if op.cfg.InputCol >= 0 {
		if id, ok := pagedNodeCell(row, op.cfg.InputCol); ok {
			op.starts[0], op.numStarts = id, 1
		}
		return nil
	}
	if len(op.ids) == 0 {
		return nil // no relationship names the ends
	}
	first, ok, err := op.end(0)
	if err != nil || !ok {
		return err
	}
	switch op.cfg.Direction {
	case DirOut:
		op.starts[0], op.numStarts = first.source, 1
	case DirIn:
		op.starts[0], op.numStarts = first.target, 1
	default:
		op.starts, op.numStarts = [2]uint64{first.source, first.target}, 2
		if first.source == first.target {
			op.numStarts = 1
		}
	}
	return nil
}

// pagedNodeCell returns the id of the node in column col of row.
func pagedNodeCell(row Row, col int) (id uint64, ok bool) {
	if col >= len(row) {
		return 0, false
	}
	switch v := row[col].(type) {
	case expr.IntegerValue:
		return uint64(v), true
	case expr.NodeValue:
		return v.ID, true
	}
	return 0, false
}

// readList reads the list of row into op.ids. ok is false when the hop cannot match
// it: it is no list of relationships, its length is out of bounds, or it holds a
// relationship twice, which a path cannot.
func (op *PagedRelListWalk) readList(row Row) (ok bool, err error) {
	op.ids = op.ids[:0]
	if op.cfg.ListCol >= len(row) {
		return false, nil
	}
	list, ok := row[op.cfg.ListCol].(expr.ListValue)
	if !ok {
		return false, nil
	}
	n := len(list)
	if op.cfg.FlatList {
		n = (len(list) - 1) / VLEHopStride
	}
	if n < op.cfg.MinHops || n > op.cfg.MaxHops {
		return false, nil
	}
	if err := op.t.charge(&op.idsN, n, 8); err != nil {
		return false, err
	}
	op.ids = slices.Grow(op.ids, n)
	for i := range n {
		cell := i
		if op.cfg.FlatList {
			cell = 1 + VLEHopStride*i
		}
		switch v := list[cell].(type) {
		case expr.RelationshipValue:
			op.ids = append(op.ids, v.ID)
		case *expr.LazyRelationshipValue:
			op.ids = append(op.ids, v.ID())
		case expr.IntegerValue:
			if !op.cfg.FlatList {
				return false, nil
			}
			op.ids = append(op.ids, uint64(v))
		default:
			return false, nil
		}
	}
	if n < 2 {
		return true, nil
	}
	if err := op.t.charge(&op.sortedN, n, 8); err != nil {
		return false, err
	}
	op.sorted = append(op.sorted[:0], op.ids...)
	slices.Sort(op.sorted)
	for i := 1; i < n; i++ {
		if op.sorted[i] == op.sorted[i-1] {
			return false, nil
		}
	}
	return true, nil
}

// end returns the relationship at index i of the list, which is at most the number of
// those already read. ok is false when the snapshot does not hold it or the hop does
// not accept its type.
func (op *PagedRelListWalk) end(i int) (r relListEnds, ok bool, err error) {
	if i < len(op.ends) {
		return op.ends[i], true, nil
	}
	if op.missing || op.t.noType {
		return relListEnds{}, false, nil
	}
	if i%relListPoll == relListPoll-1 {
		if err := op.t.ctx.Err(); err != nil {
			return relListEnds{}, false, err
		}
	}
	op.t.reads++
	found, err := op.rc.Single(op.t.ctx, op.t.snap, op.ids[i])
	if err != nil {
		return relListEnds{}, false, fmt.Errorf("exec: paged read of relationship %d: %w", op.ids[i], err)
	}
	if !found || len(op.t.types) > 0 && !slices.Contains(op.t.types, op.rc.Type()) {
		op.missing = true
		return relListEnds{}, false, nil
	}
	if err := op.t.charge(&op.endsN, i+1, relListEndsBytes); err != nil {
		return relListEnds{}, false, err
	}
	r = relListEnds{id: op.ids[i], source: op.rc.Source(), target: op.rc.Target()}
	op.ends = append(op.ends, r)
	return r, true, nil
}

// walk crosses the list from the node start and returns the node it ends on and the
// path list, or a nil list when a relationship does not leave the node reached.
func (op *PagedRelListWalk) walk(start uint64) (end uint64, list expr.ListValue, err error) {
	// The whole list is checked before its path is built: most starts fail early.
	cur := start
	for i := range op.ids {
		r, ok, err := op.end(i)
		if err != nil || !ok {
			return 0, nil, err
		}
		next, _, ok := op.cross(r, cur)
		if !ok {
			return 0, nil, nil
		}
		cur = next
	}
	list = make(expr.ListValue, 0, 1+VLEHopStride*len(op.ids))
	list = append(list, expr.IntegerValue(int64(start)))
	cur = start
	for _, r := range op.ends {
		next, dir, _ := op.cross(r, cur)
		list = append(list, expr.IntegerValue(int64(r.id)), expr.IntegerValue(int64(next)), expr.IntegerValue(int64(dir)))
		cur = next
	}
	return cur, list, nil
}

// cross returns the node r leads to from the node cur, and the direction of the hop.
func (op *PagedRelListWalk) cross(r relListEnds, cur uint64) (next uint64, dir int, ok bool) {
	if op.cfg.Direction != DirIn && r.source == cur {
		return r.target, VLEDirForward, true
	}
	if op.cfg.Direction != DirOut && r.target == cur {
		return r.source, VLEDirReverse, true
	}
	return 0, 0, false
}

// emit writes the row of a walk from start to end into out.
func (op *PagedRelListWalk) emit(out *Row, start, end uint64, list expr.ListValue) {
	op.outBuf = append(op.outBuf[:0], op.inputRow...)
	source := expr.Value(expr.IntegerValue(int64(start)))
	if op.cfg.InputCol < 0 {
		op.outBuf = append(op.outBuf, source)
	} else {
		source = op.inputRow[op.cfg.InputCol]
	}
	dst := source // of the empty list
	if len(op.ids) > 0 {
		dst = expr.IntegerValue(int64(end))
	}
	op.outBuf = append(op.outBuf, list, dst)
	*out = op.outBuf
}

// storageAccesses reports the relationships read, for the db-hits cell of a profile.
func (op *PagedRelListWalk) storageAccesses() int64 { return op.t.reads }

// Close releases the cursors and the memory account and closes the input.
func (op *PagedRelListWalk) Close() error {
	if op.rc != nil {
		op.rc.Close()
		op.rc = nil
	}
	op.dropState()
	op.t.end()
	return op.input.Close()
}
