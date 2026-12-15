package paged

// lpgdata.go — the label, property and keyed-write capability the store-backed
// graph offers the lpg.Graph it backs (sprint 382 decisions D563, D564, D565).
//
// lpg.Graph's label, property and edge mutators, its batch brackets and its
// label and property readers reach the store through [lpg.BackendData]: reads
// run on a [ReadView] (an lpg.BackendReader), writes on an [lpg.BackendTx] that
// wraps one [Tx]. The composition of lpg semantics (merge-on-write, per-pair
// coalescing, by-handle addressing) lives in graph/lpg; this file only maps
// graph.NodeID and relationship handles to node and relationship ids, which
// are the same numbers (NOTE 4794).

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The capability contracts.
var (
	_ lpg.BackendData[string, float64] = (*Graph[string, float64])(nil)
	_ lpg.BackendReader[string]        = (*ReadView[string, float64])(nil)
	_ lpg.BackendTx[string, float64]   = (*lpgTx[string, float64])(nil)
)

// ReadData implements lpg.BackendData: it runs fn on the read view of s — the
// snapshot's shared view when s was opened by [Graph.BeginRead] — or, for any
// other s (nil included), on a view of the newest committed state pinned in
// the horizon for the duration of fn.
func (g *Graph[N, W]) ReadData(ctx context.Context, s *lpg.Snapshot, fn func(lpg.BackendReader[N]) error) error {
	if st, ok := s.BackendState().(*readState[N, W]); ok {
		return fn(st.view)
	}
	return g.withRead(ctx, func(v *ReadView[N, W]) error { return fn(v) })
}

// WriteImplicit implements lpg.BackendData: fn runs in one implicit
// transaction that commits when fn returns nil and rolls back otherwise, run
// again on a fresh snapshot when a conflict a new attempt may cure refused it
// ([Graph.implicitWrite]). fn must be safe to run more than once.
//
// The store's schema constraints are checked on the entities fn wrote before
// the commit ([lpgTx.checkConstraints]); a violation rolls the transaction
// back and is returned.
func (g *Graph[N, W]) WriteImplicit(ctx context.Context, fn func(lpg.BackendWriter[N, W]) error) error {
	return g.implicitWrite(ctx, func(tx *Tx[N, W]) error {
		x := newLPGTx(tx)
		if err := fn(x); err != nil {
			return err
		}
		return x.checkConstraints(ctx)
	})
}

// BeginWrite implements lpg.BackendData: an explicit transaction
// ([Graph.Begin]) that the caller ends with exactly one Commit or Rollback.
func (g *Graph[N, W]) BeginWrite(ctx context.Context) (lpg.BackendTx[N, W], error) {
	t, err := g.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return newLPGTx(t), nil
}

// ── reads ────────────────────────────────────────────────────────────────────

// NodeIDOf implements lpg.BackendReader: the id of the node keyed n at the
// view's snapshot.
func (v *ReadView[N, W]) NodeIDOf(ctx context.Context, n N) (graph.NodeID, bool, error) {
	if err := v.check(ctx); err != nil {
		return 0, false, err
	}
	return v.g.nodeIDAt(ctx, v.Snapshot(), n)
}

// NodeLabelsOf implements lpg.BackendReader: the label names of node id at
// the view's snapshot, nil when it has none or does not exist.
func (v *ReadView[N, W]) NodeLabelsOf(ctx context.Context, id graph.NodeID) ([]string, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.nodeLabelsAt(ctx, v.Snapshot(), id)
}

// NodePropertiesOf implements lpg.BackendReader: the properties of node id at
// the view's snapshot, nil when it has none or does not exist.
func (v *ReadView[N, W]) NodePropertiesOf(ctx context.Context, id graph.NodeID) (map[string]lpg.PropertyValue, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.nodePropsAt(ctx, v.Snapshot(), id)
}

// NodePropertyOf implements lpg.BackendReader: property key of node id at the
// view's snapshot.
func (v *ReadView[N, W]) NodePropertyOf(ctx context.Context, id graph.NodeID, key string) (lpg.PropertyValue, bool, error) {
	if err := v.check(ctx); err != nil {
		return lpg.PropertyValue{}, false, err
	}
	return v.g.nodePropAt(ctx, v.Snapshot(), id, key)
}

// RelsBetween implements lpg.BackendReader: the relationships from src to dst
// at the view's snapshot, in traversal order.
func (v *ReadView[N, W]) RelsBetween(ctx context.Context, src, dst graph.NodeID) ([]lpg.BackendRel, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.relsAt(ctx, v.Snapshot(), src, dst, true)
}

// RelsFrom implements lpg.BackendReader: the outgoing relationships of src at
// the view's snapshot, in traversal order.
func (v *ReadView[N, W]) RelsFrom(ctx context.Context, src graph.NodeID) ([]lpg.BackendRel, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.relsAt(ctx, v.Snapshot(), src, 0, false)
}

// RelsTo implements lpg.BackendReader: the incoming relationships of dst at
// the view's snapshot, in traversal order.
func (v *ReadView[N, W]) RelsTo(ctx context.Context, dst graph.NodeID) ([]lpg.BackendRel, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.relsInto(ctx, v.Snapshot(), dst)
}

// NodeKeyOf implements lpg.BackendReader: the user key of node id.
func (v *ReadView[N, W]) NodeKeyOf(ctx context.Context, id graph.NodeID) (N, bool, error) {
	if err := v.check(ctx); err != nil {
		var zero N
		return zero, false, err
	}
	return v.g.keys.KeyOf(ctx, uint64(id))
}

// NodeExists implements lpg.BackendReader: whether node id exists at the
// view's snapshot.
func (v *ReadView[N, W]) NodeExists(ctx context.Context, id graph.NodeID) (bool, error) {
	if err := v.check(ctx); err != nil {
		return false, err
	}
	return v.g.nodeExistsAt(ctx, v.Snapshot(), id)
}

// RelPropertiesOf implements lpg.BackendReader: the properties of
// relationship rel at the view's snapshot, nil when it has none or does not
// exist.
func (v *ReadView[N, W]) RelPropertiesOf(ctx context.Context, rel uint64) (map[string]lpg.PropertyValue, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.relPropsAt(ctx, v.Snapshot(), rel)
}

// LabelsInUse implements lpg.BackendReader: the sorted names of the labels
// some node carries at the view's snapshot, by a node scan.
func (v *ReadView[N, W]) LabelsInUse(ctx context.Context) ([]string, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.labelsInUseAt(ctx, v.Snapshot())
}

// PropertyKeysInUse implements lpg.BackendReader: the sorted names of the
// property keys some node or relationship carries at the view's snapshot, by a
// node and a relationship scan.
func (v *ReadView[N, W]) PropertyKeysInUse(ctx context.Context) ([]string, error) {
	if err := v.check(ctx); err != nil {
		return nil, err
	}
	return v.g.propKeysInUseAt(ctx, v.Snapshot())
}

// nodeIDAt resolves user key n at s.
func (g *Graph[N, W]) nodeIDAt(ctx context.Context, s mvcc.Snapshot, n N) (graph.NodeID, bool, error) {
	var vb record.VisBuffer
	id, ok, err := g.keys.Resolve(ctx, n, s, &vb)
	return graph.NodeID(id), ok, err
}

// tokenName resolves token id of kind; a token a record names but the token
// store lacks is corruption, reported as an error.
func (g *Graph[N, W]) tokenName(ctx context.Context, kind record.TokenKind, id uint32) (string, error) {
	name, ok, err := g.c.Tokens.Resolve(ctx, kind, id)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: %s token %d is not in the token store", record.ErrCorrupt, kind, id)
	}
	return name, nil
}

// nodeLabelsAt returns the label names of node id at s.
func (g *Graph[N, W]) nodeLabelsAt(ctx context.Context, s mvcc.Snapshot, id graph.NodeID) ([]string, error) {
	cur := g.c.Kernel.NodeCursor()
	defer cur.Close()
	ok, err := cur.Single(ctx, s, uint64(id))
	if err != nil || !ok || cur.LabelCount() == 0 {
		return nil, err
	}
	toks, err := cur.Labels(make([]uint32, 0, cur.LabelCount()))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(toks))
	for _, t := range toks {
		n, err := g.tokenName(ctx, record.TokenLabel, t)
		if err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, nil
}

// propsOf drains a positioned property cursor into a map (nil when empty).
func (g *Graph[N, W]) propsOf(ctx context.Context, next func() bool, key func() uint32, value func() (lpg.PropertyValue, error), cerr func() error) (map[string]lpg.PropertyValue, error) {
	var out map[string]lpg.PropertyValue
	for next() {
		name, err := g.tokenName(ctx, record.TokenPropKey, key())
		if err != nil {
			return nil, err
		}
		v, err := value()
		if err != nil {
			return nil, err
		}
		if out == nil {
			out = make(map[string]lpg.PropertyValue)
		}
		out[name] = v
	}
	return out, cerr()
}

// nodePropsAt returns the properties of node id at s.
func (g *Graph[N, W]) nodePropsAt(ctx context.Context, s mvcc.Snapshot, id graph.NodeID) (map[string]lpg.PropertyValue, error) {
	pc := g.c.Kernel.PropertyCursor()
	defer pc.Close()
	ok, err := pc.InitNode(ctx, s, uint64(id))
	if err != nil || !ok {
		return nil, err
	}
	return g.propsOf(ctx, pc.Next, pc.Key, pc.Value, pc.Err)
}

// nodePropAt returns property key of node id at s.
func (g *Graph[N, W]) nodePropAt(ctx context.Context, s mvcc.Snapshot, id graph.NodeID, key string) (lpg.PropertyValue, bool, error) {
	tok, ok, err := g.c.Tokens.Lookup(ctx, record.TokenPropKey, key)
	if err != nil || !ok {
		return lpg.PropertyValue{}, false, err
	}
	pc := g.c.Kernel.PropertyCursor()
	defer pc.Close()
	ok, err = pc.InitNode(ctx, s, uint64(id))
	if err != nil || !ok {
		return lpg.PropertyValue{}, false, err
	}
	found, err := pc.Find(tok)
	if err != nil || !found {
		return lpg.PropertyValue{}, false, err
	}
	v, err := pc.Value()
	if err != nil {
		return lpg.PropertyValue{}, false, err
	}
	return v, true, nil
}

// relPropsAt returns the properties of relationship rel at s.
func (g *Graph[N, W]) relPropsAt(ctx context.Context, s mvcc.Snapshot, rel uint64) (map[string]lpg.PropertyValue, error) {
	pc := g.c.Kernel.PropertyCursor()
	defer pc.Close()
	ok, err := pc.InitRel(ctx, s, rel)
	if err != nil || !ok {
		return nil, err
	}
	return g.propsOf(ctx, pc.Next, pc.Key, pc.Value, pc.Err)
}

// relsAt returns the outgoing relationships of src at s — only those to dst
// when between is set — in traversal order, with their type names.
func (g *Graph[N, W]) relsAt(ctx context.Context, s mvcc.Snapshot, src, dst graph.NodeID, between bool) ([]lpg.BackendRel, error) {
	cur := g.c.Kernel.RelTraversalCursor()
	defer cur.Close()
	if between {
		cur.InitInto(ctx, s, uint64(src), record.Outgoing, nil, uint64(dst))
	} else {
		cur.Init(ctx, s, uint64(src), record.Outgoing, nil)
	}
	return g.collectRels(ctx, cur)
}

// relsInto returns the incoming relationships of dst at s.
func (g *Graph[N, W]) relsInto(ctx context.Context, s mvcc.Snapshot, dst graph.NodeID) ([]lpg.BackendRel, error) {
	cur := g.c.Kernel.RelTraversalCursor()
	defer cur.Close()
	cur.Init(ctx, s, uint64(dst), record.Incoming, nil)
	return g.collectRels(ctx, cur)
}

// nodeExistsAt reports whether node id exists at s.
func (g *Graph[N, W]) nodeExistsAt(ctx context.Context, s mvcc.Snapshot, id graph.NodeID) (bool, error) {
	cur := g.c.Kernel.NodeCursor()
	defer cur.Close()
	return cur.Single(ctx, s, uint64(id))
}

// collectRels drains cur into BackendRels with their type names.
func (g *Graph[N, W]) collectRels(ctx context.Context, cur *kernel.RelTraversalCursor) ([]lpg.BackendRel, error) {
	var out []lpg.BackendRel
	var lastTok uint32
	var lastName string
	for i := 0; cur.Next(); i++ {
		if i%scanCheckEvery == scanCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		tok := cur.Type()
		if i == 0 || tok != lastTok {
			n, err := g.tokenName(ctx, record.TokenRelType, tok)
			if err != nil {
				return nil, err
			}
			lastTok, lastName = tok, n
		}
		out = append(out, lpg.BackendRel{
			Handle: cur.RelID(),
			Source: graph.NodeID(cur.Source()),
			Target: graph.NodeID(cur.Target()),
			Type:   lastName,
		})
	}
	return out, cur.Err()
}

// labelsInUseAt scans every node visible at s and returns the sorted names
// of the labels they carry.
func (g *Graph[N, W]) labelsInUseAt(ctx context.Context, s mvcc.Snapshot) ([]string, error) {
	cur := g.c.Kernel.NodeCursor()
	defer cur.Close()
	cur.Scan(ctx, s, 0, 0)
	seen := make(map[uint32]struct{})
	var buf []uint32
	for i := 0; cur.Next(); i++ {
		if i%scanCheckEvery == scanCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		var err error
		if buf, err = cur.Labels(buf[:0]); err != nil {
			return nil, err
		}
		for _, t := range buf {
			seen[t] = struct{}{}
		}
	}
	if err := cur.Err(); err != nil {
		return nil, err
	}
	return g.tokenNames(ctx, record.TokenLabel, seen)
}

// propKeysInUseAt scans every node and relationship visible at s and returns
// the sorted names of the property keys they carry.
func (g *Graph[N, W]) propKeysInUseAt(ctx context.Context, s mvcc.Snapshot) ([]string, error) {
	seen := make(map[uint32]struct{})
	pc := g.c.Kernel.PropertyCursor()
	defer pc.Close()
	drain := func() error {
		for pc.Next() {
			seen[pc.Key()] = struct{}{}
		}
		return pc.Err()
	}
	nc := g.c.Kernel.NodeCursor()
	nc.Scan(ctx, s, 0, 0)
	for i := 0; nc.Next(); i++ {
		if i%scanCheckEvery == scanCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				nc.Close()
				return nil, err
			}
		}
		if err := nc.Properties(pc); err != nil {
			nc.Close()
			return nil, err
		}
		if err := drain(); err != nil {
			nc.Close()
			return nil, err
		}
	}
	err := nc.Err()
	nc.Close()
	if err != nil {
		return nil, err
	}
	rc := g.c.Kernel.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, s, 0, 0)
	for i := 0; rc.Next(); i++ {
		if i%scanCheckEvery == scanCheckEvery-1 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if err := rc.Properties(pc); err != nil {
			return nil, err
		}
		if err := drain(); err != nil {
			return nil, err
		}
	}
	if err := rc.Err(); err != nil {
		return nil, err
	}
	return g.tokenNames(ctx, record.TokenPropKey, seen)
}

// tokenNames resolves a set of tokens of kind to their sorted names; the
// result is non-nil.
func (g *Graph[N, W]) tokenNames(ctx context.Context, kind record.TokenKind, toks map[uint32]struct{}) ([]string, error) {
	out := make([]string, 0, len(toks))
	for t := range toks {
		n, err := g.tokenName(ctx, kind, t)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return out, nil
}

// ── writes ───────────────────────────────────────────────────────────────────

// lpgTx is one [Tx] seen through lpg.BackendTx: node ids are graph.NodeIDs and
// relationship handles are relationship ids. Its reads see every write the
// transaction made ([Tx.Snapshot]). Like Tx, it is driven by one goroutine.
//
// ended is set by Commit and Rollback: the Tx returns to the graph's pool when
// it ends and may then serve another transaction, so every later use of x is
// refused with [ErrTxDone] without touching t.
type lpgTx[N comparable, W any] struct {
	t     *Tx[N, W]
	ended bool
	// conGen is the constraint catalogue generation at the transaction's
	// start; nodes and rels are the entities it wrote, which its commit
	// checks against the store's constraints (checkConstraints).
	conGen      uint64
	nodes, rels []uint64
	// nodeBuf and relBuf back nodes and rels for the common single-edge
	// transaction (two endpoint merges and one relationship), so noting them
	// allocates nothing beyond x itself (task 3527).
	nodeBuf [2]uint64
	relBuf  [1]uint64
}

// newLPGTx returns t seen through lpg.BackendTx.
func newLPGTx[N comparable, W any](t *Tx[N, W]) *lpgTx[N, W] {
	x := &lpgTx[N, W]{t: t, conGen: t.g.c.Constraints.Generation()}
	x.nodes, x.rels = x.nodeBuf[:0], x.relBuf[:0]
	return x
}

// checkConstraints enforces the store's schema constraints on the entities x
// wrote, before its commit: the lpg write surface keeps no constraint
// registry of its own (WriteView.NoteConstraintTouch is a no-op on a
// storage-backed graph), so the transaction checks the store's (coordinator
// follow-up to D565, task 3434). A UNIQUE constraint added since the
// transaction started is applied to the entities it wrote — the write-time
// index maintenance ran before it was in force — then every NOT NULL and
// PROPERTY TYPE constraint is checked on their final state
// ([index.Constraints.CheckEntity]), as the Cypher write path does
// (cypher/paged_write.go). It returns the first violation, an error wrapping
// index.ErrConstraintViolation, or a *mvcc.Conflict from a UNIQUE insert that
// [Graph.Update] may wait out.
func (x *lpgTx[N, W]) checkConstraints(ctx context.Context) error {
	c := x.t.g.c.Constraints
	if !c.Any() || len(x.nodes)+len(x.rels) == 0 {
		return nil
	}
	slices.Sort(x.nodes)
	x.nodes = slices.Compact(x.nodes)
	slices.Sort(x.rels)
	x.rels = slices.Compact(x.rels)
	s := x.t.Snapshot()
	if c.Generation() != x.conGen {
		for _, con := range c.Since(x.conGen, nil) {
			if con.Kind != index.ConstraintUnique {
				continue
			}
			ids := x.nodes
			if con.Entity == index.EntityRel {
				ids = x.rels
			}
			for _, id := range ids {
				v, has, err := x.constrainedValue(ctx, s, con, id)
				if err != nil {
					return err
				}
				if has {
					if err := x.t.InsertUnique(ctx, con, v, id); err != nil {
						return err
					}
				}
			}
		}
	}
	if !c.AnyChecked() {
		return nil
	}
	for _, id := range x.nodes {
		if err := c.CheckEntity(ctx, index.EntityNode, id, s); err != nil {
			return err
		}
	}
	for _, id := range x.rels {
		if err := c.CheckEntity(ctx, index.EntityRel, id, s); err != nil {
			return err
		}
	}
	return nil
}

// constrainedValue returns the value of con's property on entity id at s when
// the entity carries con's token (label or relationship type); has is false
// otherwise.
func (x *lpgTx[N, W]) constrainedValue(ctx context.Context, s mvcc.Snapshot, con *index.Constraint, id uint64) (v lpg.PropertyValue, has bool, err error) {
	k := x.t.g.c.Kernel
	if con.Entity == index.EntityRel {
		rc := k.RelCursor()
		ok, err := rc.Single(ctx, s, id)
		typ := rc.Type()
		rc.Close()
		if err != nil || !ok || typ != con.Token {
			return v, false, err
		}
	} else {
		nc := k.NodeCursor()
		ok, err := nc.Single(ctx, s, id)
		var labels []uint32
		if err == nil && ok {
			labels, err = nc.Labels(nil)
		}
		nc.Close()
		if err != nil || !ok || !slices.Contains(labels, con.Token) {
			return v, false, err
		}
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	var exists bool
	if con.Entity == index.EntityRel {
		exists, err = pc.InitRel(ctx, s, id)
	} else {
		exists, err = pc.InitNode(ctx, s, id)
	}
	if err != nil || !exists {
		return v, false, err
	}
	found, err := pc.Find(con.PropKey)
	if err != nil || !found {
		return v, false, err
	}
	v, err = pc.Value()
	return v, err == nil, err
}

// noteNode and noteRel record an entity x wrote, for checkConstraints.
func (x *lpgTx[N, W]) noteNode(id uint64) { x.nodes = append(x.nodes, id) }
func (x *lpgTx[N, W]) noteRel(id uint64)  { x.rels = append(x.rels, id) }

// check refuses a use after the transaction ended or on a cancelled ctx.
func (x *lpgTx[N, W]) check(ctx context.Context) error {
	if x.ended {
		return ErrTxDone
	}
	return ctx.Err()
}

// NodeIDOf implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) NodeIDOf(ctx context.Context, n N) (graph.NodeID, bool, error) {
	if err := x.check(ctx); err != nil {
		return 0, false, err
	}
	return x.t.g.nodeIDAt(ctx, x.t.Snapshot(), n)
}

// NodeLabelsOf implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) NodeLabelsOf(ctx context.Context, id graph.NodeID) ([]string, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.nodeLabelsAt(ctx, x.t.Snapshot(), id)
}

// NodePropertiesOf implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) NodePropertiesOf(ctx context.Context, id graph.NodeID) (map[string]lpg.PropertyValue, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.nodePropsAt(ctx, x.t.Snapshot(), id)
}

// NodePropertyOf implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) NodePropertyOf(ctx context.Context, id graph.NodeID, key string) (lpg.PropertyValue, bool, error) {
	if err := x.check(ctx); err != nil {
		return lpg.PropertyValue{}, false, err
	}
	return x.t.g.nodePropAt(ctx, x.t.Snapshot(), id, key)
}

// RelsBetween implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) RelsBetween(ctx context.Context, src, dst graph.NodeID) ([]lpg.BackendRel, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.relsAt(ctx, x.t.Snapshot(), src, dst, true)
}

// RelsFrom implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) RelsFrom(ctx context.Context, src graph.NodeID) ([]lpg.BackendRel, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.relsAt(ctx, x.t.Snapshot(), src, 0, false)
}

// RelsTo implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) RelsTo(ctx context.Context, dst graph.NodeID) ([]lpg.BackendRel, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.relsInto(ctx, x.t.Snapshot(), dst)
}

// NodeKeyOf implements lpg.BackendReader: the user key of node id.
func (x *lpgTx[N, W]) NodeKeyOf(ctx context.Context, id graph.NodeID) (N, bool, error) {
	if err := x.check(ctx); err != nil {
		var zero N
		return zero, false, err
	}
	return x.t.g.keys.KeyOf(ctx, uint64(id))
}

// NodeExists implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) NodeExists(ctx context.Context, id graph.NodeID) (bool, error) {
	if err := x.check(ctx); err != nil {
		return false, err
	}
	return x.t.g.nodeExistsAt(ctx, x.t.Snapshot(), id)
}

// RelPropertiesOf implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) RelPropertiesOf(ctx context.Context, rel uint64) (map[string]lpg.PropertyValue, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.relPropsAt(ctx, x.t.Snapshot(), rel)
}

// LabelsInUse implements lpg.BackendReader at the transaction's snapshot.
func (x *lpgTx[N, W]) LabelsInUse(ctx context.Context) ([]string, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.labelsInUseAt(ctx, x.t.Snapshot())
}

// PropertyKeysInUse implements lpg.BackendReader at the transaction's
// snapshot.
func (x *lpgTx[N, W]) PropertyKeysInUse(ctx context.Context) ([]string, error) {
	if err := x.check(ctx); err != nil {
		return nil, err
	}
	return x.t.g.propKeysInUseAt(ctx, x.t.Snapshot())
}

// MergeNode implements lpg.BackendWriter ([Tx.MergeNode]).
func (x *lpgTx[N, W]) MergeNode(ctx context.Context, n N) (graph.NodeID, error) {
	if x.ended {
		return 0, ErrTxDone
	}
	id, _, err := x.t.MergeNode(ctx, n)
	if err == nil {
		x.noteNode(id)
	}
	return graph.NodeID(id), err
}

// DeleteNode implements lpg.BackendWriter ([Tx.DeleteNode]).
func (x *lpgTx[N, W]) DeleteNode(ctx context.Context, id graph.NodeID) error {
	if x.ended {
		return ErrTxDone
	}
	return x.t.DeleteNode(ctx, uint64(id))
}

// AddLabel implements lpg.BackendWriter ([Tx.AddLabel]).
func (x *lpgTx[N, W]) AddLabel(ctx context.Context, id graph.NodeID, name string) error {
	if x.ended {
		return ErrTxDone
	}
	_, err := x.t.AddLabel(ctx, uint64(id), name)
	x.noteNode(uint64(id))
	return err
}

// RemoveLabel implements lpg.BackendWriter ([Tx.RemoveLabel]).
func (x *lpgTx[N, W]) RemoveLabel(ctx context.Context, id graph.NodeID, name string) error {
	if x.ended {
		return ErrTxDone
	}
	_, err := x.t.RemoveLabel(ctx, uint64(id), name)
	return err
}

// SetNodeProperty implements lpg.BackendWriter ([Tx.SetNodeProperty]).
func (x *lpgTx[N, W]) SetNodeProperty(ctx context.Context, id graph.NodeID, key string, v lpg.PropertyValue) error {
	if x.ended {
		return ErrTxDone
	}
	x.noteNode(uint64(id))
	return x.t.SetNodeProperty(ctx, uint64(id), key, v)
}

// RemoveNodeProperty implements lpg.BackendWriter ([Tx.RemoveNodeProperty]).
func (x *lpgTx[N, W]) RemoveNodeProperty(ctx context.Context, id graph.NodeID, key string) error {
	if x.ended {
		return ErrTxDone
	}
	_, err := x.t.RemoveNodeProperty(ctx, uint64(id), key)
	x.noteNode(uint64(id))
	return err
}

// CreateRel implements lpg.BackendWriter ([Tx.CreateRel]): the handle is the
// relationship id.
func (x *lpgTx[N, W]) CreateRel(ctx context.Context, src, dst graph.NodeID, w W, relType string, props []lpg.BackendProp) (uint64, error) {
	if x.ended {
		return 0, ErrTxDone
	}
	// The converted properties live in the transaction's scratch: Tx.CreateRel
	// reads them during the call only (task 3527).
	pp := x.t.scratch.lprops[:0]
	for _, p := range props {
		pp = append(pp, Property{Key: p.Key, Value: p.Value})
	}
	rel, err := x.t.CreateRel(ctx, uint64(src), uint64(dst), relType, w, pp)
	clear(pp)
	x.t.scratch.lprops = pp[:0]
	if err == nil {
		x.noteRel(rel)
	}
	return rel, err
}

// DeleteRel implements lpg.BackendWriter ([Tx.DeleteRel]).
func (x *lpgTx[N, W]) DeleteRel(ctx context.Context, rel uint64) error {
	if x.ended {
		return ErrTxDone
	}
	return x.t.DeleteRel(ctx, rel)
}

// SetRelProperty implements lpg.BackendWriter ([Tx.SetRelProperty]).
func (x *lpgTx[N, W]) SetRelProperty(ctx context.Context, rel uint64, key string, v lpg.PropertyValue) error {
	if x.ended {
		return ErrTxDone
	}
	x.noteRel(rel)
	return x.t.SetRelProperty(ctx, rel, key, v)
}

// RemoveRelProperty implements lpg.BackendWriter ([Tx.RemoveRelProperty]).
func (x *lpgTx[N, W]) RemoveRelProperty(ctx context.Context, rel uint64, key string) error {
	if x.ended {
		return ErrTxDone
	}
	_, err := x.t.RemoveRelProperty(ctx, rel, key)
	x.noteRel(rel)
	return err
}

// StartTS implements lpg.BackendTx.
func (x *lpgTx[N, W]) StartTS() uint64 {
	if x.ended {
		return 0
	}
	return x.t.StartTS()
}

// CreatedNodes implements lpg.BackendTx: the ids of the nodes the transaction
// created, in creation order, appended to dst.
func (x *lpgTx[N, W]) CreatedNodes(dst []graph.NodeID) []graph.NodeID {
	if x.ended {
		return dst
	}
	for _, id := range x.t.createdIDs {
		dst = append(dst, graph.NodeID(id))
	}
	return dst
}

// View implements lpg.BackendTx: the transaction itself as an
// lpg.BackendReader, which reads at [Tx.Snapshot] — every write the
// transaction made, as lpg's writer views read (Graph.WriterViewOf); nil once
// the transaction ended.
func (x *lpgTx[N, W]) View() any {
	if x.ended {
		return nil
	}
	return x
}

// Commit implements lpg.BackendTx ([Tx.CommitTS]) after the constraint
// checks (checkConstraints): a violation rolls the transaction back and is
// returned. The transaction ends whatever it returns.
func (x *lpgTx[N, W]) Commit(ctx context.Context) (uint64, error) {
	if x.ended {
		return 0, ErrTxDone
	}
	x.ended = true
	if err := x.checkConstraints(ctx); err != nil {
		return 0, errors.Join(err, x.t.Rollback(context.WithoutCancel(ctx)))
	}
	return x.t.CommitTS(ctx)
}

// Rollback implements lpg.BackendTx ([Tx.Rollback]); a second end is refused
// with [ErrTxDone].
func (x *lpgTx[N, W]) Rollback(ctx context.Context) error {
	if x.ended {
		return ErrTxDone
	}
	x.ended = true
	return x.t.Rollback(ctx)
}
