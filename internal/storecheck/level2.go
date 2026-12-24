package storecheck

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// codeUnknown marks a page whose space-map code could not be read.
const codeUnknown pagefile.SpaceCode = 0xFF

// structure is what level 2 learned for level 3.
type structure struct {
	meta   [7]pagefile.MetaPage
	metaOK [7]bool
	// space holds each page's space-map code (files with a map).
	space [7][]pagefile.SpaceCode
	// reached names the owner of every page a structure walk claimed.
	reached [7]map[uint64]string
	// dir is the root directory; trees the entries of each walked tree.
	dir   map[uint32]dirEntry
	trees map[uint32][]entry
	// layer is the dense root layer; dense the entries of each sub-tree.
	layer []entry
	dense map[uint64][]entry
	// runs are the run starts of every dynamic page, by dynRef.
	runs map[record.PagePtr]runInfo
	// undo pages by page number, and the stream directory.
	undoPages map[uint64]undoPage
	streams   map[int]streamInfo
	// nodes and rels are the in-use slots in id order; nodeIdx and relIdx
	// map an id to its index.
	nodes   []nodeRec
	rels    []relRec
	nodeIdx map[uint64]int
	relIdx  map[uint64]int
	// entryBytes is the inline adjacency entry width (§8.5).
	entryBytes int
}

// runInfo is one run of a dynamic page (§10.1).
type runInfo struct {
	owner   uint64
	kind    record.OwnerKind
	units   int
	payload int
	page    uint64
	off     int
}

// nodeRec is one in-use node slot.
type nodeRec struct {
	id     uint64
	page   uint64
	off    int
	slot   record.NodeSlot
	body   []byte
	bodyOK bool
}

// relRec is one in-use relationship slot.
type relRec struct {
	id   uint64
	page uint64
	off  int
	slot record.RelSlot
	// body is the run body of a record with FlagHasDyn.
	body   []byte
	bodyOK bool
}

// level2 runs the structure level.
func (c *checker) level2() error {
	c.cur = LevelStructure
	s := &structure{
		dense:   map[uint64][]entry{},
		runs:    map[record.PagePtr]runInfo{},
		nodeIdx: map[uint64]int{},
		relIdx:  map[uint64]int{},
		trees:   map[uint32][]entry{},
	}
	for i := range s.reached {
		s.reached[i] = map[uint64]string{}
	}
	if c.hdrOK {
		s.entryBytes = record.EntryBytesFor(c.hdr.Weight)
	}
	c.s2 = s
	steps := []func() error{
		c.checkMeta, c.checkSpaceMaps, c.checkDynamicPages, c.checkTrees,
		c.checkUndo, c.checkNodes, c.checkRels, c.checkUnreached,
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// usedMetaSlots is the number of leading meta slots each file uses (§5.2);
// every later slot must be zero, except the bulk-load anchor slots of
// index.bin (anchor.go).
var usedMetaSlots = [7]int{
	pagefile.FileKindNodes: 1, pagefile.FileKindRels: 1, pagefile.FileKindProps: 1,
	pagefile.FileKindDense: 1, pagefile.FileKindIndex: 7, pagefile.FileKindUndo: 0,
}

// checkMeta decodes every meta page (§5.2).
func (c *checker) checkMeta() error {
	s := c.s2
	for _, k := range pagefile.FileKinds() {
		if !c.usable(k, pagefile.MetaPageNo) {
			continue
		}
		if err := c.readPage(k, pagefile.MetaPageNo, &c.scratch); err != nil {
			return err
		}
		m, err := pagefile.DecodeMeta(&c.scratch, k, c.seed())
		if err != nil {
			c.addPage(KindMeta, k, pagefile.MetaPageNo, -1, "%v", err)
			continue
		}
		s.meta[k], s.metaOK[k] = m, true
		for i := usedMetaSlots[k]; i < pagefile.MetaSlots; i++ {
			if k == pagefile.FileKindIndex && isAnchorSlot(i) {
				continue // bulk-load anchors: checkAnchors
			}
			if k.HasSpaceMap() && i == pagefile.MetaSlotMapGroups {
				if n := (c.pages[k] + pagefile.SpaceMapGroupPages - 1) / pagefile.SpaceMapGroupPages; m.Slots[i] < 1 || m.Slots[i] > n {
					c.addPage(KindMeta, k, pagefile.MetaPageNo, int64(64+8*i), "%d space-map groups, want 1 to %d", m.Slots[i], n)
				}
				continue
			}
			if m.Slots[i] != 0 {
				c.addPage(KindMeta, k, pagefile.MetaPageNo, int64(64+8*i), "unused meta slot %d holds %d", i, m.Slots[i])
			}
		}
	}
	if s.metaOK[pagefile.FileKindIndex] {
		m := &s.meta[pagefile.FileKindIndex]
		for slot := range 3 {
			if m.Slots[slot] > uint64(record.MaxTokenID)+1 {
				c.addPage(KindMeta, pagefile.FileKindIndex, pagefile.MetaPageNo, int64(64+8*slot), "token high-water %d above the token id range", m.Slots[slot])
			}
		}
		if hw := m.Slots[pagefile.MetaSlotUserTreeHighWater]; hw > btree.MaxTrees {
			c.addPage(KindMeta, pagefile.FileKindIndex, pagefile.MetaPageNo, int64(64+8*pagefile.MetaSlotUserTreeHighWater), "user tree high-water %d above %d", hw, btree.MaxTrees)
		}
	}
	return nil
}

// checkSpaceMaps reads every space map (§6) and checks each code against
// the page it describes: codes allowed in the file, no allocated page beyond
// the end of the file, an allocated page initialised with a type its code
// allows.
func (c *checker) checkSpaceMaps() error {
	s := c.s2
	for _, k := range pagefile.FileKinds() {
		if !k.HasSpaceMap() || c.files[k] == nil {
			continue
		}
		n := c.pages[k]
		codes := make([]pagefile.SpaceCode, n)
		groups := (n + pagefile.SpaceMapGroupPages - 1) / pagefile.SpaceMapGroupPages
		for g := range groups {
			if err := c.readGroup(k, g, codes); err != nil {
				return err
			}
		}
		s.space[k] = codes
		for pg := range n {
			if err := c.tick(); err != nil {
				return err
			}
			if pagefile.IsReservedPage(k, pg) || codes[pg] == codeUnknown || c.bad[k][pg] {
				continue
			}
			if reason := codeReason(k, codes[pg], c.types[k][pg]); reason != "" {
				c.addPage(KindSpaceMap, k, pg, -1, "%s", reason)
			}
		}
	}
	return nil
}

// readGroup reads the SPACE_MAP page of group g of file k into codes and
// checks that no page beyond the end of the file is allocated.
func (c *checker) readGroup(k pagefile.FileKind, g uint64, codes []pagefile.SpaceCode) error {
	n := c.pages[k]
	first := g * pagefile.SpaceMapGroupPages
	last := min(first+pagefile.SpaceMapGroupPages, n)
	mp := pagefile.SpaceMapPageOf(g)
	if !c.usable(k, mp) {
		for pg := first; pg < last; pg++ {
			codes[pg] = codeUnknown
		}
		return nil
	}
	if c.types[k][mp] != pagefile.PageTypeSpaceMap && c.types[k][mp] != pagefile.PageTypeNone {
		c.addPage(KindSpaceMap, k, mp, 12, "space-map position holds page type %d", c.types[k][mp])
		for pg := first; pg < last; pg++ {
			codes[pg] = codeUnknown
		}
		return nil
	}
	if err := c.readPage(k, mp, &c.scratch); err != nil {
		return err
	}
	for i := range uint32(pagefile.SpaceMapGroupPages) {
		pg := first + uint64(i)
		w, shift, _ := pagefile.SpaceMapField(i)
		code := pagefile.SpaceCodeAt(binary.LittleEndian.Uint64(c.scratch[8*w:]), shift)
		if pg < last {
			codes[pg] = code
			continue
		}
		if code != pagefile.SpaceFree {
			c.addPage(KindSpaceMap, k, mp, int64(8*w), "page %d beyond the end of the file (%d pages) has code %d", pg, n, code)
		}
	}
	return nil
}

// codeReason returns why space-map code code contradicts page type t in file
// k, or "".
func codeReason(k pagefile.FileKind, code pagefile.SpaceCode, t pagefile.PageType) string {
	if code == pagefile.SpaceFree {
		return ""
	}
	if t == pagefile.PageTypeNone {
		return fmt.Sprintf("code %d on a page that was never written", code)
	}
	ok := false
	switch k {
	case pagefile.FileKindProps:
		ok = (code == pagefile.SpaceAllocated && (t == pagefile.PageTypeDynamic || t == pagefile.PageTypeOverflow)) ||
			(code == pagefile.SpaceOpen && t == pagefile.PageTypeDynamic) ||
			(code == pagefile.SpaceRetired && t == pagefile.PageTypeOverflow)
	case pagefile.FileKindDense, pagefile.FileKindIndex:
		ok = (code == pagefile.SpaceAllocated || code == pagefile.SpaceRetired) &&
			(t == pagefile.PageTypeBTreeLeaf || t == pagefile.PageTypeBTreeInternal)
	case pagefile.FileKindUndo:
		ok = code == pagefile.SpaceAllocated && t == pagefile.PageTypeUndo
	}
	if ok {
		return ""
	}
	return fmt.Sprintf("code %d not allowed on a page of type %d in %s", code, t, k)
}

// code returns the space-map code of page pg of file k.
func (c *checker) code(k pagefile.FileKind, pg uint64) pagefile.SpaceCode {
	sp := c.s2.space[k]
	if pg >= uint64(len(sp)) {
		return pagefile.SpaceFree
	}
	return sp[pg]
}

// claim records that structure owner reached page pg of file k; a page
// reached twice is a finding and claim returns false.
func (c *checker) claim(k pagefile.FileKind, pg uint64, owner string) bool {
	if prev, dup := c.s2.reached[k][pg]; dup {
		c.addPage(KindPageShared, k, pg, -1, "page reached by %s and by %s", prev, owner)
		return false
	}
	c.s2.reached[k][pg] = owner
	return true
}

// checkReachedCode checks that a page a structure reached is allocated.
func (c *checker) checkReachedCode(k pagefile.FileKind, pg uint64, owner string, retiredOK bool) {
	if !k.HasSpaceMap() {
		return
	}
	switch code := c.code(k, pg); code {
	case pagefile.SpaceAllocated, codeUnknown:
	case pagefile.SpaceRetired:
		if !retiredOK {
			c.addPage(KindSpaceMap, k, pg, -1, "page reached by %s is RETIRED", owner)
		}
	default:
		c.addPage(KindSpaceMap, k, pg, -1, "page reached by %s has space-map code %d, want ALLOCATED", owner, code)
	}
}

// Dynamic page layout (§10.1).
const (
	dynBitmapOff  = 32
	dynUnitsOff   = 64
	dynUnits      = record.DynUnitsPerPage
	dynRetiredBit = 255
)

// checkDynamicPages parses the bitmap and runs of every dynamic page of
// props.bin and records the runs (§10.1, §10.2).
func (c *checker) checkDynamicPages() error {
	const k = pagefile.FileKindProps
	for pg := range c.pages[k] {
		if err := c.tick(); err != nil {
			return err
		}
		if c.typeOf(k, pg) != pagefile.PageTypeDynamic {
			continue
		}
		if err := c.readPage(k, pg, &c.scratch); err != nil {
			return err
		}
		c.parseDynamicPage(pg, &c.scratch)
	}
	return nil
}

// parseDynamicPage checks one dynamic page and records its runs.
func (c *checker) parseDynamicPage(pg uint64, p *page) {
	const k = pagefile.FileKindProps
	used := func(u int) bool { return p[dynBitmapOff+u/8]&(1<<(u%8)) != 0 }
	items := int(binary.LittleEndian.Uint16(p[28:]))
	if used(dynRetiredBit) {
		if !allZero(p[dynBitmapOff:dynBitmapOff+31]) || p[dynBitmapOff+31] != 0x80 || items != 0 {
			c.addPage(KindDynamic, k, pg, dynBitmapOff, "RETIRED page has used units or runs")
		}
		if code := c.code(k, pg); code != pagefile.SpaceFree && code != codeUnknown {
			c.addPage(KindSpaceMap, k, pg, -1, "RETIRED dynamic page has code %d, want FREE", code)
		}
		return
	}
	runs, usedUnits := 0, 0
	for u := 0; u < dynUnits; {
		if !used(u) {
			u++
			continue
		}
		off := dynUnitsOff + u*record.DynUnitBytes
		le := binary.LittleEndian
		owner := le.Uint64(p[off:])
		n := int(le.Uint16(p[off+8:]))
		pb := int(le.Uint16(p[off+10:]))
		kind := record.OwnerKind(p[off+12])
		reason := ""
		switch {
		case !allZero(p[off+13 : off+16]):
			reason = "reserved header bytes not zero"
		case n < 1 || n > dynUnits-u:
			reason = fmt.Sprintf("unit count %d at unit %d", n, u)
		case pb < 1 || pb > n*record.DynUnitBytes-record.DynRunHeaderBytes:
			reason = fmt.Sprintf("payload of %d bytes in %d units", pb, n)
		case kind < record.OwnerNode || kind > record.OwnerChain:
			reason = fmt.Sprintf("owner kind %d", kind)
		case !allZero(p[off+record.DynRunHeaderBytes+pb : off+n*record.DynUnitBytes]):
			reason = "run padding not zero"
		}
		if reason == "" {
			for v := u; v < u+n; v++ {
				if !used(v) {
					reason = fmt.Sprintf("unit %d of the run is not marked used", v)
					break
				}
			}
		}
		if reason != "" {
			c.addPage(KindDynamic, k, pg, int64(off), "run at unit %d: %s", u, reason)
			return
		}
		ref, _ := record.MakePagePtr(pg, uint16(off))
		c.s2.runs[ref] = runInfo{owner: owner, kind: kind, units: n, payload: pb, page: pg, off: off}
		runs++
		usedUnits += n
		u += n
	}
	if runs != items {
		c.addPage(KindDynamic, k, pg, 28, "itemCount %d, page holds %d runs", items, runs)
	}
	if code := c.code(k, pg); code != codeUnknown {
		if want := record.SpaceClass(dynUnits - usedUnits); code != want && (runs != 0 || code != pagefile.SpaceFree) {
			c.addPage(KindSpaceMap, k, pg, -1, "dynamic page with %d free units has code %d, want %d", dynUnits-usedUnits, code, want)
		}
	}
}

// readRun returns a copy of the payload of the run ref, checking that it
// exists, belongs to owner with kind kind and holds want bytes (want < 0:
// any length).
func (c *checker) readRun(ref record.PagePtr, owner uint64, kind record.OwnerKind, want int) ([]byte, string) {
	r, ok := c.s2.runs[ref]
	switch {
	case !ok:
		return nil, fmt.Sprintf("dynRef %d:%d names no run", ref.Page(), ref.Offset())
	case r.owner != owner || r.kind != kind:
		return nil, fmt.Sprintf("run %d:%d belongs to owner %d kind %d, want %d kind %d", ref.Page(), ref.Offset(), r.owner, r.kind, owner, kind)
	case want >= 0 && r.payload != want:
		return nil, fmt.Sprintf("run %d:%d holds %d bytes, want %d", ref.Page(), ref.Offset(), r.payload, want)
	}
	var p page
	if err := c.readPage(pagefile.FileKindProps, r.page, &p); err != nil {
		return nil, err.Error()
	}
	start := r.off + record.DynRunHeaderBytes
	return bytes.Clone(p[start : start+r.payload]), ""
}

// checkTrees walks the root directory's trees and the dense forest (§11,
// §12.1, §12.10).
func (c *checker) checkTrees() error {
	s := c.s2
	s.dir = c.readDirectory()
	userHW := uint64(btree.FirstUserTree)
	if s.metaOK[pagefile.FileKindIndex] {
		userHW = max(userHW, s.meta[pagefile.FileKindIndex].Slots[pagefile.MetaSlotUserTreeHighWater])
	}
	for id := uint32(1); id < btree.MaxTrees; id++ {
		e, ok := s.dir[id]
		if !ok {
			continue
		}
		if err := c.tick(); err != nil {
			return err
		}
		if id >= btree.FirstUserTree && userHW < btree.MaxTrees && uint64(id) >= userHW {
			c.addPage(KindMeta, pagefile.FileKindIndex, e.page, int64(e.off), "tree %d in use at or above the user tree high-water %d", id, userHW)
		}
		spec := treeSpec{k: pagefile.FileKindIndex, owner: uint64(id), desc: e.desc, name: fmt.Sprintf("tree %d", id), retiredOK: e.flags&treeReleasing != 0}
		s.trees[id] = c.walkTree(spec, e.root)
	}
	if err := c.checkAnchors(); err != nil {
		return err
	}
	if !s.metaOK[pagefile.FileKindDense] {
		return nil
	}
	root := s.meta[pagefile.FileKindDense].Slots[pagefile.MetaSlotDenseRootLayer]
	if root >= c.pages[pagefile.FileKindDense] {
		c.addPage(KindMeta, pagefile.FileKindDense, pagefile.MetaPageNo, 64, "root-layer root page %d outside the file (%d pages)", root, c.pages[pagefile.FileKindDense])
		return nil
	}
	s.layer = c.walkTree(treeSpec{k: pagefile.FileKindDense, owner: btree.RootLayerOwner, desc: btree.RootLayerDescriptor(), name: "dense root layer"}, root)
	sub := btree.DenseDescriptor(c.hdr.Weight.Copy)
	for _, e := range s.layer {
		if err := c.tick(); err != nil {
			return err
		}
		node := binary.LittleEndian.Uint64(e.key)
		sroot := binary.LittleEndian.Uint64(e.val)
		if sroot == 0 || sroot >= c.pages[pagefile.FileKindDense] {
			c.addPage(KindBTree, pagefile.FileKindDense, e.page, int64(e.off), "root-layer entry of node %d names sub-tree root %d", node, sroot)
			continue
		}
		s.dense[node] = c.walkTree(treeSpec{k: pagefile.FileKindDense, owner: node, desc: sub, name: fmt.Sprintf("dense sub-tree of node %d", node)}, sroot)
	}
	return nil
}

// checkUnreached reports allocated pages of dense.bin, index.bin and undo.bin
// that no structure reached (§6, §11.5, §13).
func (c *checker) checkUnreached() error {
	for _, k := range []pagefile.FileKind{pagefile.FileKindDense, pagefile.FileKindIndex, pagefile.FileKindUndo} {
		for pg := range c.pages[k] {
			if err := c.tick(); err != nil {
				return err
			}
			if pagefile.IsReservedPage(k, pg) || c.code(k, pg) != pagefile.SpaceAllocated || !c.usable(k, pg) {
				continue
			}
			if _, ok := c.s2.reached[k][pg]; !ok {
				c.addPage(KindPageLeak, k, pg, -1, "ALLOCATED page of type %d reachable from no structure", c.types[k][pg])
			}
		}
	}
	return nil
}

// checkNodes checks every node record page and in-use slot (§7.1, §8) and
// records the slots.
func (c *checker) checkNodes() error {
	const k = pagefile.FileKindNodes
	s := c.s2
	hw, hwOK := s.meta[k].Slots[pagefile.MetaSlotIDHighWater], s.metaOK[k]
	var p page
	for pg := uint64(record.NodeFirstPage); pg < c.pages[k]; pg++ {
		if err := c.tick(); err != nil {
			return err
		}
		t := c.typeOf(k, pg)
		if t == pagefile.PageTypeNone {
			continue
		}
		if t != pagefile.PageTypeNodeRecords {
			c.addPage(KindRecord, k, pg, 12, "page type %d in nodes.bin", t)
			continue
		}
		first := (pg - record.NodeFirstPage) * record.NodeSlotsPerPage
		if hwOK && first >= hw {
			c.addPage(KindMeta, k, pg, -1, "record page above the id high-water %d is written", hw)
		}
		if err := c.readPage(k, pg, &p); err != nil {
			return err
		}
		tail := pagefile.PageHeaderBytes + record.NodeSlotsPerPage*record.NodeSlotBytes
		if !allZero(p[tail:]) {
			c.addPage(KindRecord, k, pg, int64(tail), "bytes after the last slot not zero")
		}
		for i := range record.NodeSlotsPerPage {
			c.checkNodeSlot(&p, pg, i, first+uint64(i), hw, hwOK)
		}
	}
	return nil
}

// checkNodeSlot checks slot i of node page pg, holding node id.
func (c *checker) checkNodeSlot(p *page, pg uint64, i int, id, hw uint64, hwOK bool) {
	const k = pagefile.FileKindNodes
	off := record.NodeSlotOffset(i)
	var w [record.NodeSlotWords]uint64
	for j := range w {
		w[j] = binary.LittleEndian.Uint64(p[off+8*j:])
	}
	slot, err := record.DecodeNodeSlot(&w)
	if err != nil {
		c.addPage(KindRecord, k, pg, int64(off), "node %d: %v", id, err)
		return
	}
	if !slot.Header.InUse() {
		if id == 0 && slot.Header.Epoch != 0 {
			c.addPage(KindRecord, k, pg, int64(off), "reserved node id 0 has epoch %d", slot.Header.Epoch)
		}
		return
	}
	switch {
	case id == 0:
		c.addPage(KindRecord, k, pg, int64(off), "reserved node id 0 is in use")
		return
	case hwOK && id >= hw:
		c.addPage(KindMeta, k, pg, int64(off), "node %d in use at or above the id high-water %d", id, hw)
	}
	if err := slot.Header.Validate(); err != nil {
		c.addPage(KindRecord, k, pg, int64(off), "node %d header: %v", id, err)
		return
	}
	c.rep.Stats.Nodes++
	rec := nodeRec{id: id, page: pg, off: off, slot: slot}
	if slot.Header.Has(record.FlagHasDyn) {
		body, reason := c.readRun(slot.DynRef, id, record.OwnerNode, int(slot.Desc.BodyBytes))
		if reason != "" {
			c.addPage(KindDynamic, k, pg, int64(off), "node %d body: %s", id, reason)
		}
		rec.body = body
	} else {
		start := off + record.RecordHeaderBytes + 8
		rec.body = bytes.Clone(p[start : start+int(slot.Desc.BodyBytes)])
	}
	if rec.body != nil && c.s2.entryBytes != 0 {
		if _, err := record.ParseNodeBody(slot.Desc, rec.body, c.s2.entryBytes, id); err != nil {
			c.addPage(KindRecord, k, pg, int64(off), "node %d body: %v", id, err)
		} else {
			rec.bodyOK = true
		}
	}
	c.s2.nodeIdx[id] = len(c.s2.nodes)
	c.s2.nodes = append(c.s2.nodes, rec)
}

// checkRels checks every relationship record page and in-use slot (§7.1,
// §9) and records the slots.
func (c *checker) checkRels() error {
	const k = pagefile.FileKindRels
	s := c.s2
	hw, hwOK := s.meta[k].Slots[pagefile.MetaSlotIDHighWater], s.metaOK[k]
	var p page
	for pg := uint64(record.RelFirstPage); pg < c.pages[k]; pg++ {
		if err := c.tick(); err != nil {
			return err
		}
		t := c.typeOf(k, pg)
		if t == pagefile.PageTypeNone {
			continue
		}
		if t != pagefile.PageTypeRelRecords {
			c.addPage(KindRecord, k, pg, 12, "page type %d in rels.bin", t)
			continue
		}
		first := (pg - record.RelFirstPage) * record.RelSlotsPerPage
		if hwOK && first >= hw {
			c.addPage(KindMeta, k, pg, -1, "record page above the id high-water %d is written", hw)
		}
		if err := c.readPage(k, pg, &p); err != nil {
			return err
		}
		tail := pagefile.PageHeaderBytes + record.RelSlotsPerPage*record.RelSlotBytes
		if !allZero(p[tail:]) {
			c.addPage(KindRecord, k, pg, int64(tail), "bytes after the last slot not zero")
		}
		for i := range record.RelSlotsPerPage {
			c.checkRelSlot(&p, pg, i, first+uint64(i), hw, hwOK)
		}
	}
	return nil
}

// checkRelSlot checks slot i of relationship page pg, holding relationship
// id.
func (c *checker) checkRelSlot(p *page, pg uint64, i int, id, hw uint64, hwOK bool) {
	const k = pagefile.FileKindRels
	off := record.RelSlotOffset(i)
	b := p[off : off+record.RelSlotBytes]
	inUse := record.Flags(b[20])&record.FlagInUse != 0
	if !inUse {
		if !allZero(b[:21]) || !allZero(b[record.RecordHeaderBytes:]) {
			c.addPage(KindRecord, k, pg, int64(off), "free relationship slot %d is not zero except its epoch", id)
		}
		if id == 0 && !allZero(b) {
			c.addPage(KindRecord, k, pg, int64(off), "reserved relationship id 0 slot not zero")
		}
		return
	}
	switch {
	case id == 0:
		c.addPage(KindRecord, k, pg, int64(off), "reserved relationship id 0 is in use")
		return
	case hwOK && id >= hw:
		c.addPage(KindMeta, k, pg, int64(off), "relationship %d in use at or above the id high-water %d", id, hw)
	case !c.hdrOK:
		return
	}
	var w [record.RelSlotWords]uint64
	for j := range w {
		w[j] = binary.LittleEndian.Uint64(b[8*j:])
	}
	slot, err := record.DecodeRelSlot(&w, c.hdr.Weight)
	if err == nil {
		err = slot.Header.Validate()
	}
	if err != nil {
		c.addPage(KindRecord, k, pg, int64(off), "relationship %d: %v", id, err)
		return
	}
	c.rep.Stats.Rels++
	rec := relRec{id: id, page: pg, off: off, slot: slot, bodyOK: true}
	if slot.Header.Has(record.FlagHasDyn) {
		body, reason := c.readRun(slot.DynRef, id, record.OwnerRel, -1)
		if reason != "" {
			c.addPage(KindDynamic, k, pg, int64(off), "relationship %d body: %s", id, reason)
			rec.bodyOK = false
		}
		rec.body = body
	}
	c.s2.relIdx[id] = len(c.s2.rels)
	c.s2.rels = append(c.s2.rels, rec)
}
