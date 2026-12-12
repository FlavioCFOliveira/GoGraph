package migrate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// stream.go — steps 2 and 3 of the migration: every snapshot component is
// streamed (internal/snapstream, CRC32C verified at the end of each) into the
// external sorts, then the slots are joined with their label-column records.
//
// The sorts, and what the old engine's restore made of each record
// (store/snapshot ApplyLabelsToGraph, internal/snaprestore appliers,
// graph/lpg edge_slot_reltype*.go, cypher/reltype_instance.go):
//
//   - nodes (oldID ‖ tag ‖ seq): mapper.bin keys, tombstones.bin ids,
//     labels.bin node labels, properties.bin node properties. A node is an id
//     the mapper names and no tombstone retires; a later property record of
//     the same key replaces an earlier one (file order).
//   - slots (src ‖ dst ‖ handle ‖ pos): csr.bin edge slots. Within a pair the
//     order (handle, pos) is the canonical slot order the per-slot label
//     ordinals index (graph/lpg canonicalPairSlots: a stable sort of the
//     pair's slots by handle).
//   - cells (src ‖ dst ‖ ordinal ‖ seq): labels.bin per-slot relationship
//     types. The first record of an ordinal fills the slot's cell; a later
//     record with another name finds the cell occupied and joins the pair's
//     overflow list (lpgrestore.LabelSlotOccupied); a record whose ordinal
//     names no slot changes nothing.
//   - pairs (src ‖ dst ‖ class ‖ …): the pair aggregates (overflow types,
//     cell types, properties.bin edge records) and, per handle,
//     edgehandles.bin records and the slots with their cells.
type pipeline[N comparable, W any] struct {
	wcodec txn.WeightCodec[W]
	src    snapstream.Source
	refs   map[uint64]uint64
	stats  *Report
	ns     *sorter // node facts
	ss     *sorter // slots
	ls     *sorter // label cells
	rs     *sorter // pair facts
	runDir string
	idPath string
	rec    []byte
	wbuf   []byte
	chunk  int
	seq    uint64
}

// streamBatch is the number of records one reader call returns.
const streamBatch = 1024

// nextSeq returns the next sequence number of the pipeline's sorts.
func (p *pipeline[N, W]) nextSeq() uint64 {
	p.seq++
	return p.seq
}

// newSorts creates the four sorts of the streaming step.
func (p *pipeline[N, W]) newSorts() error {
	var err error
	if p.ns, err = newSorter(p.runDir, "nodes", p.chunk, compareRecords); err != nil {
		return err
	}
	if p.ss, err = newSorter(p.runDir, "slots", p.chunk, compareRecords); err != nil {
		return err
	}
	if p.ls, err = newSorter(p.runDir, "cells", p.chunk, compareRecords); err != nil {
		return err
	}
	p.rs, err = newSorter(p.runDir, "pairs", p.chunk, compareRecords)
	return err
}

// release drops every sort still held.
func (p *pipeline[N, W]) release() {
	for _, s := range []*sorter{p.ns, p.ss, p.ls, p.rs} {
		if s != nil {
			s.release()
		}
	}
}

// stream reads every component of the snapshot into the sorts.
func (p *pipeline[N, W]) stream(ctx context.Context) error {
	if p.src == nil {
		return nil
	}
	steps := []func(context.Context) error{
		p.streamMapper, p.streamTombstones, p.streamLabels, p.streamProperties, p.streamEdgeHandles, p.streamCSR,
	}
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// nodeRec starts a node-fact record.
func (p *pipeline[N, W]) nodeRec(id graph.NodeID, tag byte) []byte {
	b := appendU64(p.rec[:0], uint64(id))
	b = append(b, tag)
	return appendU64(b, p.nextSeq())
}

// pairRec starts a pair-fact record of class classPair.
func (p *pipeline[N, W]) pairRec(src, dst graph.NodeID, kind byte) []byte {
	b := appendU64(p.rec[:0], uint64(src))
	b = appendU64(b, uint64(dst))
	b = append(b, classPair, kind)
	return appendU64(b, p.nextSeq())
}

// add adds rec to s and keeps rec's backing array for reuse.
func (p *pipeline[N, W]) add(s *sorter, rec []byte) error {
	p.rec = rec[:0]
	return s.add(rec)
}

// readAll drives a batched reader until io.EOF, calling fn for every batch.
func readAll[T any](ctx context.Context, read func([]T) (int, error), fn func([]T) error) error {
	batch := make([]T, streamBatch)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := read(batch)
		if n > 0 {
			if ferr := fn(batch[:n]); ferr != nil {
				return ferr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// streamMapper streams mapper.bin.
func (p *pipeline[N, W]) streamMapper(ctx context.Context) (err error) {
	r, err := p.src.Mapper()
	if err != nil {
		return fmt.Errorf("migrate: open mapper.bin: %w", err)
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	if v := r.Info().Version; v != mapperKeyCodecVersion {
		return fmt.Errorf("%w: mapper.bin version %d", ErrSourceInvalid, v)
	}
	return readAll(ctx, r.Read, func(recs []snapstream.MapperRecord) error {
		for i := range recs {
			b := p.nodeRec(recs[i].ID, tagNodeKey)
			if err := p.add(p.ns, append(b, recs[i].Key...)); err != nil {
				return err
			}
		}
		return nil
	})
}

// streamTombstones streams tombstones.bin.
func (p *pipeline[N, W]) streamTombstones(ctx context.Context) (err error) {
	r, err := p.src.Tombstones()
	if err != nil {
		return fmt.Errorf("migrate: open tombstones.bin: %w", err)
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	return readAll(ctx, r.Read, func(ids []graph.NodeID) error {
		for _, id := range ids {
			if err := p.add(p.ns, p.nodeRec(id, tagNodeTombstone)); err != nil {
				return err
			}
		}
		return nil
	})
}

// streamLabels streams labels.bin: node labels to the node sort, per-slot
// relationship types to the cell sort, overflow types to the pair sort.
func (p *pipeline[N, W]) streamLabels(ctx context.Context) (err error) {
	r, err := p.src.Labels()
	if err != nil {
		return fmt.Errorf("migrate: open labels.bin: %w", err)
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	if !r.Info().PerSlot {
		return fmt.Errorf("%w: labels.bin version %d has no per-slot records", ErrSourceInvalid, r.Info().Version)
	}
	err = readAll(ctx, r.ReadNodes, func(recs []snapstream.NodeLabel) error {
		for i := range recs {
			b := appendStr(p.nodeRec(recs[i].ID, tagNodeLabel), recs[i].Label)
			if err := p.add(p.ns, b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return readAll(ctx, r.ReadEdges, func(recs []snapstream.EdgeLabel) error {
		for i := range recs {
			el := &recs[i]
			if el.Slot == snapstream.EdgeLabelSlotOverflow {
				if err := p.add(p.rs, appendStr(p.pairRec(el.Src, el.Dst, kindOverflow), el.Label)); err != nil {
					return err
				}
				continue
			}
			b := appendU64(p.rec[:0], uint64(el.Src))
			b = appendU64(b, uint64(el.Dst))
			b = appendU32(b, el.Slot)
			b = appendU64(b, p.nextSeq())
			if err := p.add(p.ls, appendStr(b, el.Label)); err != nil {
				return err
			}
		}
		return nil
	})
}

// propSink is the snaprestore.PropertySink of the migration: it turns every
// properties.bin record into a sort record and counts them.
type propSink[N comparable, W any] struct {
	p   *pipeline[N, W]
	err error
	n   int
}

// NodeProperty implements snaprestore.PropertySink.
func (s *propSink[N, W]) NodeProperty(id graph.NodeID, key string, v lpg.PropertyValue) error {
	if s.err != nil {
		return s.err
	}
	s.n++
	b, err := appendProp(s.p.nodeRec(id, tagNodeProp), key, v)
	if err == nil {
		err = s.p.add(s.p.ns, b)
	}
	s.err = err
	return err
}

// EdgeProperty implements snaprestore.PropertySink. The interface carries no
// error, so the first one is kept and reported after the stream.
func (s *propSink[N, W]) EdgeProperty(src, dst graph.NodeID, key string, v lpg.PropertyValue) {
	if s.err != nil {
		return
	}
	s.n++
	b, err := appendProp(s.p.pairRec(src, dst, kindPairProp), key, v)
	if err == nil {
		err = s.p.add(s.p.rs, b)
	}
	s.err = err
}

// Flush implements snaprestore.PropertySink; nothing is buffered.
func (s *propSink[N, W]) Flush() {}

// streamProperties streams properties.bin. A record the decoder skipped (its
// key index or value does not decode) would be lost silently, so the number
// of records the sink received must equal the number decoded.
func (p *pipeline[N, W]) streamProperties(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sink := &propSink[N, W]{p: p}
	n, err := p.src.StreamProperties(sink)
	if err = errors.Join(err, sink.err); err != nil {
		return fmt.Errorf("migrate: stream properties.bin: %w", err)
	}
	if n != sink.n {
		return fmt.Errorf("%w: properties.bin holds %d records, %d decode", ErrSourceInvalid, n, sink.n)
	}
	return nil
}

// handleSink is the snaprestore.EdgeHandleSink of the migration.
type handleSink[N comparable, W any] struct {
	p *pipeline[N, W]
}

// EdgeHandle implements snaprestore.EdgeHandleSink: the record joins its
// handle's group in the pair sort, and its first type, the one the old
// restore wrote into the slot's cell, joins the pair's cell types.
func (s handleSink[N, W]) EdgeHandle(src, dst graph.NodeID, handle uint64, labels []string, props []lpgrestore.EdgeHandleProperty[lpg.PropertyValue]) error {
	p := s.p
	if len(labels) == 0 && len(props) == 0 {
		return nil // the old restore ignores such a record
	}
	if len(labels) > 0 {
		if err := p.add(p.rs, appendStr(p.pairRec(src, dst, kindUnion), labels[0])); err != nil {
			return err
		}
	}
	b := appendU64(p.rec[:0], uint64(src))
	b = appendU64(b, uint64(dst))
	b = append(b, classHandle)
	b = appendU64(b, handle)
	b = append(b, kindRecord)
	b = appendU64(b, p.nextSeq())
	b = binary.AppendUvarint(b, uint64(len(labels)))
	for _, l := range labels {
		b = appendStr(b, l)
	}
	b = binary.AppendUvarint(b, uint64(len(props)))
	for i := range props {
		var err error
		if b, err = appendProp(b, props[i].Key, props[i].Value); err != nil {
			return err
		}
	}
	return p.add(p.rs, b)
}

// Flush implements snaprestore.EdgeHandleSink; nothing is buffered.
func (handleSink[N, W]) Flush() error { return nil }

// streamEdgeHandles streams edgehandles.bin.
func (p *pipeline[N, W]) streamEdgeHandles(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.src.StreamEdgeHandles(handleSink[N, W]{p: p}); err != nil {
		return fmt.Errorf("migrate: stream edgehandles.bin: %w", err)
	}
	return nil
}

// streamCSR streams csr.bin into the slot sort, each weight converted to the
// paged store's encoding.
func (p *pipeline[N, W]) streamCSR(ctx context.Context) (err error) {
	r, err := p.src.CSR()
	if err != nil {
		return fmt.Errorf("migrate: open csr.bin: %w", err)
	}
	defer func() { err = errors.Join(err, r.Close()) }()
	info := r.Info()
	if !info.HasHandles {
		return fmt.Errorf("%w: csr.bin carries no handle column", ErrSourceInvalid)
	}
	return readAll(ctx, r.Read, func(edges []snapstream.CSREdge) error {
		for i := range edges {
			e := &edges[i]
			w, err := p.weight(&info, e.Weight)
			if err != nil {
				return err
			}
			b := appendU64(p.rec[:0], uint64(e.Src))
			b = appendU64(b, uint64(e.Dst))
			b = appendU64(b, e.Handle)
			b = appendU64(b, e.Slot)
			if err := p.add(p.ss, append(b, w...)); err != nil {
				return err
			}
		}
		return nil
	})
}

// weight converts one csr.bin weight to the bytes of the paged store's weight
// encoding: the weight codec's output, or nothing for a weightless store.
// A codec-layout weight is already the codec's output; a dense one is the
// little-endian image of a fixed-size W.
func (p *pipeline[N, W]) weight(info *snapstream.CSRInfo, raw []byte) ([]byte, error) {
	if p.wcodec == nil {
		return nil, nil
	}
	var w W
	switch info.Layout {
	case snapstream.WeightsCodec:
		return raw, nil
	case snapstream.WeightsDense:
		if binary.Size(w) != len(raw) {
			return nil, fmt.Errorf("%w: dense weight of %d bytes for a %d-byte weight type", ErrSourceInvalid, len(raw), binary.Size(w))
		}
		if _, err := binary.Decode(raw, binary.LittleEndian, &w); err != nil {
			return nil, fmt.Errorf("%w: dense weight: %w", ErrSourceInvalid, err)
		}
	case snapstream.WeightsNone:
	default:
		return nil, fmt.Errorf("%w: csr.bin weight layout %d", ErrSourceInvalid, info.Layout)
	}
	out, err := p.wcodec.Encode(p.wbuf[:0], w)
	if err != nil {
		return nil, fmt.Errorf("%w: encode weight: %w", ErrSourceInvalid, err)
	}
	p.wbuf = out
	return out, nil
}

// joinSlots is step 3: it merges the slot sort, in canonical slot order, with
// the cell sort, in ordinal order, and writes every slot with its cell type to
// the pair sort, together with the pair aggregates the join discovers (cell
// types, and the overflow types of occupied cells).
func (p *pipeline[N, W]) joinSlots(ctx context.Context) (err error) {
	sc, err := p.ss.finish(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sc.close()) }()
	p.ss = nil
	lc, err := p.ls.finish(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lc.close()) }()
	p.ls = nil
	var (
		pair    [pairKeyLen]byte
		have    bool
		ordinal uint64
		cell    []byte
		n       uint64
	)
	for sc.valid {
		rec := sc.rec
		if len(rec) < 32 {
			return fmt.Errorf("%w: slot record of %d bytes", ErrScratchCorrupt, len(rec))
		}
		if !have || !bytes.Equal(rec[:pairKeyLen], pair[:]) {
			copy(pair[:], rec[:pairKeyLen])
			have, ordinal = true, 0
		}
		// Skip the cell records of earlier pairs and earlier ordinals: they
		// name no slot.
		for lc.valid && cellBefore(lc.rec, pair[:], ordinal) {
			lc.advance()
		}
		cell = cell[:0]
		hasCell := false
		for lc.valid && cellAt(lc.rec, pair[:], ordinal) {
			r := recReader{b: lc.rec[pairKeyLen+4+8:]}
			name := r.blob()
			if r.err != nil {
				return r.err
			}
			switch {
			case !hasCell:
				cell = append(cell, name...)
				hasCell = true
			case !bytes.Equal(name, cell):
				b := p.rec[:0]
				b = append(b, pair[:]...)
				b = append(b, classPair, kindOverflow)
				b = appendU64(b, p.nextSeq())
				if err := p.add(p.rs, appendBlob(b, name)); err != nil {
					return err
				}
			}
			lc.advance()
		}
		if hasCell {
			b := p.rec[:0]
			b = append(b, pair[:]...)
			b = append(b, classPair, kindUnion)
			b = appendU64(b, p.nextSeq())
			if err := p.add(p.rs, appendBlob(b, cell)); err != nil {
				return err
			}
		}
		// The slot: src ‖ dst ‖ classHandle ‖ handle ‖ kindSlot ‖ pos ‖
		// hasCell ‖ cell ‖ weight.
		b := p.rec[:0]
		b = append(b, pair[:]...)
		b = append(b, classHandle)
		b = append(b, rec[16:24]...) // handle
		b = append(b, kindSlot)
		b = append(b, rec[24:32]...) // pos
		if hasCell {
			b = append(b, 1)
		} else {
			b = append(b, 0)
		}
		b = appendBlob(b, cell)
		b = appendBlob(b, rec[32:])
		if err := p.add(p.rs, b); err != nil {
			return err
		}
		ordinal++
		n++
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		sc.advance()
	}
	if sc.err != nil {
		return sc.err
	}
	return lc.err
}

// cellBefore reports whether the cell record rec sorts before slot ordinal of
// pair.
func cellBefore(rec, pair []byte, ordinal uint64) bool {
	if len(rec) < pairKeyLen+4 {
		return true // malformed; cellAt never matches it, so drop it here
	}
	switch c := compareRecords(rec[:pairKeyLen], pair); {
	case c < 0:
		return true
	case c > 0:
		return false
	}
	return uint64(binary.BigEndian.Uint32(rec[pairKeyLen:])) < ordinal
}

// cellAt reports whether the cell record rec names slot ordinal of pair.
func cellAt(rec, pair []byte, ordinal uint64) bool {
	return len(rec) >= pairKeyLen+4+8 && bytes.Equal(rec[:pairKeyLen], pair) &&
		uint64(binary.BigEndian.Uint32(rec[pairKeyLen:])) == ordinal
}
