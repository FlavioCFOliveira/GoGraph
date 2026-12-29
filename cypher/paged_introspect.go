package cypher

// paged_introspect.go — db.labels(), db.relationshipTypes(), db.propertyKeys()
// and db.schema.visualization() over a store-backed graph (task 3458).
//
// They report the names IN USE by a live entity, not every token ever
// created, computed from the paged store at one snapshot of the newest
// committed state:
//
//   - a label is in use when the count store reports a positive exact node
//     count for it, else when its token-index scan yields one node;
//   - a relationship type likewise, from the (any, type, any) counter or its
//     token-index scan;
//   - a property key is in use when a visible node or relationship carries
//     it: one scan of nodes then relationships, stopped as soon as every
//     property-key token has been seen;
//   - a triple (start label, type, end label) is in use when its counter is
//     positive; where a counter declines, one scan of the relationships finds them.
//
// Names come in token-id order. The snapshot is revocable and validated at
// the end, so a long property-key scan never holds undo beyond the retention
// budget; a revoked scan fails the call with lpg.ErrSnapshotTooOld.

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// introspectCheckEvery is how many records the property-key scan reads
// between two checks of its context.
const introspectCheckEvery = 1024

// pagedIntrospect lists the token names in use in a store-backed graph. It is
// a plain value over the graph, safe for concurrent use.
type pagedIntrospect struct {
	g  *lpg.Graph[string, float64]
	pg *paged.Graph[string, float64]
}

// withSnapshot runs fn at a revocable snapshot of the newest committed state
// and validates the snapshot afterwards.
func (p pagedIntrospect) withSnapshot(ctx context.Context, fn func(s mvcc.Snapshot) ([]string, error)) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snap := p.g.BeginRead()
	defer p.g.EndRead(snap)
	p.g.MarkRevocable(snap)
	names, err := fn(mvcc.Snapshot{StartTS: snap.StartTS()})
	if err != nil {
		return nil, err
	}
	if err := p.g.CheckSnapshot(snap); err != nil {
		return nil, fmt.Errorf("cypher: %w", err)
	}
	return names, nil
}

// tokens returns every token of kind, in id order.
func (p pagedIntrospect) tokens(ctx context.Context, kind record.TokenKind) ([]record.Token, error) {
	var out []record.Token
	for t, err := range p.pg.Tokens().All(ctx, kind) {
		if err != nil {
			return nil, fmt.Errorf("cypher: read %s tokens: %w", kind, err)
		}
		out = append(out, t)
	}
	return out, nil
}

// labels lists the labels carried by at least one node.
func (p pagedIntrospect) labels(ctx context.Context) ([]string, error) {
	return p.withSnapshot(ctx, func(s mvcc.Snapshot) ([]string, error) {
		toks, err := p.labelsAt(ctx, s)
		return tokenNames(toks), err
	})
}

func (p pagedIntrospect) labelsAt(ctx context.Context, s mvcc.Snapshot) ([]record.Token, error) {
	return p.inUse(ctx, s, record.TokenLabel, func(cc kernel.CountCursor, id uint32) (int64, bool, error) {
		return cc.Nodes(ctx, id)
	}, func(c *kernel.LabelScanCursor, id uint32) { c.InitLabel(ctx, s, id, 0, 0) })
}

// relationshipTypes lists the types of at least one relationship.
func (p pagedIntrospect) relationshipTypes(ctx context.Context) ([]string, error) {
	return p.withSnapshot(ctx, func(s mvcc.Snapshot) ([]string, error) {
		toks, err := p.relationshipTypesAt(ctx, s)
		return tokenNames(toks), err
	})
}

func (p pagedIntrospect) relationshipTypesAt(ctx context.Context, s mvcc.Snapshot) ([]record.Token, error) {
	return p.inUse(ctx, s, record.TokenRelType, func(cc kernel.CountCursor, id uint32) (int64, bool, error) {
		return cc.Relationships(ctx, count.AnyLabel, id, count.AnyLabel)
	}, func(c *kernel.LabelScanCursor, id uint32) { c.InitRelType(ctx, s, id, 0, 0) })
}

func tokenNames(toks []record.Token) []string {
	names := make([]string, len(toks))
	for i := range toks {
		names[i] = toks[i].Name
	}
	return names
}

// schemaGraph lists the labels in use and every (start label, type, end label) of at
// least one relationship, by type, start and end label in token-id order.
func (p pagedIntrospect) schemaGraph(ctx context.Context) (labels []string, rels [][3]string, err error) {
	labels, err = p.withSnapshot(ctx, func(s mvcc.Snapshot) ([]string, error) {
		labelToks, err := p.labelsAt(ctx, s)
		if err != nil {
			return nil, err
		}
		typeToks, err := p.relationshipTypesAt(ctx, s)
		if err != nil {
			return nil, err
		}
		cc := p.pg.Kernel().Counts(s, nil)
		triples, exact, err := countedTriples(ctx, cc, labelToks, typeToks)
		if err == nil && !exact {
			triples, err = p.scannedTriples(ctx, s, labelToks, typeToks)
		}
		rels = triples
		return tokenNames(labelToks), err
	})
	if err != nil {
		return nil, nil, err
	}
	return labels, rels, nil
}

// countedTriples reads the triples from the counters of cc. The label at each end is
// asked for first, so a pair is looked up only when both occur with the type. exact is
// false when a counter declines.
func countedTriples(ctx context.Context, cc kernel.CountCursor, labels, types []record.Token) (out [][3]string, exact bool, err error) {
	for _, t := range types {
		var starts, ends []record.Token
		for _, l := range labels {
			n, okOut, err := cc.Relationships(ctx, l.ID, t.ID, count.AnyLabel)
			if err != nil {
				return nil, false, fmt.Errorf("cypher: count relationships of %q: %w", t.Name, err)
			}
			if n > 0 {
				starts = append(starts, l)
			}
			n, okIn, err := cc.Relationships(ctx, count.AnyLabel, t.ID, l.ID)
			if err != nil {
				return nil, false, fmt.Errorf("cypher: count relationships of %q: %w", t.Name, err)
			}
			if n > 0 {
				ends = append(ends, l)
			}
			if !okOut || !okIn {
				return nil, false, nil
			}
		}
		for _, a := range starts {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			for _, b := range ends {
				n, ok, err := cc.Relationships(ctx, a.ID, t.ID, b.ID)
				if err != nil {
					return nil, false, fmt.Errorf("cypher: count relationships of %q: %w", t.Name, err)
				}
				if !ok {
					return nil, false, nil
				}
				if n > 0 {
					out = append(out, [3]string{a.Name, t.Name, b.Name})
				}
			}
		}
	}
	return out, true, nil
}

// scannedTriples reads the triples from every relationship visible at s and the labels
// of its nodes.
func (p pagedIntrospect) scannedTriples(ctx context.Context, s mvcc.Snapshot, labels, types []record.Token) ([][3]string, error) {
	k := p.pg.Kernel()
	nc := k.NodeCursor()
	defer nc.Close()
	labelsOf := func(id uint64, dst []uint32) ([]uint32, error) {
		if ok, err := nc.Single(ctx, s, id); err != nil || !ok {
			return dst[:0], err
		}
		return nc.Labels(dst[:0])
	}
	seen := map[[3]uint32]bool{} // type, start label, end label
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, s, 0, 0)
	var src, dst []uint32
	for i := 0; rc.Next(); i++ {
		if i%introspectCheckEvery == introspectCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var err error
		if src, err = labelsOf(rc.Source(), src); err != nil {
			return nil, fmt.Errorf("cypher: labels of node %d: %w", rc.Source(), err)
		}
		if dst, err = labelsOf(rc.Target(), dst); err != nil {
			return nil, fmt.Errorf("cypher: labels of node %d: %w", rc.Target(), err)
		}
		for _, a := range src {
			for _, b := range dst {
				seen[[3]uint32{rc.Type(), a, b}] = true
			}
		}
	}
	if err := rc.Err(); err != nil {
		return nil, fmt.Errorf("cypher: relationship scan: %w", err)
	}
	names := func(toks []record.Token) map[uint32]string {
		m := make(map[uint32]string, len(toks))
		for i := range toks {
			m[toks[i].ID] = toks[i].Name
		}
		return m
	}
	labelName, typeName := names(labels), names(types)
	out := make([][3]string, 0, len(seen))
	for _, x := range slices.SortedFunc(maps.Keys(seen), func(a, b [3]uint32) int { return slices.Compare(a[:], b[:]) }) {
		out = append(out, [3]string{labelName[x[1]], typeName[x[0]], labelName[x[2]]})
	}
	return out, nil
}

// inUse lists the tokens of kind that counted reports in use (an exact
// positive count) or, where the count store declines, whose token-index scan
// started by initScan yields one entity.
func (p pagedIntrospect) inUse(
	ctx context.Context,
	s mvcc.Snapshot,
	kind record.TokenKind,
	counted func(cc kernel.CountCursor, id uint32) (int64, bool, error),
	initScan func(c *kernel.LabelScanCursor, id uint32),
) ([]record.Token, error) {
	toks, err := p.tokens(ctx, kind)
	if err != nil {
		return nil, err
	}
	k := p.pg.Kernel()
	cc := k.Counts(s, nil)
	cur := k.LabelScanCursor()
	defer cur.Close()
	used := make([]record.Token, 0, len(toks))
	for i := range toks {
		n, exact, err := counted(cc, toks[i].ID)
		if err != nil {
			return nil, fmt.Errorf("cypher: count %s %q: %w", kind, toks[i].Name, err)
		}
		if exact {
			if n > 0 {
				used = append(used, toks[i])
			}
			continue
		}
		initScan(cur, toks[i].ID)
		if cur.Next() {
			used = append(used, toks[i])
			continue
		}
		if err := cur.Err(); err != nil {
			return nil, fmt.Errorf("cypher: scan %s %q: %w", kind, toks[i].Name, err)
		}
	}
	return used, nil
}

// propertyKeys lists the property keys carried by at least one node or
// relationship.
func (p pagedIntrospect) propertyKeys(ctx context.Context) ([]string, error) {
	return p.withSnapshot(ctx, func(s mvcc.Snapshot) ([]string, error) {
		toks, err := p.tokens(ctx, record.TokenPropKey)
		if err != nil {
			return nil, err
		}
		if len(toks) == 0 {
			return nil, nil
		}
		// Token ids are dense from record.FirstTokenID; the set is indexed by
		// id and sized by the largest one.
		var maxID uint32
		for i := range toks {
			maxID = max(maxID, toks[i].ID)
		}
		seen := make([]bool, int(maxID)+1)
		missing := len(toks)
		k := p.pg.Kernel()
		pc := k.PropertyCursor()
		defer pc.Close()
		mark := func() error {
			for pc.Next() {
				if id := pc.Key(); int(id) < len(seen) && !seen[id] {
					seen[id] = true
					missing--
				}
			}
			return pc.Err()
		}
		nc := k.NodeCursor()
		defer nc.Close()
		nc.Scan(ctx, s, 0, 0)
		for i := 0; missing > 0 && nc.Next(); i++ {
			if i%introspectCheckEvery == introspectCheckEvery-1 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if err := nc.Properties(pc); err != nil {
				return nil, fmt.Errorf("cypher: node %d properties: %w", nc.ID(), err)
			}
			if err := mark(); err != nil {
				return nil, fmt.Errorf("cypher: node %d properties: %w", nc.ID(), err)
			}
		}
		if err := nc.Err(); err != nil {
			return nil, fmt.Errorf("cypher: node scan: %w", err)
		}
		rc := k.RelCursor()
		defer rc.Close()
		rc.Scan(ctx, s, 0, 0)
		for i := 0; missing > 0 && rc.Next(); i++ {
			if i%introspectCheckEvery == introspectCheckEvery-1 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			if err := rc.Properties(pc); err != nil {
				return nil, fmt.Errorf("cypher: relationship %d properties: %w", rc.ID(), err)
			}
			if err := mark(); err != nil {
				return nil, fmt.Errorf("cypher: relationship %d properties: %w", rc.ID(), err)
			}
		}
		if err := rc.Err(); err != nil {
			return nil, fmt.Errorf("cypher: relationship scan: %w", err)
		}
		names := make([]string, 0, len(toks)-missing)
		for i := range toks {
			if seen[toks[i].ID] {
				names = append(names, toks[i].Name)
			}
		}
		return names, nil
	})
}
