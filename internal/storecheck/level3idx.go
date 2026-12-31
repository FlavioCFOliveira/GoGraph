package storecheck

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// maxPerEntity bounds the adjacency findings reported for one node.
const maxPerEntity = 4

// checkAdjacency compares every live node's inline and dense adjacency with
// the live relationships incident to it, and the dense DEGREE counters with
// the dense entries (§8.5, §8.6, §12.7, §12.10).
func (c *checker) checkAdjacency() error {
	x := c.s3
	want := map[uint64]map[adjKey]uint64{}
	put := func(node uint64, k adjKey, w uint64) {
		m := want[node]
		if m == nil {
			m = map[adjKey]uint64{}
			want[node] = m
		}
		m[k] = w
	}
	copyW := c.hdr.Weight.Copy
	for id, r := range x.rels {
		w := uint64(0)
		if copyW {
			w = record.CopiedWeight(r.weight)
		}
		s := &r.slot
		if s.Src == s.Dst {
			put(s.Src, adjKey{t: s.Type, dir: record.DirLoop, nbr: s.Src, rel: id}, w)
			continue
		}
		put(s.Src, adjKey{t: s.Type, dir: record.DirOut, nbr: s.Dst, rel: id}, w)
		put(s.Dst, adjKey{t: s.Type, dir: record.DirIn, nbr: s.Src, rel: id}, w)
	}
	for id, n := range x.nodes {
		if err := c.tick(); err != nil {
			return err
		}
		c.compareAdjacency(id, n, want[id])
	}
	for node, ents := range x.denseLive {
		if _, live := x.nodes[node]; live {
			continue
		}
		for i := range ents {
			k := ents[i].Key
			c.add(KindAdjacency, fileName(pagefile.FileKindDense), NoPage, -1, "live dense entry (type %d dir %d nbr %d rel %d) of node %d, which is not live", k.Type, k.Dir, k.Nbr, k.RelID, node)
		}
	}
	return c.checkDegrees()
}

// compareAdjacency compares node id's adjacency with want.
func (c *checker) compareAdjacency(id uint64, n *nodeView, want map[adjKey]uint64) {
	r := n.rec
	have := map[adjKey]uint64{}
	reported := 0
	report := func(format string, args ...any) {
		if reported < maxPerEntity {
			c.addPage(KindAdjacency, pagefile.FileKindNodes, r.page, int64(r.off), "node %d: "+format, append([]any{id}, args...)...)
		}
		reported++
	}
	adj := n.body.Adjacency()
	for g := range adj.Groups() {
		t := g.Type()
		tok, ok := c.s3.tokens[record.TokenRelType][t]
		if !ok {
			report("inline group of type %d, which is not a token", t)
		}
		if cnt := g.Header().Count(); ok && cnt > int(tok.threshold) {
			report("inline group of type %d holds %d entries, above the dense threshold %d", t, cnt, tok.threshold)
		}
		if n.body.IsDenseType(t) {
			report("inline group of type %d, which the node holds dense", t)
		}
		for _, d := range []record.Dir{record.DirOut, record.DirLoop, record.DirIn} {
			for i := range g.Len(d) {
				e := g.Entry(d, i)
				have[adjKey{t: t, dir: d, nbr: e.Nbr, rel: e.RelID}] = e.Weight
			}
		}
	}
	// HAS_DENSE without a sub-tree is no defect in itself: purge drops an empty
	// sub-tree and the flag stays. A sub-tree that live relationships need is
	// missed below, by each of them.
	ents := c.s3.denseLive[id]
	for i := range ents {
		k := ents[i].Key
		if !n.body.IsDenseType(k.Type) {
			report("dense entry of type %d, which the node does not hold dense", k.Type)
		}
		ak := adjKey{t: k.Type, dir: k.Dir, nbr: k.Nbr, rel: k.RelID}
		if _, dup := have[ak]; dup {
			report("relationship %d listed inline and dense", k.RelID)
		}
		have[ak] = ents[i].Weight
	}
	for k, w := range want {
		hw, ok := have[k]
		switch {
		case !ok:
			report("adjacency misses relationship %d (type %d dir %d nbr %d)", k.rel, k.t, k.dir, k.nbr)
		case hw != w:
			report("adjacency weight copy %#x of relationship %d, relationship holds %#x", hw, k.rel, w)
		}
	}
	for k := range have {
		if _, ok := want[k]; !ok {
			report("adjacency lists relationship %d (type %d dir %d nbr %d), which is not a live relationship of the node", k.rel, k.t, k.dir, k.nbr)
		}
	}
}

// countValue is one COUNTS entry.
type countValue struct {
	count, ts uint64
	e         *entry
}

// counts decodes the COUNTS tree (§12.7).
func (c *checker) counts() map[count.Key]countValue {
	out := map[count.Key]countValue{}
	for i := range c.tree(btree.TreeCounts) {
		e := &c.s2.trees[btree.TreeCounts][i]
		var kb [count.KeyBytes]byte
		copy(kb[:], e.key)
		k := count.KeyFromBytes(kb)
		if !k.Valid() || len(e.val) != 16 {
			c.addEntry(KindCount, e, "COUNTS key %x invalid or value of %d bytes", e.key, len(e.val))
			continue
		}
		v := countValue{count: binary.LittleEndian.Uint64(e.val), ts: binary.LittleEndian.Uint64(e.val[8:]), e: e}
		if int64(v.count) < 0 { //nolint:gosec // G115: the sign of the folded count is the check
			c.addEntry(KindCount, e, "counter %v holds the negative count %d", k, int64(v.count)) //nolint:gosec // G115: diagnostic
		}
		if c.log.ckpt && v.ts > c.log.maxCommitTS {
			c.addEntry(KindCount, e, "counter %v lastChangeTS %d above the largest commit timestamp %d", k, v.ts, c.log.maxCommitTS)
		}
		out[k] = v
	}
	return out
}

// checkDegrees compares each dense DEGREE counter with the live dense
// entries it counts (§12.7: one counter per node, type and segment).
func (c *checker) checkDegrees() error {
	got := map[count.Key]uint64{}
	for node, ents := range c.s3.denseLive {
		for i := range ents {
			k := ents[i].Key
			got[count.DegreeKey(node, k.Type, count.KeyDir(k.Dir))]++
		}
	}
	stored := c.counts()
	for k, v := range stored {
		if k.Kind() != count.CounterDegree {
			continue
		}
		if g := got[k]; g != v.count {
			c.addEntry(KindDegree, v.e, "DEGREE(node %d, type %d, dir %d) = %d, dense entries hold %d", k[1], k.Type(), k.Dir(), v.count, g)
		}
	}
	for k, g := range got {
		if _, ok := stored[k]; !ok && g != 0 {
			c.add(KindDegree, fileName(pagefile.FileKindIndex), NoPage, -1, "DEGREE(node %d, type %d, dir %d) missing, dense entries hold %d", k[1], k.Type(), k.Dir(), g)
		}
	}
	return nil
}

// checkCounts compares the count store with a recount of the live graph
// (§12.7): nodes, nodes by label, WIDE(label), E(type), D(label, type, dir) and
// T(labelA, type, labelB), the last three also under the any-type wildcard.
func (c *checker) checkCounts() error {
	x := c.s3
	want := map[count.Key]uint64{}
	for _, n := range x.nodes {
		for k := range count.NodeKeys(n.labels) {
			want[k]++
		}
	}
	for _, r := range x.rels {
		if err := c.tick(); err != nil {
			return err
		}
		var src, dst []uint32
		if n, ok := x.nodes[r.slot.Src]; ok {
			src = n.labels
		}
		if n, ok := x.nodes[r.slot.Dst]; ok {
			dst = n.labels
		}
		for k := range count.RelKeys(src, r.slot.Type, dst, true) {
			want[k]++
		}
	}
	stored := c.counts()
	for k, v := range stored {
		if k.Kind() == count.CounterDegree {
			continue
		}
		if w := want[k]; w != v.count {
			c.addEntry(KindCount, v.e, "counter %v = %d, recount %d", k, v.count, w)
		}
	}
	for k, w := range want {
		if _, ok := stored[k]; !ok && w != 0 {
			c.add(KindCount, fileName(pagefile.FileKindIndex), NoPage, -1, "counter %v missing, recount %d", k, w)
		}
	}
	return nil
}

// checkUserKeys checks KEY_BY_ID against ID_BY_KEY in both directions, and that no
// stored key is the derived key of a live node without one (§12.4).
func (c *checker) checkUserKeys() error {
	x := c.s3
	keys := map[uint64][]byte{}
	keyEntry := map[uint64]*entry{}
	for i := range c.tree(btree.TreeKeyByID) {
		e := &c.s2.trees[btree.TreeKeyByID][i]
		if len(e.key) != 8 {
			c.addEntry(KindUserKey, e, "KEY_BY_ID key of %d bytes", len(e.key))
			continue
		}
		id := binary.BigEndian.Uint64(e.key)
		enc, cursor, reason := c.decodeKeyByID(id, e)
		if reason != "" {
			c.addEntry(KindUserKey, e, "KEY_BY_ID of node %d: %s", id, reason)
			continue
		}
		if cursor {
			continue
		}
		if _, ok := c.s2.nodeIdx[id]; !ok {
			c.addEntry(KindUserKey, e, "KEY_BY_ID names node %d, whose slot is free", id)
			continue
		}
		keys[id], keyEntry[id] = enc, e
	}
	idByKey := map[string]uint64{}
	for i := range c.tree(btree.TreeIDByKey) {
		if err := c.tick(); err != nil {
			return err
		}
		e := &c.s2.trees[btree.TreeIDByKey][i]
		if len(e.val) != record.UserKeyValueBytes || e.flags&^btree.FlagOversize != 0 {
			c.addEntry(KindUserKey, e, "ID_BY_KEY value of %d bytes, flags %d", len(e.val), e.flags)
			continue
		}
		h := headerOf(e.val)
		node := binary.LittleEndian.Uint64(e.val[record.RecordHeaderBytes:])
		if err := h.Validate(); err != nil {
			c.addEntry(KindUserKey, e, "ID_BY_KEY header: %v", err)
			continue
		}
		h, absent, reason := c.resolveHeader(h, undo.TargetUserKey, 0)
		if reason != "" {
			c.addEntry(KindMVCC, e, "ID_BY_KEY entry of node %d: %s", node, reason)
			continue
		}
		if absent || h.Has(record.FlagDeleted) {
			continue
		}
		idByKey[string(e.key)] = node
		if _, live := x.nodes[node]; !live {
			c.addEntry(KindUserKey, e, "live ID_BY_KEY entry maps to node %d, which is not live", node)
			continue
		}
		enc, ok := keys[node]
		if !ok {
			c.addEntry(KindUserKey, e, "live ID_BY_KEY entry maps to node %d, which has no KEY_BY_ID entry", node)
			continue
		}
		if want, flags := record.AppendUserKeyTreeKey(nil, enc, node); !bytes.Equal(want, e.key) || flags != e.flags {
			c.addEntry(KindUserKey, e, "ID_BY_KEY entry %x maps to node %d, whose key is %x", e.key, node, enc)
		}
	}
	for id, enc := range keys {
		if _, live := x.nodes[id]; !live {
			continue
		}
		key, _ := record.AppendUserKeyTreeKey(nil, enc, id)
		if got, ok := idByKey[string(key)]; !ok || got != id {
			c.addEntry(KindUserKey, keyEntry[id], "key %x of live node %d maps back to node %d (found %v)", enc, id, got, ok)
		}
		if d, ok := derivedText(enc); ok && d.Store == c.hdr.StoreID {
			_, stored := keys[d.ID]
			if n, live := x.nodes[d.ID]; live && !stored && n.rec.slot.Header.Epoch == d.Epoch {
				c.addEntry(KindUserKey, keyEntry[id], "key %x of node %d is the derived key of node %d", enc, id, d.ID)
			}
		}
	}
	return nil
}

// derivedText returns what the stored key enc says when its text, which the string codec writes after
// a length of 4 bytes, has the form of a derived key.
func derivedText(enc []byte) (synthkey.Derived, bool) {
	if len(enc) != 4+synthkey.DerivedLen {
		return synthkey.Derived{}, false
	}
	return synthkey.ParseDerived(string(enc[4:]))
}

// decodeKeyByID decodes a KEY_BY_ID value (§12.4): the key inline, a chain
// reference, or a purge cursor.
func (c *checker) decodeKeyByID(id uint64, e *entry) (enc []byte, cursor bool, reason string) {
	switch {
	case e.flags == 0:
		if len(e.val) == 0 || len(e.val) > record.KeyByIDInlineMaxBytes {
			return nil, false, fmt.Sprintf("inline key of %d bytes", len(e.val))
		}
		return e.val, false, ""
	case e.flags == btree.FlagValueChain && len(e.val) == 24:
		return nil, true, ""
	case e.flags == btree.FlagValueChain && len(e.val) == record.ChainRefBytes:
		ref, err := record.DecodeChainRef(e.val)
		if err != nil || ref.Total <= record.KeyByIDInlineMaxBytes {
			return nil, false, fmt.Sprintf("chain reference %x malformed", e.val)
		}
		b, err := chainReader{c: c, claim: true}.ReadChain(c.ctx, ref, record.UserKeyChainOwner(id), nil)
		if err != nil {
			return nil, false, fmt.Sprintf("key chain: %v", err)
		}
		return b, false, ""
	}
	return nil, false, fmt.Sprintf("value of %d bytes with flags %d", len(e.val), e.flags)
}

// tokenBits decodes a FIXED token-index or free-id tree into bit sets keyed
// by (word key, bit word).
type bitEntry struct {
	w0, w1 uint64
	bits   uint64
	e      *entry
}

// bitTree decodes the bitset entries of tree id.
func (c *checker) bitTree(id uint32) []bitEntry {
	out := make([]bitEntry, 0, len(c.tree(id)))
	for i := range c.tree(id) {
		e := &c.s2.trees[id][i]
		be := bitEntry{e: e, bits: binary.LittleEndian.Uint64(e.val)}
		be.w0 = binary.LittleEndian.Uint64(e.key)
		if len(e.key) >= 16 {
			be.w1 = binary.LittleEndian.Uint64(e.key[8:])
		}
		out = append(out, be)
	}
	return out
}

// checkTokenIndexes checks LABEL_INDEX and RELTYPE_INDEX in both directions
// (§12.5): every live entity's bit is set, and every set bit is justified by
// a version of its entity, or stale.
func (c *checker) checkTokenIndexes() error {
	x := c.s3
	for _, tree := range []uint32{btree.TreeLabelIndex, btree.TreeRelTypeIndex} {
		set := map[[2]uint64]bool{} // (token, id)
		for _, be := range c.bitTree(tree) {
			if err := c.tick(); err != nil {
				return err
			}
			if uint32(be.w0) != 0 { //nolint:gosec // G115: the stripe is the low word half
				c.addEntry(KindTokenIndex, be.e, "tree %d key stripe %d is not 0", tree, uint32(be.w0)) //nolint:gosec // G115: diagnostic
				continue
			}
			tok := be.w0 >> 32
			for b := range 64 {
				if be.bits&(1<<b) == 0 {
					continue
				}
				id := be.w1<<6 | uint64(b)
				set[[2]uint64{tok, id}] = true
				if !c.tokenBitJustified(tree, uint32(tok), id) && !c.recheckPending(tree, tokenRecheck(uint32(tok), id)) {
					k := pagefile.FileKindNodes
					if tree == btree.TreeRelTypeIndex {
						k = pagefile.FileKindRels
					}
					c.addStale(KindTokenIndex, be.e, k, id, "tree %d bit of token %d id %d set, but no version of the entity carries the token", tree, tok, id)
				}
			}
		}
		if tree == btree.TreeLabelIndex {
			for id, n := range x.nodes {
				for _, l := range n.labels {
					if !set[[2]uint64{uint64(l), id}] {
						c.addPage(KindTokenIndex, pagefile.FileKindNodes, n.rec.page, int64(n.rec.off), "label index misses node %d label %d", id, l)
					}
				}
			}
			continue
		}
		for id, r := range x.rels {
			if !set[[2]uint64{uint64(r.slot.Type), id}] {
				c.addPage(KindTokenIndex, pagefile.FileKindRels, r.rec.page, int64(r.rec.off), "relationship-type index misses relationship %d type %d", id, r.slot.Type)
			}
		}
	}
	return nil
}

// tokenBitJustified reports whether some version of the entity id carries
// token tok (§12.5, D9a).
func (c *checker) tokenBitJustified(tree, tok uint32, id uint64) bool {
	if tree == btree.TreeLabelIndex {
		if n, ok := c.s3.nodes[id]; ok && slices.Contains(n.labels, tok) {
			return true
		}
		i, ok := c.s2.nodeIdx[id]
		if !ok {
			return false
		}
		found := false
		c.nodeVersions(&c.s2.nodes[i], func(v nodeVersion, inserted bool) bool {
			if inserted || !v.slot.Header.InUse() {
				return !inserted
			}
			labels, _, _ := c.nodeKeyPart(id, v, record.NoPropKey)
			found = slices.Contains(labels, tok)
			return !found
		})
		return found
	}
	if r, ok := c.s3.rels[id]; ok && r.slot.Type == tok {
		return true
	}
	i, ok := c.s2.relIdx[id]
	if !ok {
		return false
	}
	found := false
	c.relVersions(&c.s2.rels[i], func(v relVersion, inserted bool) bool {
		if inserted || !v.slot.Header.InUse() {
			return !inserted
		}
		found = v.slot.Type == tok
		return !found
	})
	return found
}

// indexed returns the live schema definitions backed by a property-index
// tree and ONLINE (§12.3, §12.6).
func (c *checker) indexed() []*schemaDef {
	var out []*schemaDef
	for _, sd := range c.s3.schema {
		d := &sd.def
		if sd.live && d.State == record.SchemaOnline && d.TreeID != 0 && d.TokenID != 0 && d.PropKeyID != record.NoPropKey {
			out = append(out, sd)
		}
	}
	slices.SortFunc(out, func(a, b *schemaDef) int { return int(a.def.ID) - int(b.def.ID) })
	return out
}

// entityValues calls fn with the value of property key of every live
// entity carrying token tok (nodes or relationships per entity).
func (c *checker) entityValues(entity record.SchemaEntity, tok, key uint32, fn func(id uint64, v lpg.PropertyValue, has bool, pg uint64, off int, k pagefile.FileKind)) {
	if entity == record.SchemaNodes {
		for id, n := range c.s3.nodes {
			if slices.Contains(n.labels, tok) {
				v, has := propOf(n.props, key)
				fn(id, v, has, n.rec.page, n.rec.off, pagefile.FileKindNodes)
			}
		}
		return
	}
	for id, r := range c.s3.rels {
		if r.slot.Type == tok {
			v, has := propOf(r.props, key)
			fn(id, v, has, r.rec.page, r.rec.off, pagefile.FileKindRels)
		}
	}
}

// propOf returns the value of property key.
func propOf(props []record.Prop, key uint32) (lpg.PropertyValue, bool) {
	for _, p := range props {
		if p.Key == key {
			return p.Value, true
		}
	}
	return lpg.PropertyValue{}, false
}

// checkPropertyIndexes checks every ONLINE property index and UNIQUE
// backing tree in both directions (§12.6): each live value has its entry,
// and each entry is justified by a version of its entity, or stale.
func (c *checker) checkPropertyIndexes() error {
	for _, sd := range c.indexed() {
		d := &sd.def
		ents := c.tree(d.TreeID)
		have := make(map[string]*entry, len(ents))
		for i := range ents {
			have[string(ents[i].key)] = &ents[i]
		}
		want := map[string]btree.EntryFlags{}
		c.entityValues(d.Entity, d.TokenID, d.PropKeyID, func(id uint64, v lpg.PropertyValue, has bool, pg uint64, off int, k pagefile.FileKind) {
			if !has {
				return
			}
			key, flags, err := index.AppendEntryKey(nil, v, id)
			if err != nil {
				return // a value kind the index does not hold
			}
			want[string(key)] = flags
			if _, ok := have[string(key)]; !ok {
				c.addPage(KindPropertyIndex, k, pg, int64(off), "index %q (tree %d) misses the entry of entity %d", d.Name, d.TreeID, id)
			}
		})
		justified, err := c.justifiedEntries(d, ents, want)
		if err != nil {
			return err
		}
		for i := range ents {
			if err := c.tick(); err != nil {
				return err
			}
			e := &ents[i]
			if flags, ok := want[string(e.key)]; ok {
				if flags != e.flags || len(e.val) != 0 {
					c.addEntry(KindPropertyIndex, e, "index %q entry flags %d value of %d bytes, want flags %d and no value", d.Name, e.flags, len(e.val), flags)
				}
				continue
			}
			if len(e.key) < minEntryKey {
				c.addEntry(KindPropertyIndex, e, "index %q entry key of %d bytes", d.Name, len(e.key))
				continue
			}
			if id := entryID(e.key); !justified[i] && !c.recheckPending(d.TreeID, string(e.key)) {
				if len(e.val) != 0 || e.flags != 0 && (e.flags != btree.FlagOversize || len(e.key) != oversizeKeyBytes) {
					c.addEntry(KindPropertyIndex, e, "index %q entry of entity %d is malformed: flags %d, a key of %d bytes and a value of %d", d.Name, id, e.flags, len(e.key), len(e.val))
					continue
				}
				k := pagefile.FileKindNodes
				if d.Entity != record.SchemaNodes {
					k = pagefile.FileKindRels
				}
				c.addStale(KindPropertyIndex, e, k, id, "index %q entry of entity %d is stale: no version of the entity holds its value", d.Name, id)
			}
		}
	}
	return nil
}

const (
	// entryIDBytes is the entity id at the end of an index entry key (§12.6), and
	// minEntryKey the shortest key: a class byte and the id.
	entryIDBytes = 8
	minEntryKey  = 1 + entryIDBytes
	// oversizeKeyBytes is the length of the key of an oversize entry (§12.6).
	oversizeKeyBytes = index.PrefixBytes + index.HashBytes + entryIDBytes
)

// addStale reports that no version justifies e, an entry for id of data file k:
// [KindStaleEntry], which readers reject, or damage of the given kind when no entity ever had
// the id, so that no transaction can have left the entry.
func (c *checker) addStale(damage Kind, e *entry, k pagefile.FileKind, id uint64, format string, args ...any) {
	if id == 0 || c.s2.metaOK[k] && id >= c.s2.meta[k].Slots[pagefile.MetaSlotIDHighWater] {
		c.addEntry(damage, e, format+", and there never was one with this id", args...)
		return
	}
	c.rep.Stats.StaleEntries++
	c.addEntry(KindStaleEntry, e, format, args...)
}

func entryID(key []byte) uint64 { return binary.BigEndian.Uint64(key[len(key)-entryIDBytes:]) }

// justifiedEntries tells for each of ents, the entries of d's tree, whether a version of its
// entity carries d's token and a value of d's property key with the key of the entry. It
// leaves out those in want, which a live value justifies. The entries of one entity are
// looked up together, so that its versions are walked once (rmp #4064).
func (c *checker) justifiedEntries(d *record.SchemaDef, ents []entry, want map[string]btree.EntryFlags) ([]bool, error) {
	var rest []int
	for i := range ents {
		if _, ok := want[string(ents[i].key)]; !ok && len(ents[i].key) >= minEntryKey {
			rest = append(rest, i)
		}
	}
	slices.SortFunc(rest, func(a, b int) int { return cmp.Compare(entryID(ents[a].key), entryID(ents[b].key)) })
	out := make([]bool, len(ents))
	for len(rest) > 0 {
		id := entryID(ents[rest[0]].key)
		open := map[string][]int{} // the entries no version has justified yet, by value
		n := 0
		for ; n < len(rest) && entryID(ents[rest[n]].key) == id; n++ {
			if err := c.tick(); err != nil {
				return nil, err
			}
			key := ents[rest[n]].key
			part := string(key[:len(key)-entryIDBytes])
			open[part] = append(open[part], rest[n])
		}
		rest = rest[n:]
		c.versionKeyParts(d, id, func(part string) bool {
			for _, i := range open[part] {
				out[i] = true
			}
			delete(open, part)
			return len(open) > 0
		})
	}
	return out, nil
}

// versionKeyParts calls yield with the index key, without the entity id, of every version
// of entity id that carries d's token and a value of d's property key, until yield returns
// false.
func (c *checker) versionKeyParts(d *record.SchemaDef, id uint64, yield func(part string) bool) {
	if d.Entity == record.SchemaNodes {
		i, ok := c.s2.nodeIdx[id]
		if !ok {
			return
		}
		c.nodeVersions(&c.s2.nodes[i], func(v nodeVersion, inserted bool) bool {
			if inserted || !v.slot.Header.InUse() {
				return !inserted
			}
			labels, part, ok := c.nodeKeyPart(id, v, d.PropKeyID)
			return !ok || !slices.Contains(labels, d.TokenID) || yield(part)
		})
		return
	}
	i, ok := c.s2.relIdx[id]
	if !ok {
		return
	}
	c.relVersions(&c.s2.rels[i], func(v relVersion, inserted bool) bool {
		if inserted || !v.slot.Header.InUse() {
			return !inserted
		}
		part, ok := c.relKeyPart(id, &v, d.PropKeyID)
		return !ok || v.slot.Type != d.TokenID || yield(part)
	})
}

// checkConstraints checks every ONLINE constraint against the live data:
// UNIQUE values are distinct under openCypher equality, NOT NULL properties
// are present, PROPERTY TYPE values conform.
func (c *checker) checkConstraints() error {
	ids := make([]uint32, 0, len(c.s3.schema))
	for id := range c.s3.schema {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, sid := range ids {
		sd := c.s3.schema[sid]
		d := &sd.def
		if !sd.live || d.Kind != record.SchemaConstraint || d.State != record.SchemaOnline || d.PropKeyID == record.NoPropKey {
			continue
		}
		kind := index.ConstraintKind(d.SubKind)
		var typ proptype.Type
		if kind == index.ConstraintPropertyType {
			t, err := proptype.Parse(d.TypeText)
			if err != nil {
				c.addPage(KindSchema, pagefile.FileKindIndex, sd.page, int64(sd.off), "constraint %q type %q: %v", d.Name, d.TypeText, err)
				continue
			}
			typ = t
		}
		seen := map[string]holder{}
		c.entityValues(d.Entity, d.TokenID, d.PropKeyID, func(id uint64, v lpg.PropertyValue, has bool, pg uint64, off int, k pagefile.FileKind) {
			switch kind {
			case index.ConstraintNotNull:
				if !has {
					c.addPage(KindConstraint, k, pg, int64(off), "constraint %q: entity %d lacks the required property", d.Name, id)
				}
			case index.ConstraintPropertyType:
				if has && !typ.Accepts(v) {
					c.addPage(KindConstraint, k, pg, int64(off), "constraint %q: entity %d value of type %s is not %s", d.Name, id, proptype.ValueTypeName(v), typ)
				}
			case index.ConstraintUnique:
				if !has {
					return
				}
				fk, err := index.AppendFoldedKey(nil, v)
				if err != nil {
					return
				}
				h := holder{id: id, zoned: zonedText(v)}
				if o, dup := seen[string(fk)]; dup {
					why := ""
					if o.zoned != h.zoned {
						why = fmt.Sprintf(": one instant, written as %s and as %s", o.zoned, h.zoned)
					}
					c.addPage(KindConstraint, k, pg, int64(off), "constraint %q: entities %d and %d hold equal values%s", d.Name, o.id, id, why)
				}
				seen[string(fk)] = h
			}
		})
	}
	return nil
}

// holder is an entity that holds a value of a UNIQUE constraint.
type holder struct {
	zoned string // zonedText of the value
	id    uint64
}

// zonedText returns the DateTime and Time values in v, the first few of a list, as text with
// their offsets and zones, "" when it has none.
func zonedText(v lpg.PropertyValue) string {
	const shown = 4
	elems, ok := v.List()
	if !ok {
		elems = []lpg.PropertyValue{v}
	}
	var out []string
	for _, e := range elems {
		if t, ok := e.Temporal(); ok && (t.Kind == lpg.TemporalDateTime || t.Kind == lpg.TemporalTime) {
			if len(out) == shown {
				return strings.Join(out, ", ") + ", …"
			}
			out = append(out, t.String())
		}
	}
	return strings.Join(out, ", ")
}

// statsConv is the identity converter of statistics values.
type statsConv struct{}

// ToProperty implements stats.ValueConverter.
func (statsConv) ToProperty(v lpg.PropertyValue) (lpg.PropertyValue, bool) { return v, v.Kind() != 0 }

// FromProperty implements stats.ValueConverter.
func (statsConv) FromProperty(v lpg.PropertyValue) lpg.PropertyValue { return v }

// statsChainOwner is the overflow-chain owner of the statistics bundles of
// generation g (§10.3: 1<<61 | generation).
func statsChainOwner(g uint64) uint64 { return 1<<61 | g }

// checkStats decodes every statistics bundle (§12.8).
func (c *checker) checkStats() error {
	for i := range c.tree(btree.TreeStats) {
		if err := c.tick(); err != nil {
			return err
		}
		e := &c.s2.trees[btree.TreeStats][i]
		if len(e.key) != record.StatsKeyBytes {
			c.addEntry(KindStats, e, "STATS key of %d bytes", len(e.key))
			continue
		}
		gen := binary.BigEndian.Uint64(e.key)
		data := e.val
		switch e.flags {
		case 0:
		case btree.FlagValueChain:
			ref, err := record.DecodeChainRef(e.val)
			if err != nil || len(e.val) != record.ChainRefBytes {
				c.addEntry(KindStats, e, "STATS chain reference %x malformed", e.val)
				continue
			}
			if data, err = (chainReader{c: c, claim: true, retiredOK: true}).ReadChain(c.ctx, ref, statsChainOwner(gen), nil); err != nil {
				c.addEntry(KindStats, e, "STATS chain: %v", err)
				continue
			}
		default:
			c.addEntry(KindStats, e, "STATS entry flags %d", e.flags)
			continue
		}
		if _, err := stats.DecodeBundle[lpg.PropertyValue](data, statsConv{}); err != nil {
			c.addEntry(KindStats, e, "bundle of generation %d label %d property %d: %v", gen, binary.BigEndian.Uint32(e.key[8:]), binary.BigEndian.Uint32(e.key[12:]), err)
		}
	}
	return nil
}

// checkFreeIDs checks the free-id trees (§12.9): a free id is not 0, lies
// below the high-water and names a slot that is not in use.
func (c *checker) checkFreeIDs() error {
	for _, spec := range []struct {
		tree uint32
		k    pagefile.FileKind
		idx  map[uint64]int
	}{{btree.TreeFreeNodeIDs, pagefile.FileKindNodes, c.s2.nodeIdx}, {btree.TreeFreeRelIDs, pagefile.FileKindRels, c.s2.relIdx}} {
		hw, hwOK := c.s2.meta[spec.k].Slots[pagefile.MetaSlotIDHighWater], c.s2.metaOK[spec.k]
		for _, be := range c.bitTree(spec.tree) {
			for b := range 64 {
				if be.bits&(1<<b) == 0 {
					continue
				}
				id := be.w0<<6 | uint64(b)
				_, inUse := spec.idx[id]
				switch {
				case id == 0:
					c.addEntry(KindFreeID, be.e, "%s: free bit of reserved id 0 set", spec.k)
				case hwOK && id >= hw:
					c.addEntry(KindFreeID, be.e, "%s: free id %d at or above the high-water %d", spec.k, id, hw)
				case inUse:
					c.addEntry(KindFreeID, be.e, "%s: free id %d names an in-use slot", spec.k, id)
				}
			}
		}
	}
	return nil
}

// checkMVCC checks the undo transactions, the version stamps of every
// record chain and every page LSN against the log (§7, §13.3, §14.6, §15.7).
func (c *checker) checkMVCC() error {
	c.checkTransactions()
	maxTS := c.log.maxCommitTS
	checkTS := c.log.read && c.log.ckpt
	stamp := func(k pagefile.FileKind, pg uint64, off int, what string, id uint64, h record.Header) {
		switch {
		case !checkTS:
		case !h.Uncommitted() && h.Stamp > maxTS:
			c.addPage(KindMVCC, k, pg, int64(off), "%s %d stamped %d, above the largest commit timestamp %d", what, id, h.Stamp, maxTS)
		case h.Uncommitted() && !c.log.losers[h.Stamp] && c.log.neverMinted(h.Stamp):
			// The id of a transaction that ended is sound: a page written while it was
			// open keeps it until something else changes the page (§7.4).
			c.addPage(KindMVCC, k, pg, int64(off), "%s %d stamped by transaction %#x, which never was", what, id, h.Stamp)
		}
	}
	for i := range c.s2.nodes {
		if err := c.tick(); err != nil {
			return err
		}
		r := &c.s2.nodes[i]
		var newer *record.Header
		reason := c.nodeVersions(r, func(v nodeVersion, inserted bool) bool {
			if inserted {
				return false
			}
			h := v.slot.Header
			stamp(pagefile.FileKindNodes, r.page, r.off, "node", r.id, h)
			c.checkStampOrder(pagefile.FileKindNodes, r.page, r.off, "node", r.id, newer, h)
			newer = &h
			return true
		})
		if reason != "" {
			c.addPage(KindMVCC, pagefile.FileKindNodes, r.page, int64(r.off), "node %d version chain: %s", r.id, reason)
		}
	}
	for i := range c.s2.rels {
		if err := c.tick(); err != nil {
			return err
		}
		r := &c.s2.rels[i]
		var newer *record.Header
		reason := c.relVersions(r, func(v relVersion, inserted bool) bool {
			if inserted {
				return false
			}
			h := v.slot.Header
			stamp(pagefile.FileKindRels, r.page, r.off, "relationship", r.id, h)
			c.checkStampOrder(pagefile.FileKindRels, r.page, r.off, "relationship", r.id, newer, h)
			newer = &h
			return true
		})
		if reason != "" {
			c.addPage(KindMVCC, pagefile.FileKindRels, r.page, int64(r.off), "relationship %d version chain: %s", r.id, reason)
		}
	}
	c.checkLSNs()
	return nil
}

// checkStampOrder checks one step down a version chain: an older committed
// version is not stamped later than a newer one.
func (c *checker) checkStampOrder(k pagefile.FileKind, pg uint64, off int, what string, id uint64, newer *record.Header, older record.Header) {
	if newer == nil || newer.Uncommitted() || older.Uncommitted() || newer.Stamp == 0 {
		return
	}
	if older.Stamp > newer.Stamp {
		c.addPage(KindMVCC, k, pg, int64(off), "%s %d: version stamped %d replaced by a version stamped %d", what, id, older.Stamp, newer.Stamp)
	}
}

// checkTransactions checks every live undo transaction (§13.3): an ACTIVE
// TXHDR belongs to a loser of the end of the log, a COMMITTED one carries a
// commit timestamp the log reached, and every record after a TXHDR belongs
// to its transaction.
func (c *checker) checkTransactions() {
	const k = pagefile.FileKindUndo
	for st, info := range c.s2.streams {
		cur := uint64(0)
		for _, r := range info.recs {
			pg, off := r.ptr.Page(), int64(r.ptr.Offset())
			if r.kind != undo.KindTxHdr {
				if cur != 0 && r.txid != cur {
					c.addPage(KindMVCC, k, pg, off, "stream %d: record of transaction %#x inside transaction %#x", st, r.txid, cur)
				}
				continue
			}
			cur = r.txid
			switch r.state {
			case undo.TxActive:
				if c.log.read && !c.log.losers[r.txid] {
					c.addPage(KindMVCC, k, pg, off, "stream %d: ACTIVE transaction %#x is not in the last checkpoint's active-transaction table", st, r.txid)
				}
			case undo.TxCommitted:
				if r.commitTS == 0 || (c.log.ckpt && r.commitTS > c.log.maxCommitTS) {
					c.addPage(KindMVCC, k, pg, off, "stream %d: transaction %#x committed at %d, largest commit timestamp %d", st, r.txid, r.commitTS, c.log.maxCommitTS)
				}
			case undo.TxRolledBack:
			default:
				c.addPage(KindMVCC, k, pg, off, "stream %d: transaction %#x in state %d", st, r.txid, r.state)
			}
		}
	}
}

// checkLSNs checks the checkpoint redo position and every page LSN against
// the end of the log (§14.1, §15.7): a page LSN beyond the durable log
// names a record the log does not hold (WAL before page).
func (c *checker) checkLSNs() {
	if !c.log.read {
		return
	}
	end := uint64(c.log.end) //nolint:gosec // G115: the log end is not negative
	if c.ctl.CheckpointRedoPos > end {
		c.add(KindLSN, walBaseName+".control", NoPage, -1, "checkpoint redo position %d beyond the end of the log %d", c.ctl.CheckpointRedoPos, end)
	}
	if !c.log.ckpt && (c.ctl.CheckpointRedoPos != 0 || c.rep.Stats.Frames != 0) {
		c.add(KindLSN, walFile, NoPage, int64(c.ctl.CheckpointRedoPos), "no CHECKPOINT record with the control file's redo position %d", c.ctl.CheckpointRedoPos) //nolint:gosec // G115: diagnostic position
	}
	for _, k := range pagefile.FileKinds() {
		for pg, lsn := range c.lsn[k] {
			if lsn > end {
				c.addPage(KindLSN, k, uint64(pg), 0, "page LSN %d beyond the end of the log %d", lsn, end)
			}
		}
	}
}
