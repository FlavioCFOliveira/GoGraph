package exec

// merge_search_paged.go — the match phase of MERGE over the paged engine reads each candidate
// once (rmp #4232).
//
// The scan of a label, or the seek of a property index, reads the version of a node that the
// snapshot sees to check its index entry. That version has the labels and the properties, so
// the pattern is decided on it, where it lies: labels and property keys are compared by their
// tokens and values by their stored form. A candidate that does not match costs no second read
// and no object. Only a node with a part in an overflow chain is read again.
//
// The search reads at the snapshot of the statement ([PagedSource.PagedSnapshot]), which sees
// every write that the transaction has made before the search starts, and no uncommitted write
// of another (rmp #2365). The search itself writes nothing.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/propeq"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// mergeReadSource is implemented by a mutator over the paged engine: it gives the source that
// the statement of the mutator reads through. MERGE then finds its nodes with
// [searchMergeNodesPaged]; with another mutator it asks for the parts of each candidate.
type mergeReadSource interface{ MergeReadSource() PagedSource }

// mergeMatch decides whether a node matches the pattern of one search. It belongs to the
// goroutine of the search.
type mergeMatch struct {
	k      *kernel.Kernel
	snap   mvcc.Snapshot
	labels []uint32 // the tokens to test; none after a scan of the labels, which has tested them
	props  []propLiteral
	keys   []uint32               // the tokens of the keys of props, one for one
	pc     *kernel.PropertyCursor // nil until a node must be read again
	toks   []uint32               // scratch
	rows   []Row
	mem    *rowMemory
}

// searchMergeNodesPaged is [searchMergeNodes] over src.
func searchMergeNodesPaged(ctx context.Context, src PagedSource, probe *mergeProbeSlot, labels []string, props []propLiteral, mem *rowMemory) ([]Row, error) {
	ts := src.PagedTokens()
	toks, known, err := pagedTokens(ctx, ts, record.TokenLabel, labels, make([]uint32, 0, len(labels)))
	if err != nil || !known {
		return nil, err // a label that was never created is carried by no node
	}
	slices.Sort(toks)
	toks = slices.Compact(toks)
	m := &mergeMatch{k: src.PagedKernel(), snap: src.PagedSnapshot(), props: props, keys: make([]uint32, len(props)), mem: mem}
	for i := range props {
		var ok bool
		if m.keys[i], ok, err = pagedToken(ctx, ts, record.TokenPropKey, props[i].key); err != nil || !ok {
			return nil, err // likewise a key
		}
	}
	defer func() {
		if m.pc != nil {
			m.pc.Close()
		}
	}()
	if p, v, ok := probe.paged(labels, props); ok {
		m.labels = toks
		served, serr := m.seek(ctx, p, v)
		if serr != nil {
			return nil, serr
		}
		if served {
			return m.rows, nil
		}
		m.labels = nil
	}
	if err := m.scan(ctx, toks); err != nil {
		return nil, err
	}
	return m.rows, nil
}

// paged returns the index lookup of the pattern and the value to look for, when the probe of s
// is one over the paged engine.
func (s *mergeProbeSlot) paged(labels []string, props []propLiteral) (*PagedPropIndex, lpg.PropertyValue, bool) {
	probe, v, ok := s.probeFor(labels, props)
	if !ok {
		return nil, v, false
	}
	p, ok := probe.(*PagedPropIndex)
	return p, v, ok
}

// scan looks through the nodes that carry every label of labels, in ascending order of their
// ids, or through every node when there is none.
func (m *mergeMatch) scan(ctx context.Context, labels []uint32) error {
	if len(labels) == 0 {
		nc := m.k.NodeCursor()
		defer nc.Close()
		nc.Scan(ctx, m.snap, 0, 0)
		for n := 1; nc.Next(); n++ {
			v, whole := nodeseam.NodeVersion(nc)
			if err := m.take(ctx, n, nc.ID(), &v, whole); err != nil {
				return err
			}
		}
		if err := nc.Err(); err != nil {
			return fmt.Errorf("exec: paged node scan of MERGE: %w", err)
		}
		return nil
	}
	lc := m.k.LabelScanCursor()
	defer lc.Close()
	lc.InitLabels(ctx, m.snap, labels, 0, 0)
	if len(m.props) > 0 {
		lc.ReadWhole()
	}
	for n := 1; lc.Next(); n++ {
		var v nodeseam.Version
		whole := len(m.props) == 0 // the scan has decided the whole pattern
		if !whole {
			v, whole = nodeseam.ScanVersion(lc)
		}
		if err := m.take(ctx, n, lc.ID(), &v, whole); err != nil {
			return err
		}
	}
	if err := lc.Err(); err != nil {
		return fmt.Errorf("exec: paged label scan of MERGE: %w", err)
	}
	return nil
}

// seek looks through the nodes that the index of p gives for v. served is false when the index
// cannot answer at the snapshot or for a value of that kind: the search then scans.
func (m *mergeMatch) seek(ctx context.Context, p *PagedPropIndex, v lpg.PropertyValue) (served bool, err error) {
	idx, ok, err := p.Resolve(ctx)
	if errors.Is(err, ErrPagedIndexUnavailable) {
		return false, nil
	}
	if err != nil || !ok {
		return err == nil, err
	}
	sc := m.k.IndexSeekCursor()
	defer sc.Close()
	sc.SeekEqual(ctx, m.snap, idx, v)
	for n := 1; sc.Next(); n++ {
		ver, whole := nodeseam.SeekVersion(sc)
		if err := m.take(ctx, n, sc.ID(), &ver, whole); err != nil {
			return false, err
		}
	}
	err = sc.Err()
	if errors.Is(err, index.ErrUnsupportedSeek) {
		return false, nil // before the first node
	}
	if err != nil {
		return false, fmt.Errorf("exec: paged seek of %s(%s) of MERGE: %w", p.token, p.prop, err)
	}
	// An integer and a float that are equal lie in two ranges of the index. The matches go out
	// in ascending order of their ids, as those of a scan do.
	slices.SortFunc(m.rows, func(a, b Row) int {
		x, _ := a[0].(expr.IntegerValue)
		y, _ := b[0].(expr.IntegerValue)
		return cmp.Compare(x, y)
	})
	return true, nil
}

// take keeps node id, the nth candidate, when it matches. v is its version when whole is true.
func (m *mergeMatch) take(ctx context.Context, n int, id uint64, v *nodeseam.Version, whole bool) error {
	if n%pagedScanCheckEvery == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	matches, decided := false, false
	var err error
	if whole {
		if matches, decided, err = m.version(v); err != nil {
			return fmt.Errorf("exec: node %d of MERGE: %w", id, err)
		}
	}
	if !decided {
		if matches, err = m.read(ctx, id); err != nil {
			return fmt.Errorf("exec: node %d of MERGE: %w", id, err)
		}
	}
	if !matches {
		return nil
	}
	row := Row{expr.IntegerValue(int64(id))} //nolint:gosec // G115: node ids are below 2^48 (format §2)
	if err := m.mem.keep(row); err != nil {
		return err
	}
	m.rows = append(m.rows, row)
	return nil
}

// version decides on v without a read; decided is false when a value of the pattern stands
// against one that is stored in a chain.
func (m *mergeMatch) version(v *nodeseam.Version) (matches, decided bool, err error) {
	for _, l := range m.labels {
		if has, _ := v.Labels.Has(l); !has {
			return false, true, nil // a version with chained labels is not whole
		}
	}
	decided = true
	for i := range m.props {
		e, found, err := record.FindProp(v.Props, m.keys[i])
		if err != nil {
			return false, false, err
		}
		if !found {
			return false, true, nil
		}
		eq, known, err := entryEquals(e, m.props[i].value)
		if err != nil {
			return false, false, err
		}
		if !known {
			decided = false // another property may still differ
		} else if !eq {
			return false, true, nil
		}
	}
	return true, decided, nil
}

// read decides on node id with a read of its own.
func (m *mergeMatch) read(ctx context.Context, id uint64) (bool, error) {
	if m.pc == nil {
		m.pc = m.k.PropertyCursor()
	}
	exists, err := m.pc.InitNode(ctx, m.snap, id)
	if err != nil || !exists {
		return false, err
	}
	if len(m.labels) > 0 {
		if m.toks, err = m.pc.Labels(m.toks[:0]); err != nil {
			return false, err
		}
		for _, l := range m.labels {
			if !slices.Contains(m.toks, l) {
				return false, nil
			}
		}
	}
	for i := range m.props {
		found, err := m.pc.Find(m.keys[i])
		if err != nil || !found {
			return false, err
		}
		eq, known, err := entryEquals(m.pc.Entry(), m.props[i].value)
		if err == nil && !known {
			var stored lpg.PropertyValue
			if stored, err = m.pc.Value(); err == nil {
				eq = propeq.Equal(m.props[i].value, stored)
			}
		}
		if err != nil || !eq {
			return false, err
		}
	}
	return true, nil
}

// entryEquals is [propeq.Equal] of want and the stored value e. It makes no object for a
// number, a string, a boolean or a date, nor for a value of another kind than want. known is
// false for a value in a chain.
func entryEquals(e record.PropEntry, want lpg.PropertyValue) (eq, known bool, err error) {
	switch e.Kind {
	case record.KindInt64:
		if i, ok := e.Int64(); ok {
			return propeq.EqualInt64(want, i), true, nil
		}
	case record.KindFloat64:
		if f, ok := e.Float64(); ok {
			return propeq.EqualFloat64(want, f), true, nil
		}
	case record.KindString:
		if text, ok := e.Text(); ok {
			s, isString := want.String()
			return isString && string(text) == s, true, nil
		}
	}
	if lpg.PropertyKind(e.Kind) != want.Kind() {
		return false, true, nil // numbers are the one pair of kinds that can be equal
	}
	switch e.Kind {
	case record.KindBool:
		if b, ok := e.Bool(); ok {
			w, _ := want.Bool()
			return b == w, true, nil
		}
	case record.KindTemporal:
		if days, ok := e.DateDays(); ok {
			w, _ := want.Temporal()
			return w.Kind == lpg.TemporalDate && w.Days == days, true, nil
		}
	}
	if e.OutOfLine {
		return false, false, nil
	}
	v, err := record.DecodeValue(e.Kind, e.Data)
	if err != nil {
		return false, false, err
	}
	return propeq.Equal(want, v), true, nil
}
