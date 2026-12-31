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
//   - a triple (start label, type, end label) is in use when a visible
//     relationship of the type has the labels at its ends: one scan of the relationships, whose
//     result serves every later call until a commit that can change it.
//
// Names come in token-id order. The snapshot is revocable and validated at
// the end, so a long property-key scan never holds undo beyond the retention
// budget; a revoked scan fails the call with lpg.ErrSnapshotTooOld.

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"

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
	// kept holds the triples that the last call read ([pagedIntrospect.triplesAt]); nil keeps none.
	kept *atomic.Pointer[schemaTriples]
}

// schemaTriples are the triples (type, start label, end label) in use at the snapshot at, ascending. It is
// immutable.
type schemaTriples struct {
	ids [][3]uint32
	at  uint64
}

// maxKeptTriples bounds the triples that an engine keeps, at 12 bytes each.
const maxKeptTriples = 1 << 16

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
		return cc.Relationships(ctx, id)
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
	var triples *schemaTriples
	var labelToks, typeToks []record.Token
	labels, err = p.withSnapshot(ctx, func(s mvcc.Snapshot) ([]string, error) {
		var err error
		if labelToks, err = p.labelsAt(ctx, s); err != nil {
			return nil, err
		}
		if typeToks, err = p.relationshipTypesAt(ctx, s); err != nil {
			return nil, err
		}
		triples, err = p.triplesAt(ctx, s, labelToks, typeToks)
		return tokenNames(labelToks), err
	})
	if err != nil {
		return nil, nil, err
	}
	p.keep(triples) // the snapshot has held to the end of the read
	return labels, triples.names(labelToks, typeToks), nil
}

// keep keeps x for the calls after this one, unless a newer one is kept.
func (p pagedIntrospect) keep(x *schemaTriples) {
	if p.kept == nil || len(x.ids) > maxKeptTriples {
		return
	}
	for {
		old := p.kept.Load()
		if old != nil && old.at >= x.at || p.kept.CompareAndSwap(old, x) {
			return
		}
	}
}

// names returns the triples as (start label, type, end label). labels and types are those in use at a
// snapshot that x serves, so they have the name of each.
func (x *schemaTriples) names(labels, types []record.Token) [][3]string {
	byID := func(toks []record.Token) map[uint32]string {
		m := make(map[uint32]string, len(toks))
		for i := range toks {
			m[toks[i].ID] = toks[i].Name
		}
		return m
	}
	labelName, typeName := byID(labels), byID(types)
	out := make([][3]string, len(x.ids))
	for i, t := range x.ids {
		out[i] = [3]string{labelName[t[1]], typeName[t[0]], labelName[t[2]]}
	}
	return out
}

// tripleBytes approximates what one entry of a set of triples holds.
const tripleBytes = 32

// triplesNodes is the number of nodes whose labels a scan for the triples remembers: 4 MiB. In a graph
// of no more nodes, each is read once, however many relationships it has.
const triplesNodes = 1 << 18

// triplesAt returns the triples in use at s. labels and types are all that are in use there.
//
// They are those that an earlier call kept, when no commit between its snapshot and s created or
// deleted a relationship or changed the labels of a node ([mvcc.Clock.TopologyCommitTS]): only
// those can change them. Otherwise it reads every relationship visible at s and the labels of its
// nodes, in one scan: only the relationships that are there tell which triples are in use, and
// each must be looked at to know that no other is (rmp #4247), unless every possible one is found
// before. The labels of a relationship are paired once for each type and two label sets, and the memory
// is charged to the statement, so it is bounded by its limit and by the triples that the answer holds.
func (p pagedIntrospect) triplesAt(ctx context.Context, s mvcc.Snapshot, labels, types []record.Token) (*schemaTriples, error) {
	if p.kept != nil {
		if x := p.kept.Load(); x != nil && p.pg.Components().Clock.TopologyCommitTS() <= min(x.at, s.StartTS) {
			return x, nil
		}
	}
	if len(labels) == 0 || len(types) == 0 {
		return &schemaTriples{at: s.StartTS}, nil
	}
	k := p.pg.Kernel()
	sets := newLabelSets(ctx, k, s, 0)
	defer sets.close()
	sets.remember(labelSetNodes, min(p.pg.Components().NodeIDs.HighWater(), triplesNodes))
	possible := len(types) * len(labels) * len(labels)
	paired := map[[3]uint32]struct{}{} // type, set of the start, set of the end
	seen := map[[3]uint32]struct{}{}   // type, start label, end label
	pair := func(t, src, dst uint32) error {
		if err := sets.mem.Grow(tripleBytes); err != nil {
			return err
		}
		paired[[3]uint32{t, src, dst}] = struct{}{}
		for _, a := range sets.sets[src] {
			if err := ctx.Err(); err != nil {
				return err
			}
			for _, b := range sets.sets[dst] {
				x := [3]uint32{t, a, b}
				if _, ok := seen[x]; ok {
					continue
				}
				if err := sets.mem.Grow(tripleBytes); err != nil {
					return err
				}
				seen[x] = struct{}{}
			}
		}
		return nil
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, s, 0, 0)
	for i := 0; len(seen) < possible && rc.Next(); i++ {
		if i%introspectCheckEvery == introspectCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		src, err := sets.of(ctx, rc.Source())
		if err != nil {
			return nil, err
		}
		dst, err := sets.of(ctx, rc.Target())
		if err != nil {
			return nil, err
		}
		if _, ok := paired[[3]uint32{rc.Type(), src, dst}]; ok {
			continue
		}
		if err := pair(rc.Type(), src, dst); err != nil {
			return nil, err
		}
	}
	if err := rc.Err(); err != nil {
		return nil, fmt.Errorf("cypher: relationship scan: %w", err)
	}
	ids := slices.SortedFunc(maps.Keys(seen), func(a, b [3]uint32) int { return slices.Compare(a[:], b[:]) })
	return &schemaTriples{ids: ids, at: s.StartTS}, nil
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
