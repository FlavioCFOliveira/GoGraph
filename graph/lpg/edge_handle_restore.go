package lpg

// edge_handle_restore.go — the bulk form of [Graph.SetEdgeLabelByHandleID] and
// [Graph.SetEdgePropertyByHandleID] the snapshot load uses (rmp #3135). It is
// reached from store/snapshot through internal/lpgrestore and is not part of
// this package's public API.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// edgeHandlePropertyRestore is one per-handle property assignment applied by
// [Graph.restoreEdgeHandle]. It is the internal/lpgrestore record, so
// store/snapshot can build it without the type being exported from lpg.
type edgeHandlePropertyRestore = lpgrestore.EdgeHandleProperty[PropertyValue]

// edgeHandleRestorer is satisfied by every instantiation of *Graph and by
// nothing outside this package, because its method is unexported.
type edgeHandleRestorer interface {
	restoreEdgeHandle(srcID, dstID graph.NodeID, handle uint64, labels []string, props []edgeHandlePropertyRestore) error
}

// init registers the bulk restore with internal/lpgrestore, the module-private
// route by which store/snapshot reaches [Graph.restoreEdgeHandle] (rmp #3135).
func init() { lpgrestore.RegisterEdgeHandle(restoreEdgeHandleAny) }

// restoreEdgeHandleAny is the registered form of [Graph.restoreEdgeHandle]. g
// must be a *Graph of any instantiation; anything else is a programming error
// and panics.
func restoreEdgeHandleAny(g any, srcID, dstID graph.NodeID, handle uint64, labels []string, props []edgeHandlePropertyRestore) error {
	r, ok := g.(edgeHandleRestorer)
	if !ok {
		panic(fmt.Sprintf("lpg: restoreEdgeHandle on %T, want *lpg.Graph", g))
	}
	return r.restoreEdgeHandle(srcID, dstID, handle, labels, props)
}

// restoreEdgeHandle applies labels and then props, in order, to the edge
// instance handle of the directed NodeID pair (srcID, dstID), with the result
// of calling [Graph.SetEdgeLabelByHandleID] once per label and
// [Graph.SetEdgePropertyByHandleID] once per property in the same order.
//
// It is the bulk form the snapshot load uses (store/snapshot
// ApplyEdgeHandlesToGraph and the streamed restore, through
// internal/snaprestore and internal/lpgrestore; it is not public API), and it differs from the per-call form in cost and in
// granularity only. The per-call form runs one transaction per element, and
// every property write after the first copies the instance's whole bag as the
// MVCC pre-image ([clonePropBag]) and rebuilds the bag one record larger: on
// the audited store that was 4,670 MiB of allocation interleaved with the live
// bags (rmp #3132, experiment D2). Here the instance's bag is built once, at
// its final size, and when the instance had no bag before the call the
// pre-image is the absent bag, so nothing is cloned. The write stays versioned:
// one version of the instance's bag and one commit record for the whole call,
// so a concurrent reader observes either none of it or all of it, exactly as
// online writes are observed.
//
// It refuses with an error wrapping [ErrTokenTooLong], before any state
// changes, when a relationship type or property key is longer than
// [MaxTokenLen] bytes, and with an error wrapping [ErrDirectWriteConflict],
// changing nothing, while another transaction holds an uncommitted write on the
// instance. No-op when handle is 0.
//
// Safe for concurrent use.
func (g *Graph[N, W]) restoreEdgeHandle(srcID, dstID graph.NodeID, handle uint64, labels []string, props []edgeHandlePropertyRestore) error {
	for _, name := range labels {
		if err := CheckToken("relationship type", name); err != nil {
			return err
		}
	}
	for i := range props {
		if err := CheckToken("property key", props[i].Key); err != nil {
			return err
		}
	}
	if handle == 0 || (len(labels) == 0 && len(props) == 0) {
		return nil
	}
	// Intern outside the shard lock, as the per-call form does. A record of
	// the common size needs no heap for the ids.
	var idBuf [smallBagMax]PropertyKeyID
	pids := idBuf[:0]
	for i := range props {
		pids = append(pids, g.pkeys.intern(props[i].Key))
	}
	return g.direct(func(tx *writeCtx) error {
		for _, name := range labels {
			if err := g.setEdgeLabelByHandleIDInfo(srcID, dstID, handle, name, tx); err != nil {
				return err
			}
		}
		if len(props) > 0 && !tx.doomed() {
			g.restoreHandlePropsInfo(srcID, dstID, handle, pids, props, tx)
		}
		return tx.err()
	})
}

// restoreHandlePropsInfo writes props, with their interned ids pids, to the bag
// of the edge instance handle on (srcID, dstID) inside write transaction tx; tx
// is nil only on a graph whose versioning substrate is disarmed. See
// [writeCtx]. It must be re-runnable, as [Graph.direct] requires: it derives
// everything from the bag it loads.
func (g *Graph[N, W]) restoreHandlePropsInfo(srcID, dstID graph.NodeID, handle uint64, pids []PropertyKeyID, props []edgeHandlePropertyRestore, tx *writeCtx) {
	k := edgeKey{src: srcID, dst: dstID}
	// Latch BEFORE the lock; see [Graph.setEdgePropertyByHandleIDInfo].
	g.anyHandleProp.Store(true)
	sh := g.edgeHandlePropShardFor(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.m == nil {
		sh.m = make(map[edgeKey]instMap[uint64, propBag])
	}
	// Both tiers are held BY VALUE; each write-back is load-bearing.
	im := sh.m[k]
	bag, had := im.get(handle)
	// The pre-image is cloned only when the instance already has a bag; a
	// restored instance has none, so its version records the absent bag.
	if !g.pushHandlePropVersion(sh, k, handle, tx) {
		return
	}
	if had {
		// pushHandlePropVersion cloned the stored bag, so mutating this copy
		// leaves the version intact, as on the per-call path.
		for i := range props {
			bag.set(pids[i], props[i].Value)
		}
	} else {
		bag = restoredPropBag(pids, props)
	}
	im.set(handle, bag)
	sh.m[k] = im
}

// restoredPropBag returns the bag that setting props[i].Value under pids[i],
// in order, into an empty bag leaves, built with one allocation: a byte stream
// sized exactly when every value is streamable and the keys are at most
// [smallBagMax] distinct ones, otherwise a map sized to len(props). A
// duplicated key keeps its last value, as sequential sets do, and duplicates
// that fold a longer record into a stream fall back to sequential sets.
func restoredPropBag(pids []PropertyKeyID, props []edgeHandlePropertyRestore) propBag {
	allStream := true
	for i := range props {
		if !bagStreamable(props[i].Value.Kind()) {
			allStream = false
			break
		}
	}
	if allStream && len(props) <= smallBagMax && distinctKeyIDs(pids) {
		size := 0
		for i := range props {
			size += bagEncodedLen(pids[i], props[i].Value)
		}
		buf := make([]byte, 0, size)
		for i := range props {
			buf = bagAppend(buf, pids[i], props[i].Value)
		}
		return propBag{buf: buf}
	}
	if !allStream || len(props) > smallBagMax {
		m := make(map[PropertyKeyID]PropertyValue, len(props))
		for i := range props {
			m[pids[i]] = props[i].Value
		}
		if !allStream || len(m) > smallBagMax {
			return propBag{m: m}
		}
	}
	var b propBag
	for i := range props {
		b.set(pids[i], props[i].Value)
	}
	return b
}

// distinctKeyIDs reports whether ids holds no id twice. It is quadratic and
// meant for at most [smallBagMax] ids.
func distinctKeyIDs(ids []PropertyKeyID) bool {
	for i := 1; i < len(ids); i++ {
		for j := range i {
			if ids[j] == ids[i] {
				return false
			}
		}
	}
	return true
}
