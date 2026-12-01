package recovery

import (
	"context"
	"encoding/binary"
	"log/slog"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Migration of a store written before rmp #3138 (a "pre-A" store; option A of
// docs/design-edge-property-dedup-2026-11.md, storage section).
//
// Since rmp #3137 a relationship's properties are the cells of its adjacency
// slot, the one copy of them, and a Cypher relationship write logs one
// by-handle frame. The build that wrote a pre-A store kept two stores: per-pair
// columns, written in lockstep onto every slot of a pair by a per-pair frame,
// and a per-handle bag, written by a by-handle frame. Its Cypher read a
// relationship from the bag whenever the relationship had a by-handle record (a
// relationship type or a non-empty bag), and from the per-pair columns
// otherwise, and its Cypher writes logged a per-pair frame beside the by-handle
// one. Replayed literally, a per-pair frame would now write the cells of every
// parallel relationship of the pair, including those Cypher read from their bag.
//
// The compatibility replay (condition C1) therefore keeps one bit per slot, "has
// a by-handle record": seeded from the edgehandles.bin of a snapshot written
// before rmp #3138, set by an OpSetEdgeLabelByHandle or OpSetEdgePropertyByHandle
// frame and cleared by an OpRemoveEdgeInstanceByHandle or OpRemoveEdgeByHandle
// frame. A per-pair Set or Del writes only the slots whose bit is clear. The
// first by-handle frame for a slot whose bit is clear first clears the slot's
// cells: from that frame on the old Cypher read the relationship from its bag,
// which held nothing yet, and no longer from the per-pair values its slot held.
// The snapshot restore applies the same rule to a snapshot record (each record
// replaces its slot's property set; condition C4).
//
// Recovery then checkpoints the store before it returns, exactly as for the
// legacy undirected and simple stores of rmp #3072 (see legacy_store.go), and
// only then rewrites the WAL control file at [wal.ControlVersion]. From then on
// the store is in the current format and a build that predates it refuses it,
// by the version-6 manifest and by the version-2 control file.

// isPreAStore reports whether the store recovery is opening was written before
// rmp #3138: its snapshot manifest is older than
// [snapshot.ManifestVersionSlotProps], or it has no manifest and its WAL is a
// version-1 control file with segments or a non-empty legacy single-file log.
// A store with a current manifest is never pre-A: the migration publishes that
// manifest before it folds the legacy history under it.
func isPreAStore(fsys recoveryFS, walPath string, haveManifest bool, manifestVersion int, ctl wal.Control, segmented bool) bool {
	if haveManifest {
		return manifestVersion < snapshot.ManifestVersionSlotProps
	}
	if segmented {
		return ctl.Version == wal.ControlVersionLegacy
	}
	fi, err := fsys.Stat(walPath)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

// needsFormatFinish reports whether a store with a current manifest still has a
// version-1 control file: a migration that died after it published its
// snapshot and before it rewrote the control file. Recovery finishes it.
func needsFormatFinish(haveManifest bool, manifestVersion int, ctl wal.Control, segmented bool) bool {
	return haveManifest && manifestVersion >= snapshot.ManifestVersionSlotProps &&
		segmented && ctl.Version == wal.ControlVersionLegacy
}

// compatReplay is the replay state of a pre-A history: the record bits, and,
// for a legacy undirected store, a shadow of the old per-pair store that the
// fold compares across the two directions. It is used by the one goroutine that
// runs a recovery; it is not safe for concurrent use.
type compatReplay struct {
	// bits is the record bit keyed by handle. Handles are minted from one
	// counter shared by every source, so in a directed store a handle names one
	// slot; a page holds compatPageBits consecutive handles.
	bits map[uint64]*[compatPageWords]uint64
	// slotBits is the record bit keyed by (source, handle), used instead of bits
	// for a legacy undirected store, whose two directions of an edge share one
	// handle and kept separate by-handle records.
	slotBits map[[2]uint64]struct{}
	// pairProps is the shadow of the old per-pair store of a legacy undirected
	// store, by directed pair: what that build's per-pair read returned. Nil for
	// any other store.
	pairProps map[[2]graph.NodeID]map[string]lpg.PropertyValue
	// mixedPairs and slotMissing are what the snapshot restore counted.
	mixedPairs, slotMissing int
}

// compatPageWords is the number of 64-bit words of one page of record bits:
// 4,096 handles, 512 bytes.
const compatPageWords = 64

// compatPageBits is the number of handles one page of record bits covers.
const compatPageBits = compatPageWords * 64

// newCompatReplay returns the replay state of a pre-A history; undirected
// selects the per-(source, handle) bits and the per-pair shadow of a legacy
// undirected store.
func newCompatReplay(undirected bool) *compatReplay {
	c := &compatReplay{}
	if undirected {
		c.slotBits = map[[2]uint64]struct{}{}
		c.pairProps = map[[2]graph.NodeID]map[string]lpg.PropertyValue{}
	} else {
		c.bits = map[uint64]*[compatPageWords]uint64{}
	}
	return c
}

// has reports whether the slot of handle out of src has a by-handle record.
func (c *compatReplay) has(src graph.NodeID, handle uint64) bool {
	if c.slotBits != nil {
		_, ok := c.slotBits[[2]uint64{uint64(src), handle}]
		return ok
	}
	p := c.bits[handle/compatPageBits]
	if p == nil {
		return false
	}
	i := handle % compatPageBits
	return p[i/64]&(1<<(i%64)) != 0
}

// set records that the slot of handle out of src has a by-handle record.
func (c *compatReplay) set(src graph.NodeID, handle uint64) {
	if c.slotBits != nil {
		c.slotBits[[2]uint64{uint64(src), handle}] = struct{}{}
		return
	}
	p := c.bits[handle/compatPageBits]
	if p == nil {
		p = new([compatPageWords]uint64)
		c.bits[handle/compatPageBits] = p
	}
	i := handle % compatPageBits
	p[i/64] |= 1 << (i % 64)
}

// clear records that the slot of handle out of src has no by-handle record.
func (c *compatReplay) clear(src graph.NodeID, handle uint64) {
	if c.slotBits != nil {
		delete(c.slotBits, [2]uint64{uint64(src), handle})
		return
	}
	if p := c.bits[handle/compatPageBits]; p != nil {
		i := handle % compatPageBits
		p[i/64] &^= 1 << (i % 64)
	}
}

// observePairProperty records a per-pair property value the old build's
// per-pair store held for (src, dst): a snapshot record or a replayed per-pair
// Set. It does nothing for a store without a shadow.
func (c *compatReplay) observePairProperty(src, dst graph.NodeID, key string, v lpg.PropertyValue) {
	if c.pairProps == nil {
		return
	}
	k := [2]graph.NodeID{src, dst}
	m := c.pairProps[k]
	if m == nil {
		m = map[string]lpg.PropertyValue{}
		c.pairProps[k] = m
	}
	m[key] = v
}

// forgetPairProperty records a replayed per-pair Del of key on (src, dst).
func (c *compatReplay) forgetPairProperty(src, dst graph.NodeID, key string) {
	if c.pairProps == nil {
		return
	}
	k := [2]graph.NodeID{src, dst}
	if m := c.pairProps[k]; m != nil {
		delete(m, key)
		if len(m) == 0 {
			delete(c.pairProps, k)
		}
	}
}

// prunePair drops the shadow of (src, dst) once the pair holds no edge: the old
// build's removal of a pair's last edge shed its per-pair properties.
func compatPrunePair[N comparable, W any](c *compatReplay, g *lpg.Graph[N, W], src, dst graph.NodeID) {
	if c.pairProps == nil {
		return
	}
	if _, ok := c.pairProps[[2]graph.NodeID{src, dst}]; !ok {
		return
	}
	m := g.AdjList().Mapper()
	_, okS := m.Resolve(src)
	_, okD := m.Resolve(dst)
	if !okS || !okD || !g.AdjList().HasEdgeByID(src, dst) {
		delete(c.pairProps, [2]graph.NodeID{src, dst})
	}
}

// compatBefore applies op under the compatibility rule when the rule changes
// what op does, and prepares the record bit for it otherwise. done reports
// that op was applied here, ok whether it was applied cleanly (false for a body
// that does not decode or a write the graph refuses). src and dst are op's
// decoded endpoints and rest its body after them.
//
//   - A per-pair OpSetEdgeProperty or OpDelEdgeProperty writes only the slots
//     of the pair whose record bit is clear (done).
//   - An OpSetEdgeLabelByHandle, OpSetEdgePropertyByHandle or
//     OpSetEdgePropertiesByHandle for a slot whose bit is clear first clears the
//     slot's cells and sets the bit; the frame is then applied as usual (not
//     done).
func compatBefore[N comparable, W any](c *compatReplay, g *lpg.Graph[N, W], kind txn.OpKind, src, dst N, rest []byte, legacyTags bool) (done, ok bool) {
	m := g.AdjList().Mapper()
	switch kind {
	case txn.OpSetEdgeProperty, txn.OpDelEdgeProperty:
		key, body, okKey := compatKey(rest)
		if !okKey {
			return true, false
		}
		var val lpg.PropertyValue
		if kind == txn.OpSetEdgeProperty {
			v, _, err := decodeReplayPropertyValue(body, legacyTags)
			if err != nil {
				return true, false
			}
			val = v
		}
		srcID, okS := m.Lookup(src)
		dstID, okD := m.Lookup(dst)
		if !okS || !okD {
			return true, true // the per-pair write of an absent pair changes nothing
		}
		del := kind == txn.OpDelEdgeProperty
		if err := lpgrestore.WriteEdgePropertyCompat(g, srcID, dstID, key, val, del,
			func(h uint64) bool { return c.has(srcID, h) }); err != nil {
			metrics.IncCounter("store.recovery.applyOp.setEdgePropertyErrors", 1)
			return true, false
		}
		metrics.IncCounter("store.recovery.preAMigration.perPairFrames", 1)
		if del {
			c.forgetPairProperty(srcID, dstID, key)
		} else if g.AdjList().HasEdgeByID(srcID, dstID) {
			c.observePairProperty(srcID, dstID, key, val)
		}
		return true, true
	case txn.OpSetEdgeLabelByHandle, txn.OpSetEdgePropertyByHandle, txn.OpSetEdgePropertiesByHandle:
		handle, okH := compatByHandleHandle(kind, rest)
		if !okH {
			return false, false // the usual apply refuses the body
		}
		srcID, okS := m.Lookup(src)
		if !okS || c.has(srcID, handle) {
			return false, false
		}
		if dstID, okD := m.Lookup(dst); okD {
			if _, err := lpgrestore.ClearEdgeSlotProperties(g, srcID, dstID, handle); err != nil {
				return true, false
			}
		}
		c.set(srcID, handle)
		return false, false
	}
	return false, false
}

// compatAfter updates the record bits and the per-pair shadow once op, and its
// mirror for a legacy undirected store, has been applied.
func compatAfter[N comparable, W any](c *compatReplay, g *lpg.Graph[N, W], kind txn.OpKind, src, dst N, rest []byte) {
	m := g.AdjList().Mapper()
	srcID, okS := m.Lookup(src)
	dstID, okD := m.Lookup(dst)
	if !okS || !okD {
		return
	}
	switch kind {
	case txn.OpRemoveEdgeInstanceByHandle, txn.OpRemoveEdgeByHandle:
		if len(rest) >= 2 {
			n := int(binary.LittleEndian.Uint16(rest))
			if handle, ok := trailingHandle(rest[min(2+n, len(rest)):]); ok {
				c.clear(srcID, handle)
				if c.slotBits != nil {
					c.clear(dstID, handle) // the old engine removed both directions
				}
			}
		}
		compatPrunePair(c, g, srcID, dstID)
		compatPrunePair(c, g, dstID, srcID)
	case txn.OpRemoveEdge:
		compatPrunePair(c, g, srcID, dstID)
		compatPrunePair(c, g, dstID, srcID)
	}
}

// compatKey parses the uint16-length-prefixed key at the head of rest and
// returns it with the bytes after it.
func compatKey(rest []byte) (key string, body []byte, ok bool) {
	if len(rest) < 2 {
		return "", nil, false
	}
	n := binary.LittleEndian.Uint16(rest)
	rest = rest[2:]
	if uint64(len(rest)) < uint64(n) {
		return "", nil, false
	}
	return string(rest[:n]), rest[n:], true
}

// compatByHandleHandle returns the stable handle an OpSetEdgeLabelByHandle,
// OpSetEdgePropertyByHandle or OpSetEdgePropertiesByHandle body names, decoding
// it exactly as [applySetEdgeLabelByHandle], [applySetEdgePropertyByHandle] and
// [applySetEdgePropertiesByHandle] do.
func compatByHandleHandle(kind txn.OpKind, rest []byte) (uint64, bool) {
	if kind == txn.OpSetEdgePropertiesByHandle {
		handle, _, ok := decodeEdgePropertiesByHandle(rest, false, nil)
		return handle, ok
	}
	_, body, ok := compatKey(rest)
	if !ok {
		return 0, false
	}
	if kind == txn.OpSetEdgePropertyByHandle {
		_, after, err := decodeRecoveryPropertyValue(body)
		if err != nil {
			return 0, false
		}
		body = after
	}
	return trailingHandle(body)
}

// logPreARestore logs what the restore of a snapshot written before rmp #3138
// counted: the pairs that mix slots with and without an edgehandles.bin record
// (condition C4), where the restored state may differ from what the old build's
// Cypher read when a slot was appended after the pair's last per-pair write, and
// the records whose handle named no slot. A mixed pair is a warning; otherwise
// the line is informational.
func logPreARestore(stats snaprestore.EdgeHandleRestoreStats) {
	level := slog.LevelInfo
	if stats.MixedPairs > 0 {
		level = slog.LevelWarn
	}
	slog.Default().Log(context.Background(), level,
		"recovery: restoring a snapshot written before the single edge-property format (rmp #3138); the store is migrated before it is opened",
		slog.Int("mixed_pairs", stats.MixedPairs),
		slog.Int("records_without_slot", stats.SlotMissing))
}
