package storecheck

import (
	"encoding/binary"
	"maps"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Out-of-line storage accounting (rmp #3769; format §10.1, §10.3, §10.5,
// §12.4, §12.8, §15.6).
//
// Purge frees a run or an overflow chain once no snapshot can reach a version
// that references it; until then the version that references it is a head or
// a before-image of the live undo history. So every dynamic run and every
// ALLOCATED overflow-chain page of props.bin is referenced by one of:
//
//   - a version of a node, relationship or schema entry: the head, or a
//     before-image reached down its undo chain (body run, label and property
//     chains, out-of-line values, schema text chain);
//   - a token name, KEY_BY_ID key or STATS bundle chain read by level 3;
//   - the rest of a KEY_BY_ID chain a user-key purge cursor names (§12.4);
//   - the statistics chain being written, named by props.bin meta slot 0
//     (§12.8).
//
// A run or page none of them reaches can never be freed: it is reported as
// [KindRunLeak] or [KindPageLeak]. RETIRED pages are the reclaimer's durable
// list (§6) and are not candidates.
//
// The undo chain is followed with the rule of [checker.undoUpdate]: to an
// UPDATE of the same target written by the transaction that wrote the
// version. A version stamped FrozenTS has no predecessor to follow: purge
// hints a head's stamp only after it zeroed the head's undo pointer
// (store/record SlotPurger, §7.4).
//
// The store must be quiet, as every level requires (a clean close; doc.go):
// while a transaction is in flight, a chain it allocated may be referenced
// only by its CHAINALLOC undo record, which this step does not read, so a
// store checked under a live writer could report that chain as leaked.

// checkOutOfLine accounts the out-of-line storage of every version and
// reports the runs and overflow-chain pages nothing references.
func (c *checker) checkOutOfLine() error {
	for i := range c.s2.nodes {
		if err := c.tick(); err != nil {
			return err
		}
		c.accountNode(&c.s2.nodes[i])
	}
	for i := range c.s2.rels {
		if err := c.tick(); err != nil {
			return err
		}
		c.accountRel(&c.s2.rels[i])
	}
	if err := c.accountSchemaHistory(); err != nil {
		return err
	}
	if err := c.accountKeyCursors(); err != nil {
		return err
	}
	if c.s2.metaOK[pagefile.FileKindProps] {
		if err := c.accountChainPages(c.s2.meta[pagefile.FileKindProps].Slots[0], c.pages[pagefile.FileKindProps]); err != nil {
			return err
		}
	}
	x := c.s3
	for _, ref := range slices.Sorted(maps.Keys(c.s2.runs)) {
		if _, ok := x.refRuns[ref]; ok {
			continue
		}
		r := c.s2.runs[ref]
		c.addPage(KindRunLeak, pagefile.FileKindProps, r.page, int64(r.off),
			"run of %d units (owner %#x kind %d, %d payload bytes) referenced by no version, before-image or packed chain", r.units, r.owner, r.kind, r.payload)
	}
	const k = pagefile.FileKindProps
	for pg := range c.pages[k] {
		if err := c.tick(); err != nil {
			return err
		}
		if pagefile.IsReservedPage(k, pg) || !c.usable(k, pg) || c.typeOf(k, pg) != pagefile.PageTypeOverflow || c.code(k, pg) != pagefile.SpaceAllocated {
			continue
		}
		if _, ok := x.refPages[pg]; !ok {
			c.addPage(KindPageLeak, k, pg, -1, "ALLOCATED overflow-chain page referenced by no version, before-image or system chain")
		}
	}
	return nil
}

// accountNode references the out-of-line storage of every version of node
// r: its head, then each before-image down the live undo chain.
func (c *checker) accountNode(r *nodeRec) {
	v := nodeVersion{slot: r.slot, body: r.body}
	// The committed head of a live node was decoded, claiming, by loadNodes.
	decoded := c.s3.nodes[r.id] != nil && !c.isLoser(r.slot.Header)
	for range c.versionBound() {
		if v.slot.Header.Has(record.FlagHasDyn) {
			c.s3.refRuns[v.slot.DynRef] = struct{}{}
		}
		if !decoded && v.body != nil {
			// A version whose storage purge already freed does not decode:
			// its references end where the read failed.
			_, _, _ = c.nodeKeyPart(r.id, v, record.NoPropKey)
		}
		decoded = false
		u, live, _ := c.undoUpdate(v.slot.Header, undo.TargetNode, r.id)
		if !live || u.flags&undo.FlagInserted != 0 {
			return
		}
		img, err := record.DecodeNodeImage(u.prev, u.image)
		if err != nil {
			return
		}
		v = nodeVersion{slot: img.Slot}
		switch {
		case img.HasBody:
			v.body = img.Body
		case img.Slot.Header.Has(record.FlagHasDyn):
			v.body, _ = c.readRun(img.Slot.DynRef, r.id, record.OwnerNode, int(img.Slot.Desc.BodyBytes))
		}
	}
}

// accountRel is accountNode for relationship r.
func (c *checker) accountRel(r *relRec) {
	v := relVersion{slot: r.slot, body: r.body}
	decoded := c.s3.rels[r.id] != nil && !c.isLoser(r.slot.Header)
	for range c.versionBound() {
		if v.slot.Header.Has(record.FlagHasDyn) {
			c.s3.refRuns[v.slot.DynRef] = struct{}{}
		}
		if !decoded {
			_, _ = c.relKeyPart(r.id, &v, record.NoPropKey) // see accountNode; an inline block can hold chain references too
		}
		decoded = false
		u, live, _ := c.undoUpdate(v.slot.Header, undo.TargetRel, r.id)
		if !live || u.flags&undo.FlagInserted != 0 {
			return
		}
		img, err := record.DecodeRelImage(u.prev, u.image, c.hdr.Weight)
		if err != nil {
			return
		}
		v = relVersion{slot: img.Slot}
		if img.Slot.Header.Has(record.FlagHasDyn) {
			v.body, _ = c.readRun(img.Slot.DynRef, r.id, record.OwnerRel, -1)
		}
	}
}

// accountSchemaHistory references the text chain of every version of every
// SCHEMA entry: loadSchema read the committed one only (§12.3).
func (c *checker) accountSchemaHistory() error {
	for i := range c.tree(btree.TreeSchema) {
		if err := c.tick(); err != nil {
			return err
		}
		e := &c.s2.trees[btree.TreeSchema][i]
		if len(e.key) != 4 || len(e.val) < record.RecordHeaderBytes {
			continue // loadSchema reported it
		}
		id := binary.BigEndian.Uint32(e.key)
		c.accountSchemaText(id, e.val[record.RecordHeaderBytes:])
		h := headerOf(e.val)
		for range c.versionBound() {
			u, live, _ := c.undoUpdate(h, undo.TargetSchema, 0)
			if !live || u.flags&undo.FlagInserted != 0 {
				break
			}
			c.accountSchemaText(id, u.image)
			h = u.prev
		}
	}
	return nil
}

// accountSchemaText references the text chain of the SCHEMA value body b
// (§12.3: the value from offset 24), if it has one.
func (c *checker) accountSchemaText(id uint32, b []byte) {
	if len(b) < schemaFixedBytes || binary.LittleEndian.Uint16(b[20:])&schemaTextChain == 0 {
		return
	}
	ref, err := record.DecodeChainRef(b[schemaFixedBytes:])
	if err != nil {
		return
	}
	_, _ = chainReader{c: c}.ReadChain(c.ctx, ref, record.SchemaChainOwner(id), nil) // a chain that does not read references what it validated
}

// accountKeyCursors references the chain pages a user-key purge cursor has
// still to free: KEY_BY_ID holds chainRef of the first unfreed page,
// remainingBytes and purgeTxID (§12.4).
func (c *checker) accountKeyCursors() error {
	for i := range c.tree(btree.TreeKeyByID) {
		e := &c.s2.trees[btree.TreeKeyByID][i]
		if e.flags != btree.FlagValueChain || len(e.val) != record.ChainRefBytes+8 {
			continue
		}
		ref, err := record.DecodeChainRef(e.val[:record.ChainRefBytes])
		if err != nil || ref.Packed() {
			continue // checkUserKeys reported a malformed value
		}
		if err := c.accountChainPages(ref.Page(), record.ChainPages(ref.Total)); err != nil {
			return err
		}
	}
	return nil
}

// accountChainPages references up to n overflow-chain pages linked from
// first, stopping at a null link or at a page that is not a chain page of
// props.bin. It validates no owner or length: the pages a cursor or the
// pending statistics slot names are a chain's tail or a chain being written.
func (c *checker) accountChainPages(first, n uint64) error {
	const k = pagefile.FileKindProps
	var p page
	pg := first
	for range min(n, c.pages[k]) {
		if pg == 0 || pg >= c.pages[k] || pagefile.IsReservedPage(k, pg) || c.typeOf(k, pg) != pagefile.PageTypeOverflow {
			return nil
		}
		if _, seen := c.s3.refPages[pg]; seen {
			return nil
		}
		if err := c.readPage(k, pg, &p); err != nil {
			return err
		}
		c.s3.refPages[pg] = struct{}{}
		pg = binary.LittleEndian.Uint64(p[chainNextOff:])
	}
	return nil
}
