package index

import (
	"context"
	"encoding/binary"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// labelsVia is [record.Visibility.NodeLabels] through the ring of a scan, nil for none.
var labelsVia = readseam.Func[func(context.Context, *record.Visibility, *pagecache.Ring, uint64, mvcc.Snapshot, *record.VisBuffer) (record.NodeLabels, bool, error)](readseam.NodeLabelsVia)

// The D9a recheck: an index entry is a candidate; a reader keeps it only when
// the version of its entity visible at the reader's snapshot still justifies
// it — exists, carries the index's label or relationship type, and, for a
// property index, holds the indexed property with a value whose key form is
// the entry's (PostgreSQL heap recheck, phase1b-prior-art §4). Purge uses the
// same predicates on every version from the head down to the version a purged
// transaction wrote.

// lookup is the goroutine-local memory of rechecks: the visibility buffer and
// the scratch for chained label lists, chained property blocks, out-of-line
// values and value encodings. Cursors take one from Indexes.lookups.
//
// A lookup is owned by one goroutine at a time; it is not safe for concurrent
// use.
type lookup struct {
	vb    record.VisBuffer
	chain []byte
	props []byte
	val   []byte
	enc   []byte
	// node is the version that value read last when it was a node's, in vb, and hasNode
	// that it was.
	node    record.NodeBody
	hasNode bool
	// ring, when not nil, is what the pages of nodes are faulted through: that of a large
	// scan of a label.
	ring *pagecache.Ring
}

// trim drops scratch buffers that grew past maxRetainedBytes, so a pooled
// lookup does not pin the memory of one huge value, and forgets the node it read.
func (l *lookup) trim() {
	l.node, l.hasNode, l.ring = record.NodeBody{}, false, nil
	for _, b := range []*[]byte{&l.chain, &l.props, &l.val, &l.enc} {
		if cap(*b) > maxRetainedBytes {
			*b = nil
		}
	}
}

// nodeHasLabel reports whether labels, the label list of a version of node
// id, has label. A chained label list is read into chain.
func nodeHasLabel(ctx context.Context, chains *record.ChainStore, labels *record.NodeLabels, id uint64, label uint32, chain *[]byte) (bool, error) {
	has, chained := labels.Has(label)
	if !chained {
		return has, nil
	}
	ref, _ := labels.Chain()
	b, err := chains.ReadChain(ctx, ref, id, (*chain)[:0])
	*chain = b
	if err != nil {
		return false, err
	}
	if len(b)%4 != 0 {
		return false, corrupt("chained label list is not a whole number of label ids")
	}
	for i := 0; i < len(b); i += 4 {
		if binary.LittleEndian.Uint32(b[i:]) == label {
			return true, nil
		}
	}
	return false, nil
}

// nodePropBlock returns the property block of body, the body of a version of
// node id, reading a chained block into props.
func nodePropBlock(ctx context.Context, chains *record.ChainStore, body *record.NodeBody, id uint64, props *[]byte) ([]byte, error) {
	ref, chained := body.PropsChain()
	if !chained {
		return body.PropBlock(), nil
	}
	b, err := chains.ReadChain(ctx, ref, id, (*props)[:0])
	*props = b
	return b, err
}

// relPropBlock returns the property block of the relationship version rec,
// reading a chained block into props.
func relPropBlock(ctx context.Context, chains *record.ChainStore, rec *record.RelRecord, props *[]byte) ([]byte, error) {
	if rec.PropsChain.Ptr.IsNull() {
		return rec.Props, nil
	}
	b, err := rec.PropBlock(ctx, chains, (*props)[:0])
	*props = b
	return b, err
}

// propEnc appends to enc the full encoding of property key of block, a
// property block of the version of entity owner, and reports whether the
// block has the property. An out-of-line value is read into val.
func propEnc(ctx context.Context, chains *record.ChainStore, block []byte, owner uint64, key uint32, val, enc *[]byte) (bool, error) {
	e, found, err := record.FindProp(block, key)
	if err != nil || !found {
		return false, err
	}
	data := e.Data
	if e.OutOfLine {
		b, err := chains.ReadChain(ctx, e.Chain, owner, (*val)[:0])
		*val = b
		if err != nil {
			return false, err
		}
		data = b
	}
	out, err := appendEnc((*enc)[:0], e.Kind, data, true)
	*enc = out
	if err != nil {
		return false, corrupt(err.Error())
	}
	return true, nil
}

// visibleNode returns the labels and properties of the version of node id visible to s
// ([record.Visibility.NodePropsVia]: the relationships are not read), or
// false when the node does not exist at s.
func (l *lookup) visibleNode(ctx context.Context, x *Indexes, id uint64, s mvcc.Snapshot) (record.NodeBody, bool, error) {
	body, ok, err := x.vis.NodePropsVia(ctx, l.ring, id, s, &l.vb)
	if err != nil || !ok {
		return record.NodeBody{}, false, err
	}
	return *body, true, nil
}

// hasToken reports whether the version of entity id of kind e visible to s
// exists and carries token (a label, or the relationship type). It reads only
// what that needs (task 3601): the slot, the version chain and, for a node,
// the label section of the visible version ([record.Visibility.NodeLabels]);
// for a relationship the type in the slot ([record.Visibility.RelType]).
func (l *lookup) hasToken(ctx context.Context, x *Indexes, e Entity, id uint64, token uint32, s mvcc.Snapshot) (bool, error) {
	if e == EntityRel {
		typ, ok, err := x.vis.RelType(ctx, id, s, &l.vb)
		if err != nil || !ok {
			return false, err
		}
		return typ == token, nil
	}
	labels, ok, err := labelsVia(ctx, x.vis, l.ring, id, s, &l.vb)
	if err != nil || !ok {
		return false, err
	}
	return nodeHasLabel(ctx, x.chains, &labels, id, token, &l.chain)
}

// hasTokens reports whether the version of entity id of kind e visible to s
// exists and carries every token of tokens: one visibility read of the slot
// and the label section (as [lookup.hasToken]), then one test per token.
func (l *lookup) hasTokens(ctx context.Context, x *Indexes, e Entity, id uint64, tokens []uint32, s mvcc.Snapshot) (bool, error) {
	if e == EntityRel {
		typ, ok, err := x.vis.RelType(ctx, id, s, &l.vb)
		if err != nil || !ok {
			return false, err
		}
		for _, t := range tokens {
			if typ != t {
				return false, nil
			}
		}
		return true, nil
	}
	labels, ok, err := labelsVia(ctx, x.vis, l.ring, id, s, &l.vb)
	if err != nil || !ok {
		return false, err
	}
	for _, t := range tokens {
		has, err := nodeHasLabel(ctx, x.chains, &labels, id, t, &l.chain)
		if err != nil || !has {
			return false, err
		}
	}
	return true, nil
}

// value appends to l.enc the full encoding of the indexed property of def in
// the version of entity id visible to s, and reports whether that version
// exists, carries def's token and holds the property.
func (l *lookup) value(ctx context.Context, x *Indexes, def *PropDef, id uint64, s mvcc.Snapshot) (bool, error) {
	l.hasNode = false
	if def.Entity == EntityRel {
		rec, ok, err := x.vis.Rel(ctx, id, s, &l.vb)
		if err != nil || !ok || rec.Slot.Type != def.Token {
			return false, err
		}
		block, err := relPropBlock(ctx, x.chains, rec, &l.props)
		if err != nil {
			return false, err
		}
		return propEnc(ctx, x.chains, block, id, def.PropKey, &l.val, &l.enc)
	}
	body, ok, err := l.visibleNode(ctx, x, id, s)
	if err != nil || !ok {
		return false, err
	}
	labels := body.Labels()
	has, err := nodeHasLabel(ctx, x.chains, &labels, id, def.Token, &l.chain)
	if err != nil || !has {
		return false, err
	}
	block, err := nodePropBlock(ctx, x.chains, &body, id, &l.props)
	if err != nil {
		return false, err
	}
	l.node, l.hasNode = body, true
	return propEnc(ctx, x.chains, block, id, def.PropKey, &l.val, &l.enc)
}
