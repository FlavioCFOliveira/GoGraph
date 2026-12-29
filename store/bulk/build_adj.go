package bulk

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// build_adj.go — step 3 of the build: node records with their inline
// adjacency, dense sub-trees, degree counts and the halves of the triple
// counts (task 3462; §8.3–§8.6, §12.7, §12.10; D12a).

// typeCount is the adjacency of one node and one relationship type: its
// segment lengths and whether the group goes dense.
type typeCount struct {
	typ           uint32
	out, loop, in int
	dense         bool
}

// total returns the group's entry count (a loop counted once, §8.6).
func (t *typeCount) total() int { return t.out + t.loop + t.in }

// adjEntryCharge is the budget charge of one adjacency entry held in RAM
// (the size of adjEntry).
const adjEntryCharge = 40

// adjEntryFileBytes is one spilled entry: nbr, rel, weight, type, dir.
const adjEntryFileBytes = 8 + 8 + 8 + 4 + 4

// nodeAdj holds the adjacency entries of the node being written, in emission
// order: in RAM up to nodeAdjMemEntries, then in a scratch file. It is owned
// by the build goroutine.
type nodeAdj struct {
	sc    *scratchSpace
	f     *scratchFile
	w     *bufio.Writer
	path  string
	mem   []adjEntry
	n     int
	max   int
	spill bool
}

// reset empties the buffer for the next node.
func (a *nodeAdj) reset() error {
	a.mem, a.n = a.mem[:0], 0
	if !a.spill {
		return nil
	}
	a.spill = false
	if err := a.f.Truncate(0); err != nil {
		return fmt.Errorf("bulk: reset node adjacency spill: %w", err)
	}
	if _, err := a.f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("bulk: reset node adjacency spill: %w", err)
	}
	a.w.Reset(a.f)
	return nil
}

// add appends e.
func (a *nodeAdj) add(sc *scratchSpace, e *adjEntry) error {
	a.n++
	if !a.spill && len(a.mem) < a.max {
		a.mem = append(a.mem, *e)
		return nil
	}
	if !a.spill {
		if a.f == nil {
			f, err := sc.create("node-adjacency", "spill")
			if err != nil {
				return fmt.Errorf("bulk: create node adjacency spill: %w", err)
			}
			a.sc, a.f, a.path = sc, f, f.path
			a.w = bufio.NewWriterSize(f, writerBufBytes)
		}
		a.spill = true
		for i := range a.mem {
			if err := a.write(&a.mem[i]); err != nil {
				return err
			}
		}
		a.mem = a.mem[:0]
	}
	return a.write(e)
}

// write appends e to the spill file.
func (a *nodeAdj) write(e *adjEntry) error {
	var b [adjEntryFileBytes]byte
	binary.LittleEndian.PutUint64(b[0:], e.nbr)
	binary.LittleEndian.PutUint64(b[8:], e.rel)
	binary.LittleEndian.PutUint64(b[16:], e.weight)
	binary.LittleEndian.PutUint32(b[24:], e.typ)
	binary.LittleEndian.PutUint32(b[28:], uint32(e.dir))
	if _, err := a.w.Write(b[:]); err != nil {
		return fmt.Errorf("bulk: write node adjacency spill: %w", err)
	}
	return nil
}

// each calls fn for every entry of the node (owner set), in order.
func (a *nodeAdj) each(owner uint64, fn func(e *adjEntry) error) error {
	if !a.spill {
		for i := range a.mem {
			if err := fn(&a.mem[i]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := a.w.Flush(); err != nil {
		return fmt.Errorf("bulk: flush node adjacency spill: %w", err)
	}
	if _, err := a.f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("bulk: rewind node adjacency spill: %w", err)
	}
	r := bufio.NewReaderSize(a.f, readerBufBytes)
	var b [adjEntryFileBytes]byte
	for range a.n {
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return fmt.Errorf("bulk: read node adjacency spill: %w", err)
		}
		e := adjEntry{
			owner: owner, nbr: binary.LittleEndian.Uint64(b[0:]), rel: binary.LittleEndian.Uint64(b[8:]),
			weight: binary.LittleEndian.Uint64(b[16:]), typ: binary.LittleEndian.Uint32(b[24:]),
			dir: record.Dir(binary.LittleEndian.Uint32(b[28:])), //nolint:gosec // G115: written from a record.Dir
		}
		if err := fn(&e); err != nil {
			return err
		}
	}
	if _, err := a.f.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("bulk: seek node adjacency spill: %w", err)
	}
	return nil
}

// close closes and removes the spill file.
func (a *nodeAdj) close() error {
	if a.f == nil {
		return nil
	}
	err := a.f.Close()
	if rerr := a.sc.remove(a.path); rerr != nil {
		err = errors.Join(err, rerr)
	}
	a.f = nil
	return err
}

// Triple-count halves: (dst, type, srcLabel) as big-endian fields; step 4
// joins them with the labels of dst.
const triRecBytes = 16

// buildAdjacency is step 3.
func (b *builder) buildAdjacency(ctx context.Context) error {
	cur, err := b.adj.finish(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = cur.close() }() // its runs are scratch; the close error cannot change the build
	if b.tri, err = newSorter(b.env.acctSort, b.scratch, "triples", b.cfg.sortChunk, bytesCompare16); err != nil {
		return err
	}
	rd, err := b.openSpool()
	if err != nil {
		return err
	}
	defer func() { _ = rd.close() }() // read-only scratch file
	held := int64(b.cfg.adjEntries) * adjEntryCharge
	if err := b.env.acctDict.Reserve(held); err != nil {
		return fmt.Errorf("%w: node adjacency buffer: %w", ErrBuildBudget, err)
	}
	defer b.env.acctDict.Release(held)
	na := &nodeAdj{max: b.cfg.adjEntries}
	defer func() { _ = na.close() }() // scratch file, removed with the staging directory anyway
	page := &recordPage{kind: pagefile.FileKindNodes, header: nodePageHeader()}
	weighted := b.cfg.weight.Copy
	var e adjEntry
	var types []typeCount
	var processed uint64
	for rd.next() {
		n := &rd.node
		processed++
		if processed%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := na.reset(); err != nil {
			return err
		}
		types = types[:0]
		for cur.valid {
			if err := decodeAdj(cur.rec, &e, weighted); err != nil {
				return err
			}
			if e.owner < n.id {
				return fmt.Errorf("%w: relationship %d has endpoint %d, which is not a node", ErrInvalidInput, e.rel, e.owner)
			}
			if e.owner > n.id {
				break
			}
			if len(types) == 0 || types[len(types)-1].typ != e.typ {
				types = append(types, typeCount{typ: e.typ})
			}
			tc := &types[len(types)-1]
			switch e.dir {
			case record.DirOut:
				tc.out++
			case record.DirLoop:
				tc.loop++
			default:
				tc.in++
			}
			if err := na.add(b.scratch, &e); err != nil {
				return err
			}
			cur.advance()
		}
		if cur.err != nil {
			return cur.err
		}
		if err := b.writeNode(ctx, page, n, na, types); err != nil {
			return err
		}
	}
	if rd.err != nil {
		return rd.err
	}
	if cur.valid {
		if err := decodeAdj(cur.rec, &e, weighted); err != nil {
			return err
		}
		return fmt.Errorf("%w: relationship %d has endpoint %d, which is not a node", ErrInvalidInput, e.rel, e.owner)
	}
	if cur.err != nil {
		return cur.err
	}
	if err := page.flush(ctx, b.env); err != nil {
		return err
	}
	if err := page.fill(ctx, b.env, pagefile.RecordPagesEnd(page.kind, b.stats.NodeHighWater)); err != nil {
		return err
	}
	return b.env.flushDyn(ctx)
}

// bytesCompare16 orders triple records.
func bytesCompare16(x, y []byte) int {
	for i := range triRecBytes {
		if x[i] != y[i] {
			if x[i] < y[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// pad8 rounds n up to a multiple of 8.
func pad8(n int) int { return (n + 7) &^ 7 }

// bodyFixedBytes returns the size of a node body without its adjacency
// groups (§8.3), with denseTypes dense types.
func bodyFixedBytes(n *spoolNode, denseTypes int) int {
	size := record.NodeBodyHeaderBytes
	if n.labelsChained {
		size += record.ChainRefBytes
	} else {
		size += pad8(4 * len(n.labels))
	}
	if denseTypes <= record.MaxDenseTypes {
		size += pad8(4 * denseTypes)
	}
	if n.propsChained {
		size += record.ChainRefBytes
	} else {
		size += pad8(len(n.props))
	}
	return size
}

// writeNode writes the record of node n with adjacency na grouped in types:
// groups above T(t) go dense (D12a), then the largest inline groups while the
// body exceeds the record image (page-fit guard, §8.6), and all of them when more than
// [record.MaxDenseTypes] would be dense.
func (b *builder) writeNode(ctx context.Context, page *recordPage, n *spoolNode, na *nodeAdj, types []typeCount) error {
	eb := record.EntryBytesFor(b.cfg.weight)
	limit := record.Threshold(eb)
	denseN := 0
	inline := 0
	for i := range types {
		if types[i].total() > limit {
			types[i].dense = true
			denseN++
		} else {
			inline += record.GroupHeaderBytes + types[i].total()*eb
		}
	}
	for bodyFixedBytes(n, denseN)+inline > record.MaxNodeBodyBytes {
		big := -1
		for i := range types {
			if !types[i].dense && (big < 0 || types[i].total() > types[big].total()) {
				big = i
			}
		}
		if big < 0 {
			return fmt.Errorf("%w: node %d body exceeds %d bytes without adjacency", ErrInvalidInput, n.id, record.MaxNodeBodyBytes)
		}
		types[big].dense = true
		denseN++
		inline -= record.GroupHeaderBytes + types[big].total()*eb
	}
	if denseN > record.MaxDenseTypes {
		// The list of dense types is full: the body says that every type is dense, and no
		// group may stay inline (§8.6, rmp #4061).
		for i := range types {
			types[i].dense = true
		}
		denseN = len(types)
	}

	// Inline groups, in type order: header, then OUT, LOOP, IN entries,
	// each sorted by (nbr, relID) — the order the entries arrive in.
	adjBytes := b.valBuf[:0]
	groups := 0
	ti := 0
	started := -1 // index of the last group whose header was written
	weighted := b.cfg.weight.Copy
	err := na.each(n.id, func(e *adjEntry) error {
		for types[ti].typ != e.typ {
			ti++
		}
		tc := &types[ti]
		if tc.dense {
			return nil
		}
		if started != ti {
			started = ti
			adjBytes = binary.LittleEndian.AppendUint64(adjBytes,
				uint64(tc.typ)|uint64(tc.out)<<32|uint64(tc.loop)<<42|uint64(tc.in)<<52) //nolint:gosec // G115: counts <= T(t) < 1024
			groups++
		}
		adjBytes = binary.LittleEndian.AppendUint64(adjBytes, e.nbr)
		adjBytes = binary.LittleEndian.AppendUint64(adjBytes, e.rel)
		if weighted {
			adjBytes = binary.LittleEndian.AppendUint64(adjBytes, e.weight)
		}
		return nil
	})
	if err != nil {
		return err
	}
	b.valBuf = adjBytes
	block, err := record.ParseAdjBlock(adjBytes, groups, eb, n.id)
	if err != nil {
		return fmt.Errorf("bulk: node %d adjacency: %w", n.id, err)
	}

	var denseTypes []uint32
	if denseN > 0 {
		if denseN <= record.MaxDenseTypes {
			denseTypes = make([]uint32, 0, denseN)
			for i := range types {
				if types[i].dense {
					denseTypes = append(denseTypes, types[i].typ)
				}
			}
		}
		if err := b.loadDense(ctx, n.id, na, types); err != nil {
			return err
		}
		b.stats.DenseNodes++
	}

	// Counts: degree sums of the node's labels (D), dense degrees (DEGREE),
	// and the triple halves of its outgoing relationships (T).
	narrow := count.Narrow(n.labels)
	for i := range types {
		tc := &types[i]
		for _, l := range narrow {
			for _, t := range [2]uint32{tc.typ, count.AnyType} {
				b.agg.add(count.DegreeSumKey(l, t, count.DirOut), int64(tc.out+tc.loop))
				b.agg.add(count.DegreeSumKey(l, t, count.DirIn), int64(tc.in+tc.loop))
			}
		}
		if tc.dense {
			b.agg.add(count.DegreeKey(n.id, tc.typ, count.DirOut), int64(tc.out))
			b.agg.add(count.DegreeKey(n.id, tc.typ, count.DirLoop), int64(tc.loop))
			b.agg.add(count.DegreeKey(n.id, tc.typ, count.DirIn), int64(tc.in))
		}
	}
	if err := b.agg.err(); err != nil {
		return err
	}
	if len(narrow) > 0 {
		var tr [triRecBytes]byte
		err := na.each(n.id, func(e *adjEntry) error {
			if e.dir == record.DirIn {
				return nil
			}
			binary.BigEndian.PutUint64(tr[0:], e.nbr)
			binary.BigEndian.PutUint32(tr[8:], e.typ)
			for _, l := range narrow {
				binary.BigEndian.PutUint32(tr[12:], l)
				if err := b.tri.add(tr[:]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	spec := record.NodeBodySpec{DenseTypes: denseTypes, DenseAll: denseN > record.MaxDenseTypes, Adjacency: block}
	if n.labelsChained {
		spec.LabelChain, spec.LabelCount = n.labelChain, len(n.labels)
	} else {
		spec.Labels = n.labels
	}
	if n.propsChained {
		spec.PropsChain = n.propsChain
	} else {
		spec.Props = n.props
	}
	body, desc, err := record.AppendNodeBody(b.bodyBuf[:0], &spec)
	if err != nil {
		return fmt.Errorf("bulk: node %d body: %w", n.id, err)
	}
	b.bodyBuf = body
	var flags record.Flags
	if denseN > 0 {
		flags |= record.FlagHasDense
	}
	var ref record.PagePtr
	if len(body) > record.NodeInlineBodyBytes {
		flags |= record.FlagHasDyn
		if ref, err = b.env.writeRun(ctx, n.id, record.OwnerNode, body); err != nil {
			return err
		}
	}
	var slot [record.NodeSlotWords]uint64
	if err := record.EncodeNodeSlot(&slot, frozenHeader(flags), desc, body, ref); err != nil {
		return fmt.Errorf("bulk: node %d slot: %w", n.id, err)
	}
	pg, s, ok := record.NodeLocation(n.id)
	if !ok {
		return fmt.Errorf("%w: node id %d", ErrInvalidInput, n.id)
	}
	if err := page.at(ctx, b.env, pg); err != nil {
		return err
	}
	copy(page.words[record.NodeSlotOffset(s)/8:], slot[:])
	return nil
}

// loadDense creates node id's dense sub-tree and bulk loads the entries of
// its dense types, in key order (type<<2|dir, nbr, relID) — the emission
// order the entries arrive in (§12.10).
func (b *builder) loadDense(ctx context.Context, id uint64, na *nodeAdj, types []typeCount) error {
	if err := b.env.forest.Create(ctx, id); err != nil {
		return fmt.Errorf("bulk: node %d dense sub-tree: %w", id, err)
	}
	weighted := b.cfg.weight.Copy
	var key, val []byte
	var walkErr error
	seq := iter.Seq2[btree.Entry, error](func(yield func(btree.Entry, error) bool) {
		ti := 0
		stopped := false
		walkErr = na.each(id, func(e *adjEntry) error {
			if stopped {
				return errStopWalk
			}
			for types[ti].typ != e.typ {
				ti++
			}
			if !types[ti].dense {
				return nil
			}
			key = record.DenseKey{Type: e.typ, Dir: e.dir, Nbr: e.nbr, RelID: e.rel}.AppendKey(key[:0])
			de := record.DenseEntry{Header: frozenHeader(0), Weight: e.weight}
			val = de.AppendValue(val[:0], weighted)
			if !yield(btree.Entry{Key: key, Value: val}, nil) {
				stopped = true
				return errStopWalk
			}
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, errStopWalk) && !stopped {
			yield(btree.Entry{}, walkErr)
		}
	})
	st := b.env.forest.Subtree(id)
	if err := st.BulkLoad(ctx, seq); err != nil {
		return fmt.Errorf("bulk: node %d dense sub-tree: %w", id, err)
	}
	if walkErr != nil && !errors.Is(walkErr, errStopWalk) {
		return walkErr
	}
	return nil
}

// errStopWalk ends a walk whose consumer stopped.
var errStopWalk = errors.New("bulk: walk stopped")
