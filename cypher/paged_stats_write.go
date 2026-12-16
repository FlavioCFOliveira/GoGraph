package cypher

// paged_stats_write.go — the statistics staleness hook of the paged write
// path (rmp #3532 FINDING 5777).
//
// A node-property write bumps Δ, and a replaced or removed value also the
// delete counter, of every tracked (label, property) statistic the written node
// carries (docs/statistics-design.md §2). [statsSnapshotFresh] reads Δ to
// disown a statistic once the writes since its build cross the firing
// threshold; without the hook a SET that rewrites values without changing the
// label's population left every statistic fresh. Attribution is made at the
// write, before the transaction commits: a write that is rolled back
// over-counts Δ, which only closes the firing region sooner.
//
// The routes are those the in-memory engine attributed through its
// node-property write path: SET and REMOVE of a property, a node created with
// properties (one write per property, no replaced value), and a deleted node
// (one write and one delete per property it held, as its teardown removed
// each). A label write attributes nothing: its staleness is the population
// shrinkage [statsSnapshotFresh] reads (rmp #2785).

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedStatsTarget is one node-property write a statistic tracks: the
// collector, the property-key token and the labels that hold a statistic for
// it. The zero value tracks nothing.
type pagedStatsTarget struct {
	c       *statsCollector
	prop    uint32
	tracked []uint32
}

// statsTarget returns the statistics a write of key on a node may make stale,
// or ok false when none can: no statistics are loaded, the key has no token
// (no statistic can name it), or no label holds a statistic for it. It costs
// one atomic load when no statistics are loaded.
func (a *pagedMutatorAdapter) statsTarget(key string) (pagedStatsTarget, bool) {
	c := a.eng.statsCollector.Load()
	if c == nil || !c.Tracking() {
		return pagedStatsTarget{}, false
	}
	prop, found, err := a.pg.Tokens().Lookup(a.ctx, record.TokenPropKey, key)
	if err != nil || !found {
		// A token read failure costs the statistic one write of attribution,
		// never the write itself: statistics are advisory.
		return pagedStatsTarget{}, false
	}
	tracked := c.TrackedLabelsForProp(prop)
	if len(tracked) == 0 {
		return pagedStatsTarget{}, false
	}
	return pagedStatsTarget{c: c, prop: prop, tracked: tracked}, true
}

// hadValue reports whether node id carries the target property as the
// transaction sees it. A read failure reports true: a value assumed replaced
// only brings the delete-driven rebuild sooner.
func (a *pagedMutatorAdapter) hadValue(t pagedStatsTarget, id uint64) bool {
	_, has, err := pagedEntityProp(a.ctx, a.kernel(), a.tx.Snapshot(), pagedindex.EntityNode, id, t.prop)
	return err != nil || has
}

// recordStatsWrite attributes one write of the target property on node id to
// every tracked label the node carries; hadPrev marks a replaced or removed
// value.
func (a *pagedMutatorAdapter) recordStatsWrite(t pagedStatsTarget, id uint64, hadPrev bool) {
	toks, ok, err := a.nodeLabelTokens(id)
	if err != nil || !ok {
		return
	}
	for _, l := range t.tracked {
		if !slices.Contains(toks, l) {
			continue
		}
		t.c.RecordWrite(l, t.prop)
		if hadPrev {
			t.c.RecordDelete(l, t.prop)
		}
	}
}

// recordStatsCreate attributes the properties of node id, created with props,
// to the statistics of its labels: one write each, no replaced value.
func (a *pagedMutatorAdapter) recordStatsCreate(id uint64, props []exec.PropEntry) {
	for i := range props {
		if st, tracked := a.statsTarget(props[i].Key); tracked {
			a.recordStatsWrite(st, id, false)
		}
	}
}

// recordStatsDelete attributes the deletion of node id, called before its
// delete stamp: every property it holds is a removed value of every tracked
// label it carries. A read failure costs the statistic its attribution, never
// the delete: statistics are advisory.
func (a *pagedMutatorAdapter) recordStatsDelete(id uint64) {
	if c := a.eng.statsCollector.Load(); c == nil || !c.Tracking() {
		return
	}
	_, props, ok, err := a.nodeState(id, false, true)
	if err != nil || !ok {
		return
	}
	for key := range props {
		if st, tracked := a.statsTarget(key); tracked {
			a.recordStatsWrite(st, id, true)
		}
	}
}
