package storecheck

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// tooLong describes a version chain that did not end within versionBound.
const tooLong = "version chain longer than the undo history: a cycle"

// tokenInfo is one token of the TOKENS tree (§12.2).
type tokenInfo struct {
	name       string
	threshold  uint16
	entryBytes uint8
}

// schemaDef is the committed version of one SCHEMA entry (§12.3).
type schemaDef struct {
	def  record.SchemaDef
	live bool
	page uint64
	off  int
}

// nodeView is a node live at the latest committed state.
type nodeView struct {
	rec    *nodeRec
	labels []uint32
	props  []record.Prop
	body   record.NodeBody
}

// relView is a relationship live at the latest committed state.
type relView struct {
	rec    *relRec
	slot   record.RelSlot
	props  []record.Prop
	weight []byte
}

// adjKey is one adjacency entry: type, direction, neighbour, relationship.
type adjKey struct {
	nbr, rel uint64
	t        uint32
	dir      record.Dir
}

// crossref is the state of level 3.
type crossref struct {
	tokens     [4]map[uint32]tokenInfo
	schema     map[uint32]*schemaDef
	nodes      map[uint64]*nodeView
	rels       map[uint64]*relView
	chainPages map[uint64]uint64
	runOwners  map[record.PagePtr]uint64
	// refRuns and refPages are the runs and overflow-chain pages of props.bin
	// some reader reached: a version, a before-image, a system chain
	// (outofline.go).
	refRuns  map[record.PagePtr]struct{}
	refPages map[uint64]struct{}
	liveRec  map[undo.Ptr]undoRec
	txCommit map[uint64]uint64
	// rechecks are the index entries purge has still to check again (recheck.go).
	rechecks map[recheck]struct{}
	// values remembers the out-of-line values read last (valuememo.go).
	values valueMemo
	// denseLive holds each node's live dense entries.
	denseLive map[uint64][]record.DenseEntry
}

// level3 runs the cross-reference level.
func (c *checker) level3() error {
	c.cur = LevelCrossRef
	x := &crossref{
		schema:     map[uint32]*schemaDef{},
		nodes:      map[uint64]*nodeView{},
		rels:       map[uint64]*relView{},
		chainPages: map[uint64]uint64{},
		runOwners:  map[record.PagePtr]uint64{},
		refRuns:    map[record.PagePtr]struct{}{},
		refPages:   map[uint64]struct{}{},
		liveRec:    map[undo.Ptr]undoRec{},
		txCommit:   map[uint64]uint64{},
		denseLive:  map[uint64][]record.DenseEntry{},
	}
	for i := range x.tokens {
		x.tokens[i] = map[uint32]tokenInfo{}
	}
	c.s3 = x
	if !c.hdrOK || c.s2.entryBytes == 0 {
		return nil // level 1 reported the file headers; nothing decodes without them
	}
	for _, st := range c.s2.streams {
		for _, r := range st.recs {
			x.liveRec[r.ptr] = r
			if r.kind == undo.KindTxHdr && r.state == undo.TxCommitted {
				x.txCommit[r.txid] = r.commitTS
			}
		}
	}
	steps := []func() error{
		c.loadRechecks, c.loadTokens, c.loadSchema, c.loadNodes, c.loadRels, c.loadDense,
		c.checkAdjacency, c.checkUserKeys, c.checkTokenIndexes, c.checkPropertyIndexes,
		c.checkConstraints, c.checkCounts, c.checkStats, c.checkFreeIDs, c.checkMVCC,
		c.checkOutOfLine,
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// tree returns the walked entries of index.bin tree id.
func (c *checker) tree(id uint32) []entry { return c.s2.trees[id] }

// addEntry records a finding located at a tree entry of index.bin.
func (c *checker) addEntry(kind Kind, e *entry, format string, args ...any) {
	c.addPage(kind, pagefile.FileKindIndex, e.page, int64(e.off), format, args...)
}

// hasToken reports whether token id of kind exists.
func (c *checker) hasToken(kind record.TokenKind, id uint32) bool {
	_, ok := c.s3.tokens[kind][id]
	return ok
}

// loadTokens decodes the TOKENS tree and checks it against TOKEN_NAMES and
// the token high-waters (§12.2).
func (c *checker) loadTokens() error {
	x := c.s3
	m := &c.s2.meta[pagefile.FileKindIndex]
	hwSlot := [4]int{0, pagefile.MetaSlotLabelTokenHighWater, pagefile.MetaSlotRelTypeTokenHighWater, pagefile.MetaSlotPropKeyTokenHighWater}
	names := map[string]*entry{}
	for i := range c.tree(btree.TreeTokenNames) {
		e := &c.s2.trees[btree.TreeTokenNames][i]
		names[string(e.key)] = e
	}
	matched := map[string]bool{}
	for i := range c.tree(btree.TreeTokens) {
		if err := c.tick(); err != nil {
			return err
		}
		e := &c.s2.trees[btree.TreeTokens][i]
		if len(e.key) != 5 || e.flags != 0 {
			c.addEntry(KindToken, e, "TOKENS key of %d bytes, flags %d", len(e.key), e.flags)
			continue
		}
		kind := record.TokenKind(e.key[0])
		id := binary.BigEndian.Uint32(e.key[1:])
		if !kind.Valid() || id < record.FirstTokenID || id > record.MaxTokenID {
			c.addEntry(KindToken, e, "TOKENS key kind %d id %d", kind, id)
			continue
		}
		if c.s2.metaOK[pagefile.FileKindIndex] && uint64(id) >= m.Slots[hwSlot[kind]] {
			c.addEntry(KindToken, e, "%s token %d at or above the high-water %d", kind, id, m.Slots[hwSlot[kind]])
		}
		tok, reason := c.decodeToken(kind, id, e.val)
		if reason != "" {
			c.addEntry(KindToken, e, "%s token %d: %s", kind, id, reason)
			continue
		}
		x.tokens[kind][id] = tok
		key, flags := record.AppendTokenNameKey(nil, kind, tok.name, id)
		ne, ok := names[string(key)]
		switch {
		case !ok:
			c.addEntry(KindToken, e, "%s token %d %q has no TOKEN_NAMES entry", kind, id, tok.name)
		case ne.flags != flags || !bytes.Equal(ne.val, record.AppendTokenNamesValue(nil, id)):
			c.addEntry(KindToken, ne, "TOKEN_NAMES entry of %s %q maps to %x (flags %d), want token %d", kind, tok.name, ne.val, ne.flags, id)
		}
		matched[string(key)] = true
	}
	for k, e := range names {
		if !matched[k] {
			c.addEntry(KindToken, e, "TOKEN_NAMES entry %x names no token", e.key)
		}
	}
	return nil
}

// decodeToken decodes a TOKENS value (§12.2).
func (c *checker) decodeToken(kind record.TokenKind, id uint32, v []byte) (tokenInfo, string) {
	if len(v) < record.TokenValueHeaderBytes {
		return tokenInfo{}, fmt.Sprintf("value of %d bytes", len(v))
	}
	le := binary.LittleEndian
	n := le.Uint32(v)
	flags := le.Uint16(v[4:])
	tok := tokenInfo{threshold: le.Uint16(v[6:]), entryBytes: v[8]}
	switch {
	case !allZero(v[9:record.TokenValueHeaderBytes]) || flags&^1 != 0:
		return tok, "reserved bytes or unknown flags set"
	case kind == record.TokenRelType && (int(tok.entryBytes) != c.s2.entryBytes || int(tok.threshold) != record.Threshold(int(tok.entryBytes))):
		return tok, fmt.Sprintf("relationship type entry bytes %d threshold %d, store has %d and %d", tok.entryBytes, tok.threshold, c.s2.entryBytes, record.Threshold(c.s2.entryBytes))
	case kind != record.TokenRelType && (tok.threshold != 0 || tok.entryBytes != 0):
		return tok, "adjacency fields set on a token that is not a relationship type"
	}
	rest := v[record.TokenValueHeaderBytes:]
	if flags&1 == 0 {
		if uint64(len(rest)) != uint64(n) {
			return tok, fmt.Sprintf("inline name of %d bytes, nameBytes %d", len(rest), n)
		}
		tok.name = string(rest)
		return tok, ""
	}
	ref, err := record.DecodeChainRef(rest)
	if err != nil || len(rest) != record.ChainRefBytes || ref.Total != uint64(n) {
		return tok, fmt.Sprintf("name chain reference %x malformed or not of %d bytes", rest, n)
	}
	name, err := chainReader{c: c, claim: true}.ReadChain(c.ctx, ref, record.TokenChainOwner(kind, id), nil)
	if err != nil {
		return tok, fmt.Sprintf("name chain: %v", err)
	}
	tok.name = string(name)
	return tok, ""
}

// Schema value layout (§12.3), after the 24-byte record header.
const (
	schemaFixedBytes = 24
	schemaTextChain  = 1
)

// loadSchema decodes the SCHEMA tree at its committed versions (§12.3).
func (c *checker) loadSchema() error {
	x := c.s3
	hw := c.s2.meta[pagefile.FileKindIndex].Slots[pagefile.MetaSlotSchemaHighWater]
	trees := map[uint32]uint32{}
	for i := range c.tree(btree.TreeSchema) {
		e := &c.s2.trees[btree.TreeSchema][i]
		if len(e.key) != 4 || len(e.val) < record.RecordHeaderBytes || e.flags != 0 {
			c.addEntry(KindSchema, e, "SCHEMA entry key of %d bytes, value of %d bytes, flags %d", len(e.key), len(e.val), e.flags)
			continue
		}
		id := binary.BigEndian.Uint32(e.key)
		if c.s2.metaOK[pagefile.FileKindIndex] && uint64(id) >= hw {
			c.addEntry(KindSchema, e, "schema id %d at or above the high-water %d", id, hw)
		}
		h := headerOf(e.val)
		if err := h.Validate(); err != nil {
			c.addEntry(KindSchema, e, "schema %d header: %v", id, err)
			continue
		}
		body := e.val[record.RecordHeaderBytes:]
		h, body, absent, reason := c.resolveSchema(h, body)
		if reason != "" {
			c.addEntry(KindMVCC, e, "schema %d: %s", id, reason)
			continue
		}
		if absent {
			continue
		}
		def, reason := c.decodeSchema(id, body)
		if reason != "" {
			c.addEntry(KindSchema, e, "schema %d: %s", id, reason)
			continue
		}
		sd := &schemaDef{def: def, live: !h.Has(record.FlagDeleted), page: e.page, off: e.off}
		x.schema[id] = sd
		if !sd.live {
			continue
		}
		c.checkSchemaRefs(e, &def)
		if def.TreeID != 0 {
			if prev, dup := trees[def.TreeID]; dup {
				c.addEntry(KindSchema, e, "schema %d and %d both name tree %d", prev, id, def.TreeID)
			}
			trees[def.TreeID] = id
		}
	}
	return nil
}

// checkSchemaRefs checks the tokens and tree a live definition names.
func (c *checker) checkSchemaRefs(e *entry, def *record.SchemaDef) {
	tk := record.TokenLabel
	if def.Entity == record.SchemaRelationships {
		tk = record.TokenRelType
	}
	if def.TokenID != 0 && !c.hasToken(tk, def.TokenID) {
		c.addEntry(KindSchema, e, "schema %d names missing %s token %d", def.ID, tk, def.TokenID)
	}
	if def.PropKeyID != record.NoPropKey && !c.hasToken(record.TokenPropKey, def.PropKeyID) {
		c.addEntry(KindSchema, e, "schema %d names missing property key %d", def.ID, def.PropKeyID)
	}
	if def.TreeID != 0 {
		if d, ok := c.s2.dir[def.TreeID]; !ok || d.flags&treeInUse == 0 {
			c.addEntry(KindSchema, e, "schema %d names tree %d, which is not in use", def.ID, def.TreeID)
		}
	}
}

// decodeSchema decodes a SCHEMA value body (§12.3: the value from offset
// 24).
func (c *checker) decodeSchema(id uint32, b []byte) (record.SchemaDef, string) {
	if len(b) < schemaFixedBytes {
		return record.SchemaDef{}, fmt.Sprintf("body of %d bytes", len(b))
	}
	le := binary.LittleEndian
	d := record.SchemaDef{
		ID: id, Kind: record.SchemaDefKind(b[0]), Entity: record.SchemaEntity(b[1]), SubKind: b[2], State: record.SchemaState(b[3]),
		TokenID: le.Uint32(b[4:]), PropKeyID: le.Uint32(b[8:]), TreeID: le.Uint32(b[12:]),
	}
	nb, tb := le.Uint16(b[16:]), le.Uint16(b[18:])
	n, t := int(nb), int(tb)
	flags := le.Uint16(b[20:])
	if flags&^schemaTextChain != 0 || le.Uint16(b[22:]) != 0 {
		return d, "unknown flags or reserved bytes"
	}
	if err := d.Validate(); err != nil {
		return d, err.Error()
	}
	rest := b[schemaFixedBytes:]
	var text []byte
	if flags&schemaTextChain != 0 {
		ref, err := record.DecodeChainRef(rest)
		if err != nil || len(rest) != record.ChainRefBytes || ref.Total != uint64(nb)+uint64(tb) || n+t <= record.SchemaTextInlineMaxBytes {
			return d, "text chain reference malformed"
		}
		if text, err = (chainReader{c: c, claim: true}).ReadChain(c.ctx, ref, record.SchemaChainOwner(id), nil); err != nil {
			return d, fmt.Sprintf("text chain: %v", err)
		}
	} else {
		if n+t > record.SchemaTextInlineMaxBytes || len(rest) != pad8(n)+pad8(t) {
			return d, fmt.Sprintf("inline text of %d bytes for name %d and type text %d", len(rest), n, t)
		}
		text = append(append(text, rest[:n]...), rest[pad8(n):pad8(n)+t]...)
	}
	d.Name, d.TypeText = string(text[:n]), string(text[n:])
	return d, ""
}

// headerOf decodes the record header leading b (§7.1).
func headerOf(b []byte) record.Header {
	var w [record.RecordHeaderWords]uint64
	for i := range w {
		w[i] = binary.LittleEndian.Uint64(b[8*i:])
	}
	return record.HeaderFromWords(w)
}

// isLoser reports whether header h is stamped by a loser of the end of the
// log: such a version is not committed (§7.2, §15.7).
func (c *checker) isLoser(h record.Header) bool {
	return h.Uncommitted() && c.log.losers[h.Stamp]
}

// updRec is a decoded UPDATE undo record (§13.3).
type updRec struct {
	prev   record.Header
	key    []byte
	image  []byte
	txid   uint64
	target uint64
	flags  undo.Flags
	tk     undo.TargetKind
}

// undoUpdate reads the UPDATE record that holds the predecessor of the
// version whose header is v (§7.2, §13.3). live is false when v's undo
// pointer names no record of the live undo history: null, purged, or a
// position whose undo page purge freed and the allocator reused — told
// apart by checking that the record is an UPDATE of the same target written
// by the transaction that wrote v (its txid stamp, or the commit timestamp
// of that transaction's live TXHDR). why says which, for callers that
// require a live predecessor.
func (c *checker) undoUpdate(v record.Header, tk undo.TargetKind, target uint64) (u updRec, live bool, why string) {
	ptr := v.UndoPtr
	if ptr.IsNull() {
		return u, false, "null undo pointer"
	}
	pg, off := ptr.Page(), int(ptr.Offset())
	up, ok := c.s2.undoPages[pg]
	if !ok || off < up.liveFrom {
		return u, false, fmt.Sprintf("undo pointer %d:%d names purged history", pg, off)
	}
	r, ok := c.s3.liveRec[ptr]
	if !ok || r.kind != undo.KindUpdate {
		return u, false, fmt.Sprintf("undo pointer %d:%d names no UPDATE record", pg, off)
	}
	var p page
	if err := c.readPage(pagefile.FileKindUndo, pg, &p); err != nil {
		return u, false, err.Error()
	}
	b := p[off : off+r.bytes]
	le := binary.LittleEndian
	kb := int(le.Uint16(b[22:]))
	ib := int(le.Uint32(b[56:]))
	if r.bytes < undo.UpdateFixedBytes || undo.UpdateBytes(kb, ib) != r.bytes {
		return u, false, fmt.Sprintf("UPDATE at %d:%d of %d bytes does not hold key %d and image %d", pg, off, r.bytes, kb, ib)
	}
	u = updRec{
		flags: undo.Flags(b[1]), txid: r.txid, tk: undo.TargetKind(b[20]), target: le.Uint64(b[24:]),
		prev: headerOf(b[32:]),
	}
	if u.tk != tk || u.target != target {
		return u, false, fmt.Sprintf("UPDATE at %d:%d targets kind %d id %d, want kind %d id %d", pg, off, u.tk, u.target, tk, target)
	}
	switch {
	case v.Uncommitted():
		ok = u.txid == v.Stamp
	case v.Stamp == 0:
		ok = false // FrozenTS: visible to every snapshot, its history purgeable
	default:
		ts, known := c.s3.txCommit[u.txid]
		ok = known && ts == v.Stamp
	}
	if !ok {
		return u, false, fmt.Sprintf("UPDATE at %d:%d was written by transaction %#x, not by the writer of the version stamped %#x", pg, off, u.txid, v.Stamp)
	}
	ko := undo.UpdateFixedBytes - 8
	u.key = bytes.Clone(b[ko : ko+kb])
	u.image = bytes.Clone(b[ko+pad8(kb) : ko+pad8(kb)+ib])
	return u, true, ""
}

// versionBound bounds the versions a walk down one chain visits: the head, and
// one for each undo record of the live history, which holds one before-image. A
// longer walk visited some record twice.
func (c *checker) versionBound() int { return len(c.s3.liveRec) + 1 }

// resolveSchema returns the committed version of the schema entry whose
// head is (h, body).
func (c *checker) resolveSchema(h record.Header, body []byte) (record.Header, []byte, bool, string) {
	for range c.versionBound() {
		if !c.isLoser(h) {
			return h, body, false, ""
		}
		u, live, why := c.undoUpdate(h, undo.TargetSchema, 0)
		if !live {
			return h, body, false, "loser version: " + why
		}
		if u.flags&undo.FlagInserted != 0 {
			return h, body, true, ""
		}
		h, body = u.prev, u.image
	}
	return h, body, false, tooLong
}

// resolveHeader returns the committed header of a versioned entry whose head
// is h: dense entries and user-key entries keep only their header in undo.
func (c *checker) resolveHeader(h record.Header, tk undo.TargetKind, target uint64) (record.Header, bool, string) {
	for range c.versionBound() {
		if !c.isLoser(h) {
			return h, false, ""
		}
		u, live, why := c.undoUpdate(h, tk, target)
		if !live {
			return h, false, "loser version: " + why
		}
		if u.flags&undo.FlagInserted != 0 {
			return h, true, ""
		}
		h = u.prev
	}
	return h, false, tooLong
}

// nodeVersion is one version of a node record.
type nodeVersion struct {
	slot record.NodeSlot
	body []byte
}

// nodeVersions calls yield with the versions of node r from its head down
// the undo chain while the history is live; yield returning false stops,
// and inserted reports the absent predecessor of an INSERTED version. The
// result describes a chain that could not be read.
func (c *checker) nodeVersions(r *nodeRec, yield func(v nodeVersion, inserted bool) bool) string {
	v := nodeVersion{slot: r.slot, body: r.body}
	for range c.versionBound() {
		if !yield(v, false) {
			return ""
		}
		next, inserted, live, reason := c.olderNode(r.id, v)
		if !live {
			return "" // the rest of the history is purged
		}
		if reason != "" {
			return reason
		}
		if inserted {
			yield(nodeVersion{}, true)
			return ""
		}
		v = next
	}
	return tooLong
}

// olderNode returns the version of node id that v replaced, read from v's
// UPDATE undo record. live is false when that record is purged history;
// inserted reports that v created the node.
func (c *checker) olderNode(id uint64, v nodeVersion) (older nodeVersion, inserted, live bool, reason string) {
	u, live, why := c.undoUpdate(v.slot.Header, undo.TargetNode, id)
	if !live {
		return older, false, false, why
	}
	if u.flags&undo.FlagInserted != 0 {
		return older, true, true, ""
	}
	img, err := record.DecodeNodeImage(u.prev, u.image)
	if err != nil {
		return older, false, true, fmt.Sprintf("before-image of node %d: %v", id, err)
	}
	older = nodeVersion{slot: img.Slot}
	if img.HasBody {
		older.body = bytes.Clone(img.Body)
	} else if img.Slot.Header.Has(record.FlagHasDyn) {
		older.body, _ = c.readRun(img.Slot.DynRef, id, record.OwnerNode, int(img.Slot.Desc.BodyBytes))
	}
	return older, false, true, ""
}

// relVersion is one version of a relationship record.
type relVersion struct {
	slot record.RelSlot
	body []byte
}

// relVersions is nodeVersions for relationship r.
func (c *checker) relVersions(r *relRec, yield func(v relVersion, inserted bool) bool) string {
	v := relVersion{slot: r.slot, body: r.body}
	for range c.versionBound() {
		if !yield(v, false) {
			return ""
		}
		next, inserted, live, reason := c.olderRel(r.id, &v)
		if !live {
			return "" // the rest of the history is purged
		}
		if reason != "" {
			return reason
		}
		if inserted {
			yield(relVersion{}, true)
			return ""
		}
		v = next
	}
	return tooLong
}

// olderRel is olderNode for relationship id.
func (c *checker) olderRel(id uint64, v *relVersion) (older relVersion, inserted, live bool, reason string) {
	u, live, why := c.undoUpdate(v.slot.Header, undo.TargetRel, id)
	if !live {
		return older, false, false, why
	}
	if u.flags&undo.FlagInserted != 0 {
		return older, true, true, ""
	}
	img, err := record.DecodeRelImage(u.prev, u.image, c.hdr.Weight)
	if err != nil {
		return older, false, true, fmt.Sprintf("before-image of relationship %d: %v", id, err)
	}
	older = relVersion{slot: img.Slot}
	if img.Slot.Header.Has(record.FlagHasDyn) {
		older.body, _ = c.readRun(img.Slot.DynRef, id, record.OwnerRel, -1)
	}
	return older, false, true, ""
}

// committedNode returns the latest committed version of node r: the first
// version down the chain not stamped by a loser of the end of the log. ok is
// false when that version is absent (a loser's insert) or unreadable; an
// unreadable loser chain is a finding.
func (c *checker) committedNode(r *nodeRec) (nodeVersion, bool) {
	v := nodeVersion{slot: r.slot, body: r.body}
	for range c.versionBound() {
		if !c.isLoser(v.slot.Header) {
			return v, true
		}
		next, inserted, live, reason := c.olderNode(r.id, v)
		if !live {
			reason = "loser version: " + reason
		}
		if reason != "" {
			c.addPage(KindMVCC, pagefile.FileKindNodes, r.page, int64(r.off), "node %d: %s", r.id, reason)
			return v, false
		}
		if inserted {
			return v, false
		}
		v = next
	}
	c.addPage(KindMVCC, pagefile.FileKindNodes, r.page, int64(r.off), "node %d: loser %s", r.id, tooLong)
	return v, false
}

// committedRel is committedNode for relationship r.
func (c *checker) committedRel(r *relRec) (relVersion, bool) {
	v := relVersion{slot: r.slot, body: r.body}
	for range c.versionBound() {
		if !c.isLoser(v.slot.Header) {
			return v, true
		}
		next, inserted, live, reason := c.olderRel(r.id, &v)
		if !live {
			reason = "loser version: " + reason
		}
		if reason != "" {
			c.addPage(KindMVCC, pagefile.FileKindRels, r.page, int64(r.off), "relationship %d: %s", r.id, reason)
			return v, false
		}
		if inserted {
			return v, false
		}
		v = next
	}
	c.addPage(KindMVCC, pagefile.FileKindRels, r.page, int64(r.off), "relationship %d: loser %s", r.id, tooLong)
	return v, false
}

// nodeData decodes the labels and properties of the latest committed version of a node,
// and records the ownership of its chains.
func (c *checker) nodeData(id uint64, v nodeVersion) (record.NodeBody, []uint32, []record.Prop, string) {
	nb, labels, block, cr, reason := c.nodeBlock(id, v, true)
	if reason != "" {
		return nb, nil, nil, reason
	}
	props, err := record.DecodeProps(c.ctx, block, id, cr, nil)
	if err != nil {
		return nb, nil, nil, fmt.Sprintf("properties: %v", err)
	}
	return nb, labels, props, ""
}

// nodeKeyPart decodes any version of a node, as nodeData does but without a claim, and
// returns its labels, none when it cannot be read, and what [checker.propKeyPart] returns
// for property key.
func (c *checker) nodeKeyPart(id uint64, v nodeVersion, key uint32) (labels []uint32, part string, ok bool) {
	_, labels, block, cr, reason := c.nodeBlock(id, v, false)
	if reason != "" {
		return nil, "", false
	}
	part, ok, err := c.propKeyPart(block, id, cr, key)
	if err != nil {
		return nil, "", false
	}
	return labels, part, ok
}

// nodeBlock returns the labels and the property block of a node version, and the reader
// of its chains. claim records chain ownership (the latest committed version only). Purge
// may have marked the chains of a version that another committed one has replaced, and of
// a deleted record, RETIRED before it drops the version (§15.6).
func (c *checker) nodeBlock(id uint64, v nodeVersion, claim bool) (nb record.NodeBody, labels []uint32, block []byte, cr chainReader, reason string) {
	if v.body == nil {
		return nb, nil, nil, cr, "body unreadable"
	}
	nb, err := record.ParseNodeBody(v.slot.Desc, v.body, c.s2.entryBytes, id)
	if err != nil {
		return nb, nil, nil, cr, err.Error()
	}
	cr = chainReader{c: c, claim: claim, retiredOK: !claim && !c.isLoser(v.slot.Header)}
	if ref, chained := nb.LabelChain(); chained {
		b, err := cr.ReadChain(c.ctx, ref, id, nil)
		if err != nil {
			return nb, nil, nil, cr, fmt.Sprintf("label chain: %v", err)
		}
		if len(b) != 4*nb.LabelCount() {
			return nb, nil, nil, cr, fmt.Sprintf("label chain of %d bytes for %d labels", len(b), nb.LabelCount())
		}
		for i := 0; i < len(b); i += 4 {
			l := binary.LittleEndian.Uint32(b[i:])
			if len(labels) > 0 && labels[len(labels)-1] >= l {
				return nb, nil, nil, cr, "chained labels not strictly ascending"
			}
			labels = append(labels, l)
		}
	} else {
		labels = nb.AppendLabels(nil)
	}
	block = nb.PropBlock()
	if ref, chained := nb.PropsChain(); chained {
		b, err := cr.ReadChain(c.ctx, ref, id, nil)
		if err != nil {
			return nb, nil, nil, cr, fmt.Sprintf("property chain: %v", err)
		}
		block = b
	}
	return nb, labels, block, cr, ""
}

// relData decodes the weight and properties of the latest committed version of a
// relationship (§9.1), and records the ownership of its chains.
func (c *checker) relData(id uint64, v *relVersion) ([]byte, []record.Prop, string) {
	weight, block, cr, reason := c.relBlock(id, v, true)
	if reason != "" {
		return nil, nil, reason
	}
	props, err := record.DecodeProps(c.ctx, block, id, cr, nil)
	if err != nil {
		return nil, nil, fmt.Sprintf("properties: %v", err)
	}
	return weight, props, ""
}

// relKeyPart decodes any version of a relationship, as relData does but without a claim,
// and returns what [checker.propKeyPart] returns for property key.
func (c *checker) relKeyPart(id uint64, v *relVersion, key uint32) (part string, ok bool) {
	_, block, cr, reason := c.relBlock(id, v, false)
	if reason != "" {
		return "", false
	}
	part, ok, err := c.propKeyPart(block, id, cr, key)
	return part, ok && err == nil
}

// relBlock returns the weight and the property block of a relationship version, and the
// reader of its chains. claim is that of [checker.nodeBlock].
func (c *checker) relBlock(id uint64, v *relVersion, claim bool) (weight, block []byte, cr chainReader, reason string) {
	s := &v.slot
	we := c.hdr.Weight
	if !s.Header.Has(record.FlagHasDyn) {
		tail := s.Tail[:]
		off := 0
		switch we.Kind {
		case pagefile.WeightFixed:
			weight, off = tail[:we.Width], pad8(int(we.Width))
		case pagefile.WeightCodec:
			l, k := binary.Uvarint(tail)
			if k <= 0 || l > record.RelTailBytes || int(l) > len(tail)-k {
				return nil, nil, cr, "inline codec weight beyond the slot"
			}
			weight, off = tail[k:k+int(l)], k+int(l)
		}
		if int(s.PropBytes) > len(tail)-off {
			return nil, nil, cr, "inline property block beyond the slot"
		}
		block = tail[off : off+int(s.PropBytes)]
	} else {
		if v.body == nil {
			return nil, nil, cr, "body unreadable"
		}
		body := v.body
		if we.Kind == pagefile.WeightFixed && we.Width <= 8 {
			weight = s.Tail[8 : 8+we.Width]
		}
		if s.Flags&record.RelWeightInBody != 0 {
			l, k := binary.Uvarint(body)
			if k <= 0 || l > record.MaxRelBodyBytes || int(l) > len(body)-k {
				return nil, nil, cr, "body weight beyond the body"
			}
			weight, body = body[k:k+int(l)], body[k+int(l):]
		}
		block = body
	}
	cr = chainReader{c: c, claim: claim, retiredOK: !claim && !c.isLoser(s.Header)}
	if s.Flags&record.RelPropsChain != 0 {
		ref, err := record.DecodeChainRef(block)
		if err != nil || len(block) != record.ChainRefBytes {
			return nil, nil, cr, "chained property area is not a chain reference"
		}
		if block, err = cr.ReadChain(c.ctx, ref, id, nil); err != nil {
			return nil, nil, cr, fmt.Sprintf("property chain: %v", err)
		}
	}
	return weight, block, cr, ""
}

// loadNodes resolves every in-use node to its latest committed version and
// decodes the live ones (§8).
func (c *checker) loadNodes() error {
	x := c.s3
	for i := range c.s2.nodes {
		if err := c.tick(); err != nil {
			return err
		}
		r := &c.s2.nodes[i]
		if !r.bodyOK && !c.isLoser(r.slot.Header) {
			continue // level 2 reported the body
		}
		v, ok := c.committedNode(r)
		if !ok || !v.slot.Header.InUse() || v.slot.Header.Has(record.FlagDeleted) {
			continue
		}
		if v.slot.Header.Has(record.FlagHasDyn) {
			c.claimRun(v.slot.DynRef, r.id)
		}
		nb, labels, props, reason := c.nodeData(r.id, v)
		if reason != "" {
			c.addPage(KindProperty, pagefile.FileKindNodes, r.page, int64(r.off), "node %d: %s", r.id, reason)
			continue
		}
		for _, l := range labels {
			if !c.hasToken(record.TokenLabel, l) {
				c.addPage(KindToken, pagefile.FileKindNodes, r.page, int64(r.off), "node %d has label %d, which is not a token", r.id, l)
			}
		}
		c.checkPropKeys(pagefile.FileKindNodes, r.page, r.off, "node", r.id, props)
		x.nodes[r.id] = &nodeView{rec: r, labels: labels, props: props, body: nb}
		c.rep.Stats.LiveNodes++
	}
	return nil
}

// checkPropKeys checks that every property key of an entity is a token.
func (c *checker) checkPropKeys(k pagefile.FileKind, pg uint64, off int, what string, id uint64, props []record.Prop) {
	for _, p := range props {
		if !c.hasToken(record.TokenPropKey, p.Key) {
			c.addPage(KindProperty, k, pg, int64(off), "%s %d has property key %d, which is not a token", what, id, p.Key)
		}
	}
}

// loadRels resolves every in-use relationship to its latest committed
// version, decodes the live ones and checks their endpoints (§9).
func (c *checker) loadRels() error {
	x := c.s3
	for i := range c.s2.rels {
		if err := c.tick(); err != nil {
			return err
		}
		r := &c.s2.rels[i]
		if !r.bodyOK && !c.isLoser(r.slot.Header) {
			continue
		}
		v, ok := c.committedRel(r)
		if !ok || !v.slot.Header.InUse() || v.slot.Header.Has(record.FlagDeleted) {
			continue
		}
		if v.slot.Header.Has(record.FlagHasDyn) {
			c.claimRun(v.slot.DynRef, r.id)
		}
		weight, props, reason := c.relData(r.id, &v)
		if reason != "" {
			c.addPage(KindProperty, pagefile.FileKindRels, r.page, int64(r.off), "relationship %d: %s", r.id, reason)
			continue
		}
		if !c.hasToken(record.TokenRelType, v.slot.Type) {
			c.addPage(KindToken, pagefile.FileKindRels, r.page, int64(r.off), "relationship %d has type %d, which is not a token", r.id, v.slot.Type)
		}
		for _, end := range [2]uint64{v.slot.Src, v.slot.Dst} {
			if _, live := x.nodes[end]; !live {
				c.addPage(KindDanglingEndpoint, pagefile.FileKindRels, r.page, int64(r.off), "relationship %d (%d→%d) endpoint %d is not a live node", r.id, v.slot.Src, v.slot.Dst, end)
				break
			}
		}
		c.checkPropKeys(pagefile.FileKindRels, r.page, r.off, "relationship", r.id, props)
		x.rels[r.id] = &relView{rec: r, slot: v.slot, props: props, weight: weight}
		c.rep.Stats.LiveRels++
	}
	return nil
}

// loadDense decodes every dense entry and keeps the live ones (§12.10).
func (c *checker) loadDense() error {
	x := c.s3
	for node, ents := range c.s2.dense {
		for i := range ents {
			if err := c.tick(); err != nil {
				return err
			}
			e := &ents[i]
			de, err := record.DecodeDenseEntry(e.key, e.val, node, c.hdr.Weight.Copy)
			if err == nil {
				err = de.Header.Validate()
			}
			if err != nil {
				c.addPage(KindAdjacency, pagefile.FileKindDense, e.page, int64(e.off), "dense entry of node %d: %v", node, err)
				continue
			}
			h, absent, reason := c.resolveHeader(de.Header, undo.TargetDense, node)
			if reason != "" {
				c.addPage(KindMVCC, pagefile.FileKindDense, e.page, int64(e.off), "dense entry of node %d: %s", node, reason)
				continue
			}
			if absent || h.Has(record.FlagDeleted) {
				continue
			}
			de.Header = h
			x.denseLive[node] = append(x.denseLive[node], de)
		}
	}
	return nil
}
