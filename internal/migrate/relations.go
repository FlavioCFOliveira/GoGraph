package migrate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// relations.go — step 4 (identity) and the relationship stream of the build.
//
// The pair sort is scanned in (src, dst) order. Each slot becomes one
// relationship whose type and properties are what the old engine reported
// for it (cypher/reltype_instance.go, the snaprestore appliers):
//
//   - type: from the slot's edgehandles.bin record when it carries a type;
//     else, for a slot with a handle, from its cell type and the pair's
//     overflow types; else (handle 0) from every cell type of the pair and its
//     overflow types. A relationship of the paged engine has exactly one type,
//     so the type is the one type(r) returned — the smallest name of the set
//     (cypher pickEdgeType) — and a set of more than one name is counted in
//     [Report.MultiTypedRels]. No type at all is the empty type, as the paged
//     engine stores an untyped edge (paged.DefaultRelType).
//   - properties: the edgehandles.bin record's set (it replaces the slot's);
//     else, for a slot without a handle, the pair's properties.bin edge
//     records (a later record of a key replacing an earlier one); else none.
//
// Endpoints are translated to paged ids by walking the identity file twice:
// once in source order during the scan, once in target order after a sort by
// target. A relationship with an endpoint that is no live node is dropped and
// counted in [Report.DroppedRels].

// rels returns the relationship stream of the build. It runs after the node
// stream completed.
func (p *pipeline[N, W]) rels(ctx context.Context) iter.Seq2[*bulk.Rel, error] {
	return func(yield func(*bulk.Rel, error) bool) {
		if err := p.emitRels(ctx, yield); err != nil {
			yield(nil, err)
		}
	}
}

// pairState is the aggregate of the pair being scanned.
type pairState struct {
	overflow map[string]struct{}
	union    map[string]struct{}
	propAt   map[string]int
	props    []bulk.Property
	srcNew   uint64
	srcLive  bool
}

// reset empties the state for a new pair.
func (s *pairState) reset() {
	clear(s.overflow)
	clear(s.union)
	clear(s.propAt)
	clear(s.props)
	s.props = s.props[:0]
}

// handleRecord is the last edgehandles.bin record of the handle being
// scanned.
type handleRecord struct {
	labels []string
	props  []bulk.Property
	handle uint64
	valid  bool
}

// emitRels runs the relationship stream.
func (p *pipeline[N, W]) emitRels(ctx context.Context, yield func(*bulk.Rel, error) bool) (err error) {
	byDst, err := p.resolveSources(ctx)
	if err != nil {
		return err
	}
	c, err := byDst.finish(ctx)
	if err != nil {
		byDst.release()
		return err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	ids, err := openIDMap(p.idPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, ids.close()) }()
	crashpoint.Breakpoint(CrashpointIdentity)
	var (
		rel   bulk.Rel
		props []bulk.Property
		next  = pagefile.FirstID // the id the build gives the next relationship (D550)
	)
	for c.valid {
		r := recReader{b: c.rec}
		dst := r.u64()
		_ = r.u64() // seq: order only
		rel.Src = r.u64()
		handle := r.u64()
		rel.Type = r.str()
		rel.Weight = r.blob()
		props = decodeProps(&r, props[:0])
		if r.err != nil {
			return r.err
		}
		dstNew, ok := ids.lookup(dst)
		if ids.err != nil {
			return ids.err
		}
		if !ok {
			p.stats.DroppedRels++
			c.advance()
			continue
		}
		rel.Dst, rel.Props = dstNew, props
		if handle != 0 {
			if _, ok := p.refs[handle]; ok {
				p.refs[handle] = next
			}
		}
		next++
		if !yield(&rel, nil) {
			return nil
		}
		p.stats.Rels++
		if p.stats.Rels%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		c.advance()
	}
	return c.err
}

// resolveSources scans the pair sort, resolves every slot to one
// relationship, translates its source, and returns the sort of the
// relationships by target.
func (p *pipeline[N, W]) resolveSources(ctx context.Context) (s *sorter, err error) {
	c, err := p.rs.finish(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	p.rs = nil
	ids, err := openIDMap(p.idPath)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, ids.close()) }()
	out, err := newSorter(p.runDir, "rels-by-target", p.chunk, compareRecords)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			out.release()
		}
	}()
	ps := pairState{
		overflow: make(map[string]struct{}),
		union:    make(map[string]struct{}),
		propAt:   make(map[string]int),
	}
	var (
		pair [pairKeyLen]byte
		have bool
		hr   handleRecord
		n    uint64
	)
	for c.valid {
		rec := c.rec
		if len(rec) < pairKeyLen+1 {
			return nil, fmt.Errorf("%w: pair record of %d bytes", ErrScratchCorrupt, len(rec))
		}
		if !have || !bytes.Equal(rec[:pairKeyLen], pair[:]) {
			copy(pair[:], rec[:pairKeyLen])
			have = true
			ps.reset()
			hr.valid = false
			ps.srcNew, ps.srcLive = ids.lookup(binary.BigEndian.Uint64(pair[:8]))
			if ids.err != nil {
				return nil, ids.err
			}
		}
		r := recReader{b: rec[pairKeyLen:]}
		switch class := r.u8(); class {
		case classPair:
			kind := r.u8()
			_ = r.u64() // seq: order only
			switch kind {
			case kindOverflow:
				ps.overflow[r.str()] = struct{}{}
			case kindUnion:
				ps.union[r.str()] = struct{}{}
			case kindPairProp:
				k := r.str()
				v := r.value()
				if i, ok := ps.propAt[k]; ok {
					ps.props[i].Value = v
				} else if r.err == nil {
					ps.propAt[k] = len(ps.props)
					ps.props = append(ps.props, bulk.Property{Key: k, Value: v})
				}
			default:
				return nil, fmt.Errorf("%w: pair fact kind %d", ErrScratchCorrupt, kind)
			}
		case classHandle:
			handle := r.u64()
			kind := r.u8()
			_ = r.u64() // seq or pos: order only
			switch kind {
			case kindRecord:
				hr.handle, hr.valid = handle, true
				hr.labels = hr.labels[:0]
				for i := decodeCount(&r); i > 0 && r.err == nil; i-- {
					hr.labels = append(hr.labels, r.str())
				}
				hr.props = decodeProps(&r, hr.props[:0])
			case kindSlot:
				hasCell := r.u8() == 1
				cell := r.str()
				w := r.blob()
				if r.err != nil {
					return nil, r.err
				}
				var rec *handleRecord
				if hr.valid && hr.handle == handle {
					rec = &hr
				}
				if err := p.emitSlot(out, &ps, pair[:], handle, rec, hasCell, cell, w); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("%w: handle fact kind %d", ErrScratchCorrupt, kind)
			}
		default:
			return nil, fmt.Errorf("%w: pair fact class %d", ErrScratchCorrupt, class)
		}
		if r.err != nil {
			return nil, r.err
		}
		n++
		if n%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		c.advance()
	}
	if c.err != nil {
		return nil, c.err
	}
	return out, nil
}

// emitSlot resolves one slot of the pair to its relationship and adds it to
// the by-target sort: dst ‖ seq ‖ srcNew ‖ handle ‖ type ‖ weight ‖ props.
func (p *pipeline[N, W]) emitSlot(out *sorter, ps *pairState, pair []byte, handle uint64, hr *handleRecord, hasCell bool, cell string, weight []byte) error {
	if !ps.srcLive {
		p.stats.DroppedRels++
		return nil
	}
	var (
		typ   string
		names int
	)
	switch {
	case hr != nil && len(hr.labels) > 0:
		typ, names = typeOfList(hr.labels)
	case handle != 0:
		typ, names = typeOfSets(cell, hasCell, ps.overflow, nil)
	default:
		typ, names = typeOfSets("", false, ps.union, ps.overflow)
	}
	if names > 1 {
		p.stats.MultiTypedRels++
	}
	var props []bulk.Property
	switch {
	case hr != nil:
		props = hr.props
	case handle == 0:
		props = ps.props
	}
	b := p.rec[:0]
	b = append(b, pair[8:16]...)
	b = appendU64(b, p.nextSeq())
	b = appendU64(b, ps.srcNew)
	b = appendU64(b, handle)
	b = appendStr(b, typ)
	b = appendBlob(b, weight)
	b = binary.AppendUvarint(b, uint64(len(props)))
	for i := range props {
		var err error
		if b, err = appendProp(b, props[i].Key, props[i].Value); err != nil {
			return err
		}
	}
	return p.add(out, b)
}

// minName folds name into the running minimum best (found: best is set).
func minName(best string, found bool, name string) (string, bool) {
	if !found || name < best {
		return name, true
	}
	return best, found
}

// typeOfList returns the smallest name of list and its number of distinct
// names (a record's types: a handful, compared pairwise).
func typeOfList(list []string) (string, int) {
	var (
		best  string
		found bool
		n     int
	)
	for i, name := range list {
		best, found = minName(best, found, name)
		dup := false
		for _, prev := range list[:i] {
			if prev == name {
				dup = true
				break
			}
		}
		if !dup {
			n++
		}
	}
	return best, n
}

// typeOfSets returns the smallest name of own (when hasOwn), a and b together,
// and their number of distinct names.
func typeOfSets(own string, hasOwn bool, a, b map[string]struct{}) (string, int) {
	var (
		best  string
		found bool
	)
	n := len(a)
	for name := range a {
		best, found = minName(best, found, name)
	}
	for name := range b {
		if _, dup := a[name]; !dup {
			n++
			best, found = minName(best, found, name)
		}
	}
	if hasOwn {
		_, inA := a[own]
		_, inB := b[own]
		if !inA && !inB {
			n++
		}
		best, _ = minName(best, found, own)
	}
	return best, n
}

// decodeCount reads a uvarint element count, bounded by the record's
// remaining bytes (every element takes at least one byte).
func decodeCount(r *recReader) uint64 {
	n, k := binary.Uvarint(r.b)
	if k <= 0 || n > uint64(len(r.b)-k) { //nolint:gosec // G115: len(r.b)-k >= 0 once k > 0
		r.fail("element count")
		return 0
	}
	r.b = r.b[k:]
	return n
}

// decodeProps reads a property list written by appendProp calls after a
// uvarint count, appending to dst.
func decodeProps(r *recReader, dst []bulk.Property) []bulk.Property {
	for i := decodeCount(r); i > 0 && r.err == nil; i-- {
		k := r.str()
		v := r.value()
		if r.err == nil {
			dst = append(dst, bulk.Property{Key: k, Value: v})
		}
	}
	return dst
}
