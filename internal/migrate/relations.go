package migrate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// relations.go — step 4 (identity) and the relationship stream of the build.
//
// The pair sort is scanned in pair order. Each old relationship becomes one
// paged relationship per type it carried (user decision 551): same endpoints,
// weight and properties. Its types and properties are what the previous
// engine reported for it (cypher/reltype_instance.go, the snaprestore
// appliers):
//
//   - types: the types of its edgehandles.bin record when it has any; else,
//     for a slot with a handle, its cell type (a per-slot record, or the
//     first version-1 pair type) and the pair's overflow types; else
//     (handle 0) every cell type of the pair and its overflow types. No type
//     at all is the empty type, as the paged engine stores an untyped edge
//     (paged.DefaultRelType). A relationship with n > 1 types is counted in
//     [Report.SplitRels] and adds n-1 to [Report.SplitAddedRels].
//   - properties: the edgehandles.bin record's set (it replaces the slot's);
//     else the pair's properties.bin edge records (a later record of a key
//     replacing an earlier one) for a slot without a handle, or for every
//     slot before manifest version 6; else none.
//
// A legacy undirected store is folded as the previous engine's recovery did
// (store/recovery legacy_fold.go): per unordered pair lo < hi and handle, one
// relationship lo→hi — the lo→hi arc, or the hi→lo arc re-oriented when it
// has no lo→hi mirror — whose types, properties and overflow types are the
// lo→hi direction's, completed by the hi→lo direction's where lo→hi holds
// none. Two directions that both hold a value and disagree (a cell type, a
// record's type set, the overflow set, a property of one relationship, or,
// for a history written before rmp #3138, a pair property) fail the
// migration with an error wrapping ErrLegacyMirrorConflict, as that
// recovery refuses the store. A self-loop has one direction.
//
// Endpoints are translated to paged ids by walking the identity file twice:
// once in source order during the scan (the source of every relationship is
// the pair's first id), once in target order after a sort by target. A
// relationship with an endpoint that is no live node is dropped and counted
// in [Report.DroppedRels].

// legacyConflictLimit bounds how many folding conflicts the error names.
const legacyConflictLimit = 16

// rels returns the relationship stream of the build. It runs after the node
// stream completed.
func (p *pipeline[N, W]) rels(ctx context.Context) iter.Seq2[*bulk.Rel, error] {
	return func(yield func(*bulk.Rel, error) bool) {
		if err := p.emitRels(ctx, yield); err != nil {
			yield(nil, err)
		}
	}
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
			if refs, ok := p.refs[handle]; ok {
				p.refs[handle] = append(refs, RelRef{ID: next, Type: rel.Type})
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

// side is one direction's aggregate of the pair being scanned (a pair that
// is not folded has only side dirFwd).
type side struct {
	overflow map[string]struct{}
	union    map[string]struct{}
	propAt   map[string]int
	props    []bulk.Property
	// first is the first version-1 pair type, which fills every cell.
	first    string
	hasFirst bool
}

// reset empties the side for a new pair.
func (s *side) reset() {
	clear(s.overflow)
	clear(s.union)
	clear(s.propAt)
	clear(s.props)
	s.props = s.props[:0]
	s.first, s.hasFirst = "", false
}

// handleRecord is the last edgehandles.bin record of one direction of the
// handle being scanned.
type handleRecord struct {
	labels []string
	props  []bulk.Property
	valid  bool
}

// arc is the first slot of one direction of the handle being folded.
type arc struct {
	cell    string
	weight  []byte
	hasCell bool
	valid   bool
}

// scanState is the state of one pair-sort scan.
type scanState struct {
	out    *sorter
	sides  [2]side
	hr     [2]handleRecord
	arcs   [2]arc
	types  []string
	props  []bulk.Property
	a, b   uint64
	srcNew uint64
	handle uint64
	live   bool
	inGrp  bool
}

// resolveSources scans the pair sort, resolves every slot to its
// relationships, translates their source, and returns the sort of the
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
	st := &scanState{out: out}
	for d := range st.sides {
		st.sides[d] = side{
			overflow: make(map[string]struct{}), union: make(map[string]struct{}), propAt: make(map[string]int),
		}
	}
	var (
		pair [pairKeyLen]byte
		have bool
		n    uint64
	)
	for c.valid {
		rec := c.rec
		if len(rec) < pairKeyLen+1 {
			return nil, fmt.Errorf("%w: pair record of %d bytes", ErrScratchCorrupt, len(rec))
		}
		if !have || !bytes.Equal(rec[:pairKeyLen], pair[:]) {
			if have {
				if err := p.endPair(st); err != nil {
					return nil, err
				}
			}
			copy(pair[:], rec[:pairKeyLen])
			have = true
			st.a, st.b = binary.BigEndian.Uint64(pair[:8]), binary.BigEndian.Uint64(pair[8:])
			for d := range st.sides {
				st.sides[d].reset()
			}
			st.srcNew, st.live = ids.lookup(st.a)
			if ids.err != nil {
				return nil, ids.err
			}
		}
		if err := p.scanRecord(st, rec[pairKeyLen:]); err != nil {
			return nil, err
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
	if have {
		if err := p.endPair(st); err != nil {
			return nil, err
		}
	}
	if p.nConflicts > 0 {
		msg := strings.Join(p.conflicts, "; ")
		if more := p.nConflicts - len(p.conflicts); more > 0 {
			msg = fmt.Sprintf("%s; and %d more", msg, more)
		}
		return nil, fmt.Errorf("migrate: %w: %d conflicts: %s", ErrLegacyMirrorConflict, p.nConflicts, msg)
	}
	return out, nil
}

// scanRecord applies one pair-sort record (after its pair key) to st.
func (p *pipeline[N, W]) scanRecord(st *scanState, body []byte) error {
	r := recReader{b: body}
	switch class := r.u8(); class {
	case classPair:
		kind, dir := r.u8(), r.u8()
		_ = r.u64() // seq: order only
		if dir > dirRev {
			return fmt.Errorf("%w: direction %d", ErrScratchCorrupt, dir)
		}
		sd := &st.sides[dir]
		switch kind {
		case kindOverflow:
			sd.overflow[r.str()] = struct{}{}
			p.overflow = true
		case kindUnion:
			sd.union[r.str()] = struct{}{}
		case kindPairProp:
			k := r.str()
			v := r.value()
			if i, ok := sd.propAt[k]; ok {
				sd.props[i].Value = v
			} else if r.err == nil {
				sd.propAt[k] = len(sd.props)
				sd.props = append(sd.props, bulk.Property{Key: k, Value: v})
			}
		case kindPairLabel:
			name := r.str()
			switch {
			case !sd.hasFirst:
				sd.first, sd.hasFirst = name, true
				sd.union[name] = struct{}{}
			case name != sd.first:
				sd.overflow[name] = struct{}{}
				p.overflow = true
			}
		default:
			return fmt.Errorf("%w: pair fact kind %d", ErrScratchCorrupt, kind)
		}
	case classHandle:
		handle := r.u64()
		kind, dir := r.u8(), r.u8()
		_ = r.u64() // seq or pos: order only
		if dir > dirRev {
			return fmt.Errorf("%w: direction %d", ErrScratchCorrupt, dir)
		}
		if !st.inGrp || st.handle != handle {
			if err := p.endGroup(st); err != nil {
				return err
			}
			st.inGrp, st.handle = true, handle
		}
		switch kind {
		case kindRecord:
			hr := &st.hr[dir]
			hr.valid = true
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
				return r.err
			}
			if err := p.slot(st, dir, hasCell, cell, w); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: handle fact kind %d", ErrScratchCorrupt, kind)
		}
	default:
		return fmt.Errorf("%w: pair fact class %d", ErrScratchCorrupt, class)
	}
	return r.err
}

// slot handles one slot of the current handle group.
func (p *pipeline[N, W]) slot(st *scanState, dir byte, hasCell bool, cell string, w []byte) error {
	if !p.fold || st.handle == 0 || st.a == st.b {
		// Not folded (an ordinary pair, a handle-less arc, a self-loop): the
		// slot is one relationship, oriented a→b.
		st.types = p.sideTypes(st, dir, hasCell, cell, st.types[:0])
		return p.emit(st, st.types, w, p.sideProps(st, dir))
	}
	a := &st.arcs[dir]
	if a.valid {
		// A second arc of one direction with the same handle: the previous
		// engine's fold keyed arcs by handle and kept one; it is kept here as
		// its own relationship rather than lost.
		st.types = p.sideTypes(st, dir, hasCell, cell, st.types[:0])
		return p.emit(st, st.types, w, p.sideProps(st, dir))
	}
	a.valid, a.hasCell, a.cell = true, hasCell, cell
	a.weight = append(a.weight[:0], w...)
	return nil
}

// endGroup completes the handle group being scanned: the fold of its two
// directions, then the reset.
func (p *pipeline[N, W]) endGroup(st *scanState) error {
	if !st.inGrp {
		return nil
	}
	var err error
	if f, r := &st.arcs[dirFwd], &st.arcs[dirRev]; f.valid || r.valid {
		err = p.foldGroup(st)
	}
	for d := range st.hr {
		st.hr[d].valid = false
		st.arcs[d].valid = false
	}
	st.inGrp = false
	return err
}

// endPair completes the pair being scanned: its last handle group and, when
// folding, the pair-level conflict checks.
func (p *pipeline[N, W]) endPair(st *scanState) error {
	if err := p.endGroup(st); err != nil {
		return err
	}
	if !p.fold || st.a == st.b {
		return nil
	}
	f, r := &st.sides[dirFwd], &st.sides[dirRev]
	if len(f.overflow) > 0 && len(r.overflow) > 0 && !sameSet(f.overflow, r.overflow) {
		p.conflict(st, "relationship types")
	}
	if p.compat {
		for _, k := range conflictingProps(f.props, r.props) {
			p.conflict(st, fmt.Sprintf("property %q", k))
		}
	}
	return nil
}

// conflict records one folding conflict of the current pair.
func (p *pipeline[N, W]) conflict(st *scanState, what string) {
	p.nConflicts++
	if len(p.conflicts) < legacyConflictLimit {
		p.conflicts = append(p.conflicts, fmt.Sprintf("(%d)-(%d) %s", st.a, st.b, what))
	}
}

// cellType returns the cell type of a slot of direction dir: its per-slot
// cell, or the first version-1 pair type.
func (st *scanState) cellType(dir byte, hasCell bool, cell string) (string, bool) {
	if hasCell {
		return cell, true
	}
	sd := &st.sides[dir]
	return sd.first, sd.hasFirst
}

// sideTypes appends to dst the types the previous engine reported for one
// slot of direction dir of the current handle group, unfolded.
func (p *pipeline[N, W]) sideTypes(st *scanState, dir byte, hasCell bool, cell string, dst []string) (types []string) {
	sd := &st.sides[dir]
	if hr := &st.hr[dir]; hr.valid && len(hr.labels) > 0 {
		if t, ok := st.cellType(dir, hasCell, cell); ok && t != "" {
			p.pairTyped = true // both an operation by its handle and one on its pair gave it a type
		}
		return append(dst, hr.labels...)
	}
	defer func(n int) { p.pairTyped = p.pairTyped || len(types) > n }(len(dst))
	if st.handle != 0 {
		if t, ok := st.cellType(dir, hasCell, cell); ok {
			dst = append(dst, t)
		}
		for t := range sd.overflow {
			dst = append(dst, t)
		}
		return dst
	}
	for t := range sd.union {
		dst = append(dst, t)
	}
	for t := range sd.overflow {
		dst = append(dst, t)
	}
	return dst
}

// sideProps returns the properties the previous engine held for one slot of
// direction dir of the current handle group.
func (p *pipeline[N, W]) sideProps(st *scanState, dir byte) []bulk.Property {
	switch {
	case st.hr[dir].valid:
		return st.hr[dir].props
	case st.handle == 0 || !p.slotProps:
		return st.sides[dir].props
	}
	return nil
}

// foldGroup folds the two directions of the current handle group, h ≠ 0 of
// an unordered pair lo < hi, into one relationship lo→hi , after the
// conflict checks, as the previous engine's recovery did.
func (p *pipeline[N, W]) foldGroup(st *scanState) error {
	f, r := &st.arcs[dirFwd], &st.arcs[dirRev]
	var (
		ht    [2][]string
		ct    [2]string
		props [2][]bulk.Property
	)
	for d, a := range []*arc{f, r} {
		if !a.valid {
			continue
		}
		if hr := &st.hr[d]; hr.valid {
			ht[d] = hr.labels
		}
		ct[d], _ = st.cellType(byte(d), a.hasCell, a.cell)
		props[d] = p.sideProps(st, byte(d))
	}
	if f.valid && r.valid {
		if (ct[0] != "" && ct[1] != "" && ct[0] != ct[1]) ||
			(len(ht[0]) > 0 && len(ht[1]) > 0 && !sameList(ht[0], ht[1])) {
			p.conflict(st, fmt.Sprintf("relationship %d type", st.handle))
		}
		for _, k := range conflictingProps(props[0], props[1]) {
			p.conflict(st, fmt.Sprintf("property %q", k))
		}
	}
	weight := f.weight
	if !f.valid {
		weight = r.weight
	}
	types := st.types[:0]
	switch {
	case len(ht[0]) > 0:
		types = append(types, ht[0]...)
	case len(ht[1]) > 0:
		types = append(types, ht[1]...)
	default:
		if ct[0] != "" {
			types = append(types, ct[0])
		} else if ct[1] != "" {
			types = append(types, ct[1])
		}
		overflow := st.sides[dirFwd].overflow
		if len(overflow) == 0 {
			overflow = st.sides[dirRev].overflow
		}
		for t := range overflow {
			types = append(types, t)
		}
		p.pairTyped = p.pairTyped || len(types) > 0
	}
	st.types = types
	merged := st.props[:0]
	merged = append(merged, props[0]...)
	for _, pr := range props[1] {
		if !slices.ContainsFunc(props[0], func(x bulk.Property) bool { return x.Key == pr.Key }) {
			merged = append(merged, pr)
		}
	}
	st.props = merged
	return p.emit(st, types, weight, merged)
}

// emit adds one old relationship of the current pair, a→b, to the by-target
// sort: one record per distinct type, in ascending type order, each
// dst ‖ seq ‖ srcNew ‖ handle ‖ type ‖ weight ‖ props.
func (p *pipeline[N, W]) emit(st *scanState, types []string, weight []byte, props []bulk.Property) error {
	if !st.live {
		p.stats.DroppedRels++
		return nil
	}
	slices.Sort(types)
	types = slices.Compact(types)
	if len(types) == 0 {
		types = append(types, "")
	}
	if len(types) > 1 {
		p.stats.SplitRels++
		p.stats.SplitAddedRels += uint64(len(types) - 1) //nolint:gosec // G115: len(types) > 1, checked above
	}
	for _, t := range types {
		b := appendU64(p.rec[:0], st.b)
		b = appendU64(b, p.nextSeq())
		b = appendU64(b, st.srcNew)
		b = appendU64(b, st.handle)
		b = appendStr(b, t)
		b = appendBlob(b, weight)
		b = binary.AppendUvarint(b, uint64(len(props)))
		for i := range props {
			var err error
			if b, err = appendProp(b, props[i].Key, props[i].Value); err != nil {
				return err
			}
		}
		if err := p.add(st.out, b); err != nil {
			return err
		}
	}
	return nil
}

// sameSet reports whether a and b hold the same names.
func sameSet(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// sameList reports whether a and b hold the same set of names.
func sameList(a, b []string) bool {
	for _, x := range a {
		if !slices.Contains(b, x) {
			return false
		}
	}
	for _, y := range b {
		if !slices.Contains(a, y) {
			return false
		}
	}
	return true
}

// conflictingProps returns, sorted, the keys a and b both hold with
// different values.
func conflictingProps(a, b []bulk.Property) []string {
	var out []string
	for _, x := range a {
		for _, y := range b {
			if x.Key == y.Key && !sameValue(x.Value, y.Value) {
				out = append(out, x.Key)
			}
		}
	}
	slices.Sort(out)
	return out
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
