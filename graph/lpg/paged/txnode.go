package paged

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Property is one property of a node or relationship to write: its key name
// and value. It is a plain value.
type Property struct {
	Key   string
	Value value.PropertyValue
}

// maxRetainedScratch bounds the bytes a pooled transaction keeps in one
// scratch buffer; a buffer grown past it by one large write is dropped when
// the transaction ends.
const maxRetainedScratch = 256 << 10

// scratch is a transaction's reusable working memory for record edits.
type scratch struct {
	body     []byte
	block    []byte
	chain    []byte
	labels   []uint32
	dense    []uint32
	oldLbl   []uint32
	newLbl   []uint32
	otherLbl []uint32
	props    []record.Prop
	// lprops holds the properties lpgTx.CreateRel converts for Tx.CreateRel;
	// it is cleared after each use so it retains no value.
	lprops []Property
	rels   []uint64
	weight []byte
	key    []byte // a user key, encoded ([Tx.cachedNode])
	srcLbl []uint32
	dstLbl []uint32
}

// init pre-sizes the scratch for the common record.
func (s *scratch) init() {
	s.labels = make([]uint32, 0, record.MaxInlineLabels)
	s.dense = make([]uint32, 0, 2*record.MaxDenseTypes)
}

// trim drops buffers that grew past [maxRetainedScratch].
func (s *scratch) trim() {
	if cap(s.block) > maxRetainedScratch {
		s.block = nil
	}
	if cap(s.chain) > maxRetainedScratch {
		s.chain = nil
	}
	if cap(s.key) > maxRetainedScratch {
		s.key = nil
	}
	if cap(s.rels)*8 > maxRetainedScratch {
		s.rels = nil
	}
	if cap(s.oldLbl)*4 > maxRetainedScratch || cap(s.srcLbl)*4 > maxRetainedScratch || cap(s.dstLbl)*4 > maxRetainedScratch {
		s.oldLbl, s.newLbl, s.otherLbl, s.srcLbl, s.dstLbl = nil, nil, nil, nil, nil
	}
	if cap(s.props) > 1024 {
		s.props = nil
	}
	if cap(s.lprops) > 1024 {
		s.lprops = nil
	}
}

// nodeOp is the kind of a node record write.
type nodeOp uint8

const (
	// opEdit changes the labels or properties of an existing node.
	opEdit nodeOp = iota + 1
	// opCreate writes a new node into a free slot.
	opCreate
	// opRevive writes a new, empty version over a node's delete stamp
	// (user-key revival, task 3424).
	opRevive
	// opDelete writes the node's delete stamp.
	opDelete
)

// nodeEdit describes one node record write. Label and property-key fields are
// token ids (from 1); zero means none.
type nodeEdit struct {
	op     nodeOp
	labels []uint32 // opCreate, opRevive: the initial labels, strictly ascending
	// props is the initial property block of opCreate and opRevive (§8.4,
	// encoded by encodeProps for the node's id), nil for none.
	props       []byte
	addLabel    uint32
	removeLabel uint32
	propKey     uint32
	propVal     value.PropertyValue
	setProp     bool
	removeProp  bool
	// addLabels, removeLabels and props are the lists of an edit of several labels or
	// properties, the labels strictly ascending: one version carries them all, where one
	// for each item would write the lists of the node as many times as they have items
	// (rmp #4048, #4058).
	addLabels, removeLabels []uint32
	list                    *propsEdit
}

// writeNode applies e to node id as one record version (format §8, §15.1).
//
// Holding no latch it reads the newest version, rules on it (the claim,
// first-updater-wins), computes the new body — writing any label or property
// chain it needs, recorded for rollback by CHAINALLOC undo — then calls
// record.NodeStore.WriteOver with that version and a plan that accepts no other.
// The node is read again only when it has changed meanwhile. It reports
// whether a version was written: an edit that changes nothing writes nothing,
// and leaves the transaction without an undo stream when it has none.
// After it returns, t.scratch.oldLbl and newLbl hold the node's label sets
// before and after.
func (t *Tx[N, W]) writeNode(ctx context.Context, id uint64, store string, e *nodeEdit) (bool, error) {
	g := t.g
	nbuf, charged := g.work.nodeBufs.get()
	defer g.work.nodeBufs.put(nbuf, charged)
	rec, err := g.c.Nodes.Read(ctx, id, nbuf)
	if err != nil {
		return false, err
	}
	deleted := rec.Slot.Header.Has(record.FlagDeleted)
	switch {
	case e.op == opCreate && rec.InUse():
		return false, fmt.Errorf("%w: allocated node id %d is in use", record.ErrInvalidNode, id)
	case e.op == opRevive && (!rec.InUse() || !deleted):
		return false, fmt.Errorf("%w: revived node %d carries no delete stamp", record.ErrInvalidNode, id)
	case (e.op == opEdit || e.op == opDelete) && !rec.InUse():
		return false, fmt.Errorf("%w: node %d", ErrNodeNotFound, id)
	}
	// The claim rules first, the delete stamp included: a delete written by a
	// transaction still in flight, or committed after this transaction's
	// snapshot, is a write-write conflict on a node the snapshot sees, never
	// a missing node (3476 FINDING: a SET racing a committed DETACH DELETE
	// returned ErrNodeNotFound instead of a serialization conflict).
	if err := t.claims.Node(store, rec); err != nil {
		return false, err
	}
	if (e.op == opEdit || e.op == opDelete) && deleted {
		return false, fmt.Errorf("%w: node %d", ErrNodeDeleted, id)
	}
	entryBytes := g.c.Nodes.EntryBytes()
	sc := &t.scratch
	var spec record.NodeBodySpec
	sc.oldLbl = sc.oldLbl[:0]
	if rec.InUse() {
		body, err := rec.Parse(entryBytes)
		if err != nil {
			return false, err
		}
		spec = body.Spec(sc.labels[:0], sc.dense[:0])
		if sc.oldLbl, err = t.nodeLabels(ctx, id, &body, &spec, sc.oldLbl); err != nil {
			return false, err
		}
	} else {
		spec.Adjacency = record.EmptyAdjBlock(entryBytes)
	}

	changed, purge, err := t.editSpec(ctx, id, &spec, e)
	if err != nil || !changed {
		return changed, err
	}
	bodyBytes, desc, err := record.AppendNodeBody(sc.body[:0], &spec)
	if errors.Is(err, record.ErrBodyTooLarge) && len(spec.Props) > 0 {
		// The inline property block does not fit beside the adjacency:
		// store it whole in a chain (PROPS_CHAIN) and encode again.
		if spec.PropsChain, err = t.writeBlockChain(ctx, id, spec.Props); err != nil {
			return false, err
		}
		spec.Props = nil
		purge = true
		bodyBytes, desc, err = record.AppendNodeBody(sc.body[:0], &spec)
	}
	if err != nil {
		return false, err
	}
	sc.body = bodyBytes[:0]
	if err := t.beginWriter(ctx); err != nil { // the plan rules on what came in between
		return false, err
	}

	flags := rec.Slot.Header.Flags & (record.FlagDeleted | record.FlagHasDense)
	var epoch uint32
	switch e.op {
	case opCreate:
		flags, epoch = 0, record.NextEpoch(rec.Slot.Header.Epoch)
	case opRevive:
		flags &^= record.FlagDeleted
	case opDelete:
		flags |= record.FlagDeleted
	}
	var undoFlags undo.Flags
	if purge {
		undoFlags = undo.FlagPurgeAction
	}
	want := rec.Slot
	wantInUse := rec.InUse()
	plan := func(cur *record.NodeRecord, next *record.NodeUpdate) error {
		if cur.InUse() != wantInUse || !sameNodeVersion(cur.Slot, want) {
			if err := t.claims.Node(store, cur); err != nil {
				return err
			}
			return t.claimant.Doom(mvcc.NewConflict(store, cur.Slot.Header.Stamp, t.startTS, t.txid.Load()))
		}
		next.Body, next.Desc, next.Flags, next.Epoch, next.UndoFlags = bodyBytes, desc, flags, epoch, undoFlags
		return nil
	}
	nw, wcharged := g.work.nodeWrites.get()
	nw.Tx, nw.CID = t.utx, t.cid.Load()
	_, err = g.c.Nodes.WriteOver(ctx, nw, id, rec, plan)
	nw.Tx = nil
	g.work.nodeWrites.put(nw, wcharged)
	if err != nil {
		return false, err
	}
	labelsGo := (e.removeLabel != 0 || e.removeLabels != nil) && e.addLabels == nil && e.list == nil
	if e.op != opDelete && !labelsGo { // those violate nothing
		t.written.nodes.add(id)
	}
	return true, t.ownLabelWrite(id, sc.oldLbl, sc.newLbl)
}

// sameNodeVersion reports whether the slot cur holds the record version read
// as want ([sameHeadVersion]) with the same body descriptor and dynamic
// reference.
func sameNodeVersion(cur, want record.NodeSlot) bool {
	return sameHeadVersion(cur.Header, want.Header) && cur.Desc == want.Desc && cur.DynRef == want.DynRef
}

// sameHeadVersion reports whether the record header cur, latched for a
// write, belongs to the version whose header want was read and ruled on by
// the writer's claim (record.Claims): same CID, flags and epoch, the stamp
// kept or hinted (a txid rewritten to its commit timestamp or FrozenTS, §7.4),
// and either the same undo pointer or want's undo pointer cut to zero by purge.
//
// The same undo pointer alone does not prove it. Purge may free the undo of want
// between the read and the write, because the writer's snapshot does not need it,
// and most of all while the writer waits for purge before it takes its undo stream
// ([Tx.beginWriter]). Another transaction can then write its undo record for the same
// node at the same place of a page used again. Its version has another stamp: a txid while it
// is in flight, and purge, which alone hints a stamp, does not come to it
// before this writer's snapshot has ended (rmp #4223).
//
// The claim passed only if want is the writer's own version or a committed
// version its snapshot sees, and the writer holds the purge horizon at or
// below its snapshot. So a head with a zero undo pointer where want had one
// can only be want cut by purge's overwrite (record.SlotPurger, format
// §15.6), which creates no version: a version written after the read commits
// above the snapshot and cannot be purged yet, and a rollback restores only
// under an uncommitted version. Without this case a write that raced purge
// was refused with a spurious serialization conflict against a version its
// snapshot sees (task 3475 FINDING 5180). The status table cannot decide the
// stamp: purge may forget want's txid before the writer latches.
func sameHeadVersion(cur, want record.Header) bool {
	if cur.CID != want.CID || cur.Flags != want.Flags || cur.Epoch != want.Epoch {
		return false
	}
	if cur.UndoPtr != want.UndoPtr && cur.UndoPtr != 0 {
		return false
	}
	return cur.Stamp == want.Stamp || (want.Stamp >= mvcc.TxIDBase && cur.Stamp < mvcc.TxIDBase)
}

// nodeLabels appends the labels of body to dst, reading a label chain.
func (t *Tx[N, W]) nodeLabels(ctx context.Context, id uint64, body *record.NodeBody, spec *record.NodeBodySpec, dst []uint32) ([]uint32, error) {
	ref, chained := body.LabelChain()
	if !chained {
		return append(dst, spec.Labels...), nil
	}
	var err error
	if t.scratch.chain, err = t.g.c.Chains.ReadChain(ctx, ref, id, t.scratch.chain[:0]); err != nil {
		return dst, err
	}
	b := t.scratch.chain
	if len(b)%4 != 0 {
		return dst, fmt.Errorf("%w: label chain of node %d is %d bytes", record.ErrCorrupt, id, len(b))
	}
	for i := 0; i < len(b); i += 4 {
		dst = append(dst, binary.LittleEndian.Uint32(b[i:]))
	}
	return dst, nil
}

// editSpec applies e to spec, whose labels t.scratch.oldLbl holds. It reports
// whether the body changes and whether purge has work for the replaced
// version (a label removed, a property replaced or removed, a chain
// dropped).
func (t *Tx[N, W]) editSpec(ctx context.Context, id uint64, spec *record.NodeBodySpec, e *nodeEdit) (changed, purge bool, err error) {
	sc := &t.scratch
	sc.newLbl = append(sc.newLbl[:0], sc.oldLbl...)
	labelsChanged := false
	switch e.op {
	case opCreate:
		sc.newLbl = append(sc.newLbl[:0], e.labels...)
		labelsChanged = true
	case opRevive:
		sc.newLbl = append(sc.newLbl[:0], e.labels...)
		labelsChanged, purge = true, true
		spec.Props, spec.PropsChain = nil, record.ChainRef{}
		changed = true
	case opDelete:
		changed, purge = true, true
	}
	if e.addLabel != 0 {
		if i, found := slices.BinarySearch(sc.newLbl, e.addLabel); !found {
			sc.newLbl = slices.Insert(sc.newLbl, i, e.addLabel)
			labelsChanged = true
		}
	}
	for _, l := range e.addLabels {
		if _, found := slices.BinarySearch(sc.oldLbl, l); !found {
			sc.newLbl = append(sc.newLbl, l)
			labelsChanged = true
		}
	}
	if len(e.addLabels) > 0 {
		slices.Sort(sc.newLbl)
	}
	for _, l := range e.removeLabels {
		if i, found := slices.BinarySearch(sc.newLbl, l); found {
			sc.newLbl = slices.Delete(sc.newLbl, i, i+1)
			labelsChanged, purge = true, true
		}
	}
	if e.removeLabel != 0 {
		if i, found := slices.BinarySearch(sc.newLbl, e.removeLabel); found {
			sc.newLbl = slices.Delete(sc.newLbl, i, i+1)
			labelsChanged, purge = true, true
		}
	}
	if labelsChanged {
		if err := value.CheckLabelCount(len(sc.newLbl)); err != nil {
			return false, false, err
		}
		changed = true
		if _, wasChained := chainOf(spec.LabelChain); wasChained {
			purge = true
		}
		if record.NeedsLabelChain(len(sc.newLbl)) {
			if spec.LabelChain, err = t.writeChain(ctx, id, record.AppendLabelList(nil, sc.newLbl), false); err != nil {
				return false, false, err
			}
			spec.Labels, spec.LabelCount = nil, len(sc.newLbl)
		} else {
			spec.Labels, spec.LabelChain, spec.LabelCount = sc.newLbl, record.ChainRef{}, 0
		}
	}
	if (e.op == opCreate || e.op == opRevive) && len(e.props) > 0 {
		// The initial property block of a created or revived node: the version
		// carries its labels and properties together (one record write).
		if record.NeedsBlockChain(len(e.props)) {
			if spec.PropsChain, err = t.writeBlockChain(ctx, id, e.props); err != nil {
				return false, false, err
			}
			spec.Props = nil
		} else {
			spec.Props, spec.PropsChain = e.props, record.ChainRef{}
		}
	}
	if e.setProp || e.removeProp || e.list != nil {
		block, err := t.currentBlock(ctx, id, spec)
		if err != nil {
			return false, false, err
		}
		nb, propChanged, replaced, dropped, err := t.spliceProps(ctx, id, block, e)
		if err != nil {
			return false, false, err
		}
		if propChanged {
			changed = true
			if _, wasChained := chainOf(spec.PropsChain); wasChained || dropped {
				purge = true
			}
			// The entry of a replaced or removed indexed value is purge's
			// (indexmaint.go).
			if replaced && t.editIndexed(index.EntityNode, sc.oldLbl, e.propKey, e.list) {
				purge = true
			}
			if record.NeedsBlockChain(len(nb)) {
				if spec.PropsChain, err = t.writeBlockChain(ctx, id, nb); err != nil {
					return false, false, err
				}
				spec.Props = nil
			} else {
				spec.Props, spec.PropsChain = nb, record.ChainRef{}
			}
		}
	}
	return changed, purge, nil
}

// chainOf reports whether ref names a chain.
func chainOf(ref record.ChainRef) (record.ChainRef, bool) { return ref, ref.Ptr != 0 }

// currentBlock returns the property block of spec: inline, or read from its
// chain into the transaction's chain scratch.
func (t *Tx[N, W]) currentBlock(ctx context.Context, owner uint64, spec *record.NodeBodySpec) ([]byte, error) {
	if spec.PropsChain.Ptr == 0 {
		return spec.Props, nil
	}
	b, err := t.g.c.Chains.ReadChain(ctx, spec.PropsChain, owner, t.scratch.chain[:0])
	if err != nil {
		return nil, err
	}
	t.scratch.chain = b
	return b, nil
}

// spliceProps builds into the block scratch the property block of old with
// e's property set or removed, copying every other entry as it is stored (an
// out-of-line value keeps its chain). A new value too large to stay inline is
// written to a chain owned by owner. changed reports a different block;
// replaced that old held the property (its value is replaced or removed);
// dropped that the replaced or removed entry held an out-of-line value.
func (t *Tx[N, W]) spliceProps(ctx context.Context, owner uint64, old []byte, e *nodeEdit) (nb []byte, changed, replaced, dropped bool, err error) {
	if e.list != nil {
		return spliceProps(ctx, t.scratch.block[:0], old, e.list, t.spiller(owner, old), &t.scratch.block)
	}
	return spliceBlock(ctx, t.scratch.block[:0], old, e.propKey, e.propVal, e.setProp, t.spiller(owner, old), &t.scratch.block)
}

// spliceBlock is the body of spliceProps: dst receives the new block of old
// with key set to v (set) or removed (!set); keep receives dst's final
// buffer for reuse. replaced reports that old held key.
func spliceBlock(ctx context.Context, dst, old []byte, key uint32, v value.PropertyValue, set bool, sp record.Spiller, keep *[]byte) (nb []byte, changed, replaced, dropped bool, err error) {
	it := record.NewPropIter(old)
	inserted := false
	for it.Next() {
		ent := it.Entry()
		if ent.Key == key {
			dropped = ent.OutOfLine
			changed, replaced = true, true
			continue
		}
		if set && !inserted && ent.Key > key {
			if dst, err = record.EncodeProps(ctx, dst, []record.Prop{{Key: key, Value: v}}, sp); err != nil {
				return nil, false, false, false, err
			}
			inserted = true
		}
		dst = appendRawEntry(dst, ent)
	}
	if err := it.Err(); err != nil {
		return nil, false, false, false, err
	}
	if set && !inserted {
		if dst, err = record.EncodeProps(ctx, dst, []record.Prop{{Key: key, Value: v}}, sp); err != nil {
			return nil, false, false, false, err
		}
	}
	if set {
		// Setting a property to the value it already holds rebuilds the
		// same block byte for byte: no change, so the writer writes, logs
		// and claims nothing (an inline value; a value spilled to a new
		// chain carries a new reference and differs).
		changed = !bytes.Equal(dst, old)
	}
	*keep = dst[:0]
	return dst, changed, replaced, dropped, nil
}

// propsEdit is an edit of the properties of one entity in one version.
type propsEdit struct {
	// set are the properties the edit names, strictly ascending by key. One with a zero
	// value is removed.
	set []record.Prop
	// replace removes every property set does not name.
	replace bool
	// had is the number of named properties the entity had and still has, removed that of
	// the properties it had and has no more. [spliceProps] counts them.
	had, removed int
}

// spliceProps is [spliceBlock] for the whole of e, in one pass over old.
func spliceProps(ctx context.Context, dst, old []byte, e *propsEdit, sp record.Spiller, keep *[]byte) (nb []byte, changed, replaced, dropped bool, err error) {
	e.had, e.removed = 0, 0
	set := e.set
	it := record.NewPropIter(old)
	for it.Next() {
		ent := it.Entry()
		n := 0
		for n < len(set) && set[n].Key < ent.Key {
			n++
		}
		named := n < len(set) && set[n].Key == ent.Key
		if named {
			n++ // in the place of ent
		}
		if dst, err = encodeSet(ctx, dst, set[:n], sp); err != nil {
			return nil, false, false, false, err
		}
		switch {
		case !named && !e.replace:
			dst = appendRawEntry(dst, ent)
			set = set[n:]
			continue
		case named && set[n-1].Value.Kind() != 0:
			e.had++
		default:
			e.removed++
		}
		set = set[n:]
		replaced = true
		dropped = dropped || ent.OutOfLine
	}
	if err := it.Err(); err != nil {
		return nil, false, false, false, err
	}
	if dst, err = encodeSet(ctx, dst, set, sp); err != nil {
		return nil, false, false, false, err
	}
	*keep = dst[:0]
	return dst, !bytes.Equal(dst, old), replaced, dropped, nil
}

// encodeSet appends the properties of set to dst, without those of a zero value.
func encodeSet(ctx context.Context, dst []byte, set []record.Prop, sp record.Spiller) (_ []byte, err error) {
	for len(set) > 0 {
		n := 0
		for n < len(set) && set[n].Value.Kind() != 0 {
			n++
		}
		if n > 0 {
			if dst, err = record.EncodeProps(ctx, dst, set[:n], sp); err != nil {
				return nil, err
			}
		}
		set = set[min(n+1, len(set)):]
	}
	return dst, nil
}

// outOfLineBit marks a VE1 kind byte whose value lives in a chain (§8.4).
const outOfLineBit = 0x80

// appendRawEntry appends ent to dst exactly as a property block stores it:
// the key as a uvarint, then the VE1 kind byte and inline bytes, or the kind
// byte with the out-of-line bit and the 16-byte chain reference.
func appendRawEntry(dst []byte, ent record.PropEntry) []byte {
	dst = binary.AppendUvarint(dst, uint64(ent.Key))
	if ent.OutOfLine {
		dst = append(dst, byte(ent.Kind)|outOfLineBit)
		return record.AppendChainRef(dst, ent.Chain)
	}
	dst = append(dst, byte(ent.Kind))
	return append(dst, ent.Data...)
}

// writeChain writes data as a new overflow chain owned by owner in this
// transaction (its pages and head run are freed by rollback, CHAINALLOC
// undo); pack asks for a packed chain (format §10.5).
func (t *Tx[N, W]) writeChain(ctx context.Context, owner uint64, data []byte, pack bool) (record.ChainRef, error) {
	if err := t.beginWriter(ctx); err != nil {
		return record.ChainRef{}, err
	}
	w := t.chainWrite(owner)
	w.Pack = pack
	return t.g.c.Chains.WriteChain(ctx, w, data)
}

// writeBlockChain stores the property block block whole in a chain owned by
// owner (PROPS_CHAIN), packed while the version stays within
// record.MaxPackedChains: the block's own packed values count.
func (t *Tx[N, W]) writeBlockChain(ctx context.Context, owner uint64, block []byte) (record.ChainRef, error) {
	return t.writeChain(ctx, owner, block, record.PackBudget(block) > 0)
}

// token returns the token of name of kind, creating it (D22: never undone). A new token is a
// change, which the transaction's commit makes durable, so it needs a writer.
func (t *Tx[N, W]) token(ctx context.Context, kind record.TokenKind, name string) (uint32, error) {
	if id, ok, err := t.g.c.Tokens.Lookup(ctx, kind, name); err == nil && ok {
		return id, nil
	}
	if err := t.beginWriter(ctx); err != nil {
		return 0, err
	}
	t.tokens = true // before the call: an error may leave a part of the record in the log
	return t.g.c.Tokens.Create(ctx, kind, name)
}

// labelTokens returns the strictly ascending, deduplicated label tokens of
// names in the scratch.
func (t *Tx[N, W]) labelTokens(ctx context.Context, names []string) ([]uint32, error) {
	ids := t.scratch.otherLbl[:0]
	for _, n := range names {
		id, err := t.token(ctx, record.TokenLabel, n)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	t.scratch.otherLbl = ids
	return ids, nil
}

// CreateNode creates a node without a stored user key, carrying labels (created as
// tokens when new) and the given properties, as one record version, and
// returns its id. A repeated property key keeps its last value.
//
// In a graph with string keys the node has a key all the same: the one [Tx.NodeKey]
// derives from its record, which names this node and never another one. In a graph with
// keys of another type it has none.
func (t *Tx[N, W]) CreateNode(ctx context.Context, labels []string, props []Property) (_ uint64, err error) {
	defer t.endWrite(&err)
	if err := t.validateProps(ctx, props); err != nil {
		return 0, err
	}
	if err := t.ensureWriter(ctx); err != nil {
		return 0, err
	}
	lbl, err := t.labelTokens(ctx, labels)
	if err != nil {
		return 0, err
	}
	id, err := t.g.keys.AllocateUnkeyed(ctx, &t.ukw)
	if err != nil {
		return 0, err
	}
	if err := t.createNode(ctx, id, opCreate, lbl, props); err != nil {
		return 0, err
	}
	if err := t.g.keys.CheckUnkeyed(ctx, &t.ukw, id); err != nil {
		return 0, err
	}
	return id, nil
}

// CreateKeyedNode creates the node keyed key, carrying labels (created as
// tokens when new) and the given properties, as one record version: the
// user-key insert, then the node record with its labels and properties. A
// key whose node was deleted and not yet purged revives that node with a new
// version holding exactly labels and props (InternRevived, task 3424).
// created is false — and nothing is written — when a node visible to the
// transaction already holds key; id is then that node's. A repeated property
// key keeps its last value. The installed schema validator runs on every
// property before anything is written.
func (t *Tx[N, W]) CreateKeyedNode(ctx context.Context, key N, labels []string, props []Property) (id uint64, created bool, err error) {
	defer t.endWrite(&err)
	if err := t.validateProps(ctx, props); err != nil {
		return 0, false, err
	}
	if err := t.prepareWrite(ctx); err != nil {
		return 0, false, err
	}
	id, enc, ok := t.cachedNode(key)
	if ok {
		return id, false, nil
	}
	id, out, err := t.internKey(ctx, key)
	if err != nil {
		return 0, false, err
	}
	op := opCreate
	switch out {
	case record.InternCreated:
	case record.InternRevived:
		op = opRevive
	default:
		t.cacheNode(enc, id)
		return id, false, nil
	}
	lbl, err := t.labelTokens(ctx, labels)
	if err != nil {
		return 0, false, err
	}
	if err := t.createNode(ctx, id, op, lbl, props); err != nil {
		return id, true, err
	}
	t.cacheNode(enc, id)
	return id, true, nil
}

// createNode writes a created or revived node record carrying labels and
// props, and records its count and token-index changes. labels may be the
// transaction's label scratch: nothing here rebuilds it.
func (t *Tx[N, W]) createNode(ctx context.Context, id uint64, op nodeOp, labels []uint32, props []Property) error {
	e := nodeEdit{op: op, labels: labels}
	if len(props) > 0 {
		block, err := t.encodeProps(ctx, id, props)
		if err != nil {
			return err
		}
		e.props = block
	}
	if _, err := t.writeNode(ctx, id, mvcc.StoreNodeExistence, &e); err != nil {
		return err
	}
	if len(props) > 0 {
		// encodeProps left the version's properties, sorted and deduplicated,
		// in the props scratch; nothing since rebuilt it.
		if err := t.indexEntity(ctx, index.EntityNode, id, labels, t.scratch.props); err != nil {
			return err
		}
	}
	t.deltas.AddNode(labels, 1)
	for _, l := range labels {
		if err := t.g.c.Indexes.Labels().Add(ctx, &t.iw, l, id); err != nil {
			return err
		}
	}
	t.createdIDs = append(t.createdIDs, id)
	return nil
}

// internKey maps key to a node id ([record.UserKeyStore.Intern]). The transaction becomes a writer
// only when the key has to be written: under the stripe of the key when that needs no wait, and
// otherwise before a second call.
func (t *Tx[N, W]) internKey(ctx context.Context, key N) (uint64, record.InternOutcome, error) {
	id, out, err := t.g.keys.Intern(ctx, &t.ukw, key)
	if err != nil || out != record.InternDeferred {
		return id, out, err
	}
	if err := t.beginWriter(ctx); err != nil {
		return 0, 0, err
	}
	return t.g.keys.Intern(ctx, &t.ukw, key)
}

// MergeNode returns the node keyed key, creating it when no node visible to
// the transaction has that key: a new id and record (InternCreated), or — when
// the key's node was deleted and not yet purged — a new, empty version of the
// same node over its delete stamp (InternRevived, task 3424). created reports
// either.
func (t *Tx[N, W]) MergeNode(ctx context.Context, key N) (id uint64, created bool, err error) {
	defer t.endWrite(&err)
	if err := t.prepareWrite(ctx); err != nil {
		return 0, false, err
	}
	id, enc, ok := t.cachedNode(key)
	if ok {
		return id, false, nil
	}
	id, out, err := t.internKey(ctx, key)
	if err != nil {
		return 0, false, err
	}
	switch out {
	case record.InternCreated:
		created, err = true, t.createNode(ctx, id, opCreate, nil, nil)
	case record.InternRevived:
		created, err = true, t.createNode(ctx, id, opRevive, nil, nil)
	}
	if err == nil {
		t.cacheNode(enc, id)
	}
	return id, created, err
}

// NodeID returns the id of the node keyed key as the transaction sees it.
func (t *Tx[N, W]) NodeID(ctx context.Context, key N) (uint64, bool, error) {
	if t.done.Load() {
		return 0, false, ErrTxDone
	}
	id, enc, ok := t.cachedNode(key)
	if ok {
		return id, true, nil
	}
	vb, charged := t.g.work.visBufs.get()
	defer t.g.work.visBufs.put(vb, charged)
	id, ok, err := t.g.keys.Resolve(ctx, key, t.Snapshot(), vb)
	if err == nil && ok {
		t.cacheNode(enc, id)
	}
	return id, ok, storeerr.Map(err)
}

// cachedNode returns the node of key when key is the one resolved last ([txWork.lastKey]), and
// the encoded key for [Tx.cacheNode] otherwise. Callers name one node in several calls in a
// row, and each call would look the key up in the tree.
//
// The answer is the one the tree would give: the node was there for the transaction, whose
// snapshot stays, and only the transaction itself can take it away. The key is forgotten when
// it deletes a node ([Tx.deleteNode]) and when its snapshot moves ([Tx.AdvanceSnapshot]).
// What another transaction does to the node meanwhile is met where the caller writes to it.
//
// Keys are compared by their encoded form, as the tree does: two keys that are equal in Go may
// have two forms, such as 0.0 and -0.0.
func (t *Tx[N, W]) cachedNode(key N) (id uint64, enc []byte, ok bool) {
	enc, err := t.g.kcodec.Encode(t.scratch.key[:0], key)
	if err != nil {
		return 0, nil, false // the lookup reports it
	}
	t.scratch.key = enc
	if t.keyKnown && bytes.Equal(enc, t.lastKey) {
		return t.lastNode, nil, true
	}
	return 0, enc, false
}

// cacheNode notes that the key encoded as enc, which [Tx.cachedNode] returned, is that of the
// live node id.
func (t *Tx[N, W]) cacheNode(enc []byte, id uint64) {
	if enc == nil {
		return
	}
	t.lastKey = append(t.lastKey[:0], enc...)
	t.lastNode, t.keyKnown = id, true
}

// NodeKey returns the user key of node id, stored or derived ([Tx.CreateNode]), or false
// for a node without one.
func (t *Tx[N, W]) NodeKey(ctx context.Context, id uint64) (N, bool, error) {
	if t.done.Load() {
		var zero N
		return zero, false, ErrTxDone
	}
	key, ok, err := t.g.keys.KeyOf(ctx, id)
	return key, ok, storeerr.Map(err)
}

// AddLabel adds label to node id; it reports false when the node already
// carries it.
func (t *Tx[N, W]) AddLabel(ctx context.Context, id uint64, label string) (_ bool, err error) {
	defer t.endWrite(&err)
	if err := t.prepareWrite(ctx); err != nil {
		return false, err
	}
	tok, err := t.token(ctx, record.TokenLabel, label)
	if err != nil {
		return false, err
	}
	changed, err := t.writeNode(ctx, id, mvcc.StoreNodeLabels, &nodeEdit{op: opEdit, addLabel: tok})
	if err != nil || !changed {
		return false, err
	}
	if err := t.relabelCounts(ctx, id); err != nil {
		return true, err
	}
	if err := t.g.c.Indexes.Labels().Add(ctx, &t.iw, tok, id); err != nil {
		return true, err
	}
	return true, t.indexLabelAdded(ctx, id, tok)
}

// AddLabels adds labels to node id as one record version and returns the number of them
// the node did not carry. Its effect is that of [Tx.AddLabel] for each.
func (t *Tx[N, W]) AddLabels(ctx context.Context, id uint64, labels []string) (_ int, err error) {
	defer t.endWrite(&err)
	if err := t.prepareWrite(ctx); err != nil {
		return 0, err
	}
	toks, err := t.labelTokens(ctx, labels)
	if err != nil {
		return 0, err
	}
	changed, err := t.writeNode(ctx, id, mvcc.StoreNodeLabels, &nodeEdit{op: opEdit, addLabels: toks})
	if err != nil || !changed {
		return 0, err
	}
	// The steps below use the scratch toks and the old labels are in.
	added := slices.DeleteFunc(slices.Clone(toks), func(l uint32) bool {
		_, had := slices.BinarySearch(t.scratch.oldLbl, l)
		return had
	})
	if err := t.relabelCounts(ctx, id); err != nil {
		return len(added), err
	}
	for _, l := range added {
		if err := t.g.c.Indexes.Labels().Add(ctx, &t.iw, l, id); err != nil {
			return len(added), err
		}
		if err := t.indexLabelAdded(ctx, id, l); err != nil {
			return len(added), err
		}
	}
	return len(added), nil
}

// RemoveLabel removes label from node id; it reports false when the node does
// not carry it.
func (t *Tx[N, W]) RemoveLabel(ctx context.Context, id uint64, label string) (_ bool, err error) {
	defer t.endWrite(&err)
	if err := t.prepareWrite(ctx); err != nil {
		return false, err
	}
	tok, ok, err := t.g.c.Tokens.Lookup(ctx, record.TokenLabel, label)
	if err != nil || !ok {
		return false, err
	}
	changed, err := t.writeNode(ctx, id, mvcc.StoreNodeLabels, &nodeEdit{op: opEdit, removeLabel: tok})
	if err != nil || !changed {
		return false, err
	}
	return true, t.relabelCounts(ctx, id)
}

// RemoveLabels removes labels from node id as one record version and returns the number of
// them the node carried. Its effect is that of [Tx.RemoveLabel] for each.
func (t *Tx[N, W]) RemoveLabels(ctx context.Context, id uint64, labels []string) (_ int, err error) {
	defer t.endWrite(&err)
	if err := t.prepareWrite(ctx); err != nil {
		return 0, err
	}
	toks := make([]uint32, 0, len(labels))
	for _, l := range labels {
		tok, ok, err := t.g.c.Tokens.Lookup(ctx, record.TokenLabel, l)
		if err != nil {
			return 0, err
		}
		if ok {
			toks = append(toks, tok)
		}
	}
	slices.Sort(toks)
	toks = slices.Compact(toks)
	if len(toks) == 0 {
		return 0, nil
	}
	changed, err := t.writeNode(ctx, id, mvcc.StoreNodeLabels, &nodeEdit{op: opEdit, removeLabels: toks})
	if err != nil || !changed {
		return 0, err
	}
	n := 0
	for _, l := range toks {
		if _, had := slices.BinarySearch(t.scratch.oldLbl, l); had {
			n++
		}
	}
	return n, t.relabelCounts(ctx, id)
}

// SetNodeProperty sets property key of node id to v. The installed schema
// validator (validate.go) runs before anything is written.
func (t *Tx[N, W]) SetNodeProperty(ctx context.Context, id uint64, key string, v value.PropertyValue) (err error) {
	defer t.endWrite(&err)
	if v.Kind() == 0 {
		return fmt.Errorf("%w: zero property value for key %q", record.ErrInvalidValue, key)
	}
	if err := t.validateProp(ctx, key, v); err != nil {
		return err
	}
	return t.setNodeProperty(ctx, id, key, v)
}

// PropEdit is a change of the properties of one entity, written as one record version by
// [Tx.EditNodeProperties] and [Tx.EditRelProperties].
type PropEdit struct {
	// Set are the properties to set. A repeated key keeps its last value.
	Set []Property
	// Remove are the keys to remove, unless Set names them too.
	Remove []string
	// Replace removes every property Set does not name.
	Replace bool
}

// EditNodeProperties applies e to node id as one record version. Its effect is that of
// [Tx.RemoveNodeProperty] and [Tx.SetNodeProperty] for each property. had is the number of
// properties of e.Set the node had before, removed that of the properties it has no more.
func (t *Tx[N, W]) EditNodeProperties(ctx context.Context, id uint64, e PropEdit) (had, removed int, err error) {
	defer t.endWrite(&err)
	if err := t.validateProps(ctx, e.Set); err != nil {
		return 0, 0, err
	}
	if err := t.prepareWrite(ctx); err != nil {
		return 0, 0, err
	}
	list, err := t.propsEditOf(ctx, &e)
	if err != nil {
		return 0, 0, err
	}
	changed, err := t.writeNode(ctx, id, mvcc.StoreNodeProperties, &nodeEdit{op: opEdit, list: list})
	if err != nil || !changed {
		return list.had, list.removed, err
	}
	// writeNode left the node's labels in the newLbl scratch, and the list in its own.
	return list.had, list.removed, t.indexEntity(ctx, index.EntityNode, id, t.scratch.newLbl, list.set)
}

// SetNodeProperties sets props on node id as one record version: [Tx.EditNodeProperties]
// that removes nothing.
func (t *Tx[N, W]) SetNodeProperties(ctx context.Context, id uint64, props []Property) error {
	_, _, err := t.EditNodeProperties(ctx, id, PropEdit{Set: props})
	return err
}

// propsEditOf returns e with the tokens of its keys: those it sets are created when new, a
// key without a token is on no entity.
func (t *Tx[N, W]) propsEditOf(ctx context.Context, e *PropEdit) (*propsEdit, error) {
	ps := t.scratch.props[:0]
	for _, key := range e.Remove {
		k, ok, err := t.g.c.Tokens.Lookup(ctx, record.TokenPropKey, key)
		if err != nil {
			return nil, err
		}
		if ok {
			ps = append(ps, record.Prop{Key: k})
		}
	}
	set, err := t.sortedProps(ctx, ps, e.Set)
	return &propsEdit{set: set, replace: e.Replace}, err
}

// setNodeProperty is SetNodeProperty after validation; it still refuses a
// zero value (CreateNode's properties reach it directly).
func (t *Tx[N, W]) setNodeProperty(ctx context.Context, id uint64, key string, v value.PropertyValue) error {
	if v.Kind() == 0 {
		return fmt.Errorf("%w: zero property value for key %q", record.ErrInvalidValue, key)
	}
	if err := t.prepareWrite(ctx); err != nil {
		return err
	}
	tok, err := t.token(ctx, record.TokenPropKey, key)
	if err != nil {
		return err
	}
	changed, err := t.writeNode(ctx, id, mvcc.StoreNodeProperties, &nodeEdit{op: opEdit, propKey: tok, propVal: v, setProp: true})
	if err != nil || !changed {
		return err
	}
	// writeNode left the node's labels in the newLbl scratch.
	return t.indexValue(ctx, index.EntityNode, id, t.scratch.newLbl, tok, v)
}

// RemoveNodeProperty removes property key of node id; it reports false when
// the node has none.
func (t *Tx[N, W]) RemoveNodeProperty(ctx context.Context, id uint64, key string) (_ bool, err error) {
	defer t.endWrite(&err)
	if err := t.prepareWrite(ctx); err != nil {
		return false, err
	}
	tok, ok, err := t.g.c.Tokens.Lookup(ctx, record.TokenPropKey, key)
	if err != nil || !ok {
		return false, err
	}
	return t.writeNode(ctx, id, mvcc.StoreNodeProperties, &nodeEdit{op: opEdit, propKey: tok, removeProp: true})
}

// DeleteNode deletes node id, which must have no relationship visible to the
// transaction ([ErrNodeHasRelationships]; see [Tx.DetachDeleteNode]). Its
// user key is delete-stamped first (so purge releases the key before the id,
// task 3424), then the node's delete stamp is written, then its dense entries
// are ruled on (record.Claims.CheckDenseDelete, task 3436).
func (t *Tx[N, W]) DeleteNode(ctx context.Context, id uint64) (err error) {
	defer t.endWrite(&err)
	return t.deleteNode(ctx, id)
}

// deleteNode is the body of [Tx.DeleteNode], also run by
// [Tx.DetachDeleteNode].
func (t *Tx[N, W]) deleteNode(ctx context.Context, id uint64) error {
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	has, err := t.hasRelationships(ctx, id)
	if err != nil {
		return err
	}
	if has {
		return fmt.Errorf("%w: node %d", ErrNodeHasRelationships, id)
	}
	t.keyKnown = false // its key may be the one resolved last
	if _, err := t.g.c.UserKeys.Delete(ctx, &t.ukw, id); err != nil {
		return err
	}
	if _, err := t.writeNode(ctx, id, mvcc.StoreNodeExistence, &nodeEdit{op: opDelete}); err != nil {
		return err
	}
	if err := t.claims.CheckDenseDelete(ctx, id); err != nil {
		return err
	}
	t.deltas.AddNode(t.scratch.oldLbl, -1)
	return nil
}

// DetachDeleteNode deletes every relationship of node id visible to the
// transaction, then the node.
func (t *Tx[N, W]) DetachDeleteNode(ctx context.Context, id uint64) (err error) {
	defer t.endWrite(&err)
	if err := t.ensureWriter(ctx); err != nil {
		return err
	}
	cur := t.g.c.Kernel.RelTraversalCursor()
	cur.Init(ctx, t.Snapshot(), id, record.Both, nil)
	rels := t.scratch.rels[:0]
	for cur.Next() {
		rels = append(rels, cur.RelID())
	}
	err = cur.Err()
	cur.Close()
	t.scratch.rels = rels
	if err != nil {
		return err
	}
	for _, r := range rels {
		if err := t.deleteRel(ctx, r); err != nil {
			return err
		}
		if err := t.deltasErr(); err != nil {
			return err
		}
	}
	return t.deleteNode(ctx, id)
}

// hasRelationships reports whether node id has a relationship the
// transaction sees.
func (t *Tx[N, W]) hasRelationships(ctx context.Context, id uint64) (bool, error) {
	cur := t.g.c.Kernel.RelTraversalCursor()
	defer cur.Close()
	cur.Init(ctx, t.Snapshot(), id, record.Both, nil)
	has := cur.Next()
	return has, cur.Err()
}

// labelsOf appends the labels of node id as the transaction sees it to dst;
// ok is false when the node does not exist at the transaction's snapshot.
func (t *Tx[N, W]) labelsOf(ctx context.Context, id uint64, dst []uint32) ([]uint32, bool, error) {
	cur := t.g.c.Kernel.NodeCursor()
	defer cur.Close()
	ok, err := cur.Single(ctx, t.Snapshot(), id)
	if err != nil || !ok {
		return dst, false, err
	}
	out, err := cur.Labels(dst)
	return out, err == nil, err
}

// relabelCounts moves the counters of node id from its old label set to its new
// one (t.scratch.oldLbl → newLbl): the node's own, and the D and T counters of
// each of its relationships (§12.7). A relationship changes the counters that name a label
// the node lost or gained and no others: those of the labels it keeps, and those that name
// only the other end, are the same before and after. It reads the node's relationships
// at the transaction's snapshot: O(degree). A node that was and stays wide has no part in
// D and T, so its relationships are not read.
func (t *Tx[N, W]) relabelCounts(ctx context.Context, id uint64) error {
	oldL := append([]uint32(nil), t.scratch.oldLbl...)
	newL := append([]uint32(nil), t.scratch.newLbl...)
	t.deltas.AddRelabel(oldL, newL)
	// A wide node counts as one without labels, so one that becomes wide loses them all here.
	from, to := count.Narrow(oldL), count.Narrow(newL)
	lost, gained := labelsOnlyIn(from, to), labelsOnlyIn(to, from)
	if len(from)+len(to) == 0 {
		return nil
	}
	cur := t.g.c.Kernel.RelTraversalCursor()
	defer cur.Close()
	cur.Init(ctx, t.Snapshot(), id, record.Both, nil)
	var other []uint32
	for cur.Next() {
		src, dst, rt := cur.Source(), cur.Target(), cur.Type()
		if src == dst {
			t.addRelabelledLoop(lost, from, rt, -1)
			t.addRelabelledLoop(gained, to, rt, 1)
		} else {
			var ok bool
			var err error
			nb := dst
			if dst == id {
				nb = src
			}
			if other, ok, err = t.countLabelsOf(ctx, nb, other[:0]); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("%w: endpoint %d of relationship %d", ErrNodeNotFound, nb, cur.RelID())
			}
			t.addRelabelledEnd(lost, count.Narrow(other), rt, src == id, -1)
			t.addRelabelledEnd(gained, count.Narrow(other), rt, src == id, 1)
		}
		if err := t.deltasErr(); err != nil {
			return err
		}
	}
	if err := cur.Err(); err != nil {
		return err
	}
	// The relationships just read are the node's adjacency at the snapshot;
	// a dense insert or delete does not claim the node header, so rule on the
	// dense entries now that the relabel is written (D593): one written by a
	// transaction in flight, or committed after the snapshot, refuses this
	// transaction. An insert that runs after this check reads the node's
	// labels and is refused at its own commit (validateCountReads).
	return t.claims.CheckDenseDelete(ctx, id)
}
