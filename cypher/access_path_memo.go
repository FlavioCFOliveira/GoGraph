package cypher

// access_path_memo.go — cross-execution memo of the Selections no index can serve
// (rmp #3099, design step S4 of docs/design-plan-pure-separation.md).
//
// Every execution of a cached plan used to re-ask, per Selection, whether an index
// access path applies: the equality seek, the key-set seek and the range family each
// walk the index catalog (GetIndex on an auto-generated name, then a ListIndexes
// scan) before declining, and the columnar recogniser asks all three again before
// it claims the shape. On a Selection no index covers, every one of those walks is
// repeated work with a fixed answer.
//
// # What is memoised, and why only that
//
// The memo stores ONE structural verdict per Selection: "no registered bound index
// covers (a leaf label, a property of the leaf variable the predicate reads)".
// Every access-path builder reaches an index only through a bound (label, property)
// coverage match ([indexCoversNode], [asBoundStringRange], [asBoundNumericRange]),
// so when no such index exists, none of them can fire, whatever the parameter
// values or their kinds — which is why the parameter kind is not part of the key.
//
// A hit skips the builders and the plan takes the scan and filter, the reference
// plan every access path must be result-identical to. A Selection some index does
// cover is not memoised as covered: its builders run exactly as before, so the cost
// gates, bound values, the snapshot proof (idxSnap) and the pending-delta check
// (rmp #2814) all stay per execution. The memo can therefore only ever route a
// Selection to the scan; a stale entry cannot seek a dropped index and lose rows.
//
// # Invalidation
//
// The verdict is stored with the [index.Manager] it was derived from and the
// manager's [index.Manager.CatalogEpoch], read BEFORE the catalog walk. The epoch
// advances after every registration and drop under the manager's write lock, so a
// verdict is reused only while no index has been created, built or dropped since
// the epoch it carries was read. A verdict derived from a catalog newer than its
// epoch is merely conservative: it is used only by readers that also read that
// epoch, which are ordered before the change that advanced it.

import (
	"strings"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
)

// accessPathMemoMaxEntries bounds one [accessPathMemo]. A cached plan has a fixed
// set of Selections, but the single-edge anchor swap builds a fresh Selection on
// every execution, and a pointer key never hits for it; past the ceiling the memo
// stores nothing and the builders run, which is the behaviour before the memo.
const accessPathMemoMaxEntries = 256

// accessPathMemo maps an *ir.Selection to its [uncoveredVerdict] for the lifetime
// of one plan-cache entry. Safe for concurrent use: the map is a sync.Map and every
// stored verdict is immutable.
type accessPathMemo struct {
	m       sync.Map // *ir.Selection -> *uncoveredVerdict
	entries atomic.Int64
	// counting enables hits, hashSeekHits and hashSeekWalks. They exist only so a
	// test can prove the memo is consulted, so production never writes them (rmp
	// #3363). Set from [Engine.countMemoHitsForTest] before the entry is
	// published, never written after.
	counting bool
	// hits counts the builder walks the memo answered, so a test can prove it is
	// consulted rather than merely populated.
	hits atomic.Int64

	// hashSeek maps a (label, property) to the covering hash indexes an equality
	// seek tries for it (rmp #3329); see [buildOpts.coveringHashIndexes].
	// hashSeekKey -> *hashSeekCandidates.
	hashSeek        sync.Map
	hashSeekEntries atomic.Int64
	// hashSeekHits and hashSeekWalks count the resolutions answered from the memo
	// and the catalog walks it ran, so a test can prove repeated executions of a
	// cached plan do not enumerate the catalog.
	hashSeekHits, hashSeekWalks atomic.Int64
}

// hashSeekKey names one (label, property) coordinate an equality seek probes.
type hashSeekKey struct {
	label, prop string
}

// hashSeekCandidates is one memoised resolution: the covering hash indexes of a
// coordinate, in seek order, when the catalog of mgr was at epoch. Immutable once
// stored.
type hashSeekCandidates struct {
	mgr   *index.Manager
	subs  []index.Subscriber
	epoch uint64
}

// coveringHashIndexes returns the hash indexes that may serve an equality seek on
// (label, propKey), in the order the seek tries them: the auto-named
// "<label>_<prop>_hash" index first, then every other covering hash index in the
// catalog's listing order (rmp #3329).
//
// # Why it is memoised
//
// Resolving the list walks the catalog — one GetIndex on the auto-generated name,
// which on a miss also formats an error, then ListIndexes and one GetIndex per
// registered index, each a read-lock round trip on the manager's one RWMutex. Every
// execution of a cached point lookup repeated that walk for an answer fixed by the
// catalog: measured at 8 workers on the Portal BASE point lookups (about 32
// indexes, none auto-named), the walk was 8.5 % of CPU and GetIndex alone 6.2 %.
//
// # Why reuse is exact
//
// The list depends on nothing but the set of registered indexes: whether a
// subscriber is a hash index and which bound (label, property) it covers are fixed
// when it is registered. The list is stored with the manager and its
// [index.Manager.CatalogEpoch] read BEFORE the walk, and reused only while that
// epoch is current, which is the rule [buildOpts.selectionUncovered] follows: the
// epoch advances after every registration and drop, so a reader that observes the
// current epoch is served exactly the list its own walk would have produced. A walk
// racing a catalog change is filed under the older epoch and is served only to
// readers ordered before that change, to whom either catalog state was visible.
//
// Everything that depends on the execution stays per execution: the seek value and
// its kind, the snapshot proof (guard) and the pending-delta decline (rmp #2814).
//
// # Bound
//
// At most [accessPathMemoMaxEntries] coordinates per plan; past the ceiling the
// walk runs uncached, as before. A stored list may keep a dropped index reachable
// until the coordinate is next resolved at a newer epoch or the plan-cache entry is
// dropped — which schema DDL through the Engine does at once ([Engine.ClearPlanCache]).
func (b *buildOpts) coveringHashIndexes(idxMgr *index.Manager, label, propKey string) []index.Subscriber {
	if b == nil || b.accessMemo == nil || idxMgr == nil {
		return walkCoveringHashIndexes(idxMgr, label, propKey)
	}
	memo := b.accessMemo
	key := hashSeekKey{label: label, prop: propKey}
	epoch := idxMgr.CatalogEpoch()
	if v, ok := memo.hashSeek.Load(key); ok {
		//nolint:forcetypeassert // the memo is unexported and stores only *hashSeekCandidates
		vd := v.(*hashSeekCandidates)
		if vd.mgr == idxMgr && vd.epoch == epoch {
			if memo.counting {
				memo.hashSeekHits.Add(1)
			}
			return vd.subs
		}
		if memo.counting {
			memo.hashSeekWalks.Add(1)
		}
		vd = &hashSeekCandidates{mgr: idxMgr, epoch: epoch, subs: walkCoveringHashIndexes(idxMgr, label, propKey)}
		// Replacing a list of an older epoch does not grow the table.
		memo.hashSeek.Store(key, vd)
		return vd.subs
	}
	if memo.counting {
		memo.hashSeekWalks.Add(1)
	}
	subs := walkCoveringHashIndexes(idxMgr, label, propKey)
	if memo.hashSeekEntries.Load() < accessPathMemoMaxEntries {
		vd := &hashSeekCandidates{mgr: idxMgr, epoch: epoch, subs: subs}
		if _, loaded := memo.hashSeek.LoadOrStore(key, vd); !loaded {
			memo.hashSeekEntries.Add(1)
		}
	}
	return subs
}

// walkCoveringHashIndexes walks the catalog for [buildOpts.coveringHashIndexes].
// A hash index qualifies when it covers exactly (label, propKey)
// ([indexCoversNode]). The auto-named index is listed once, first; an empty label
// or property has no auto-named index.
func walkCoveringHashIndexes(idxMgr *index.Manager, label, propKey string) []index.Subscriber {
	var out []index.Subscriber
	wantName := ""
	if label != "" && propKey != "" {
		name := strings.ToLower(label) + "_" + strings.ToLower(propKey) + "_hash"
		if sub, err := idxMgr.GetIndex(name); err == nil && sub.Kind() == "hash" && indexCoversNode(sub, label, propKey) {
			out = append(out, sub)
			wantName = name
		}
	}
	for _, name := range idxMgr.ListIndexes() {
		if wantName != "" && name == wantName {
			continue
		}
		sub, err := idxMgr.GetIndex(name)
		if err != nil || sub.Kind() != "hash" || !indexCoversNode(sub, label, propKey) {
			continue
		}
		out = append(out, sub)
	}
	return out
}

// uncoveredVerdict is one memoised answer: whether a bound index covered the
// Selection when the catalog of mgr was at epoch.
type uncoveredVerdict struct {
	mgr       *index.Manager
	epoch     uint64
	uncovered bool
}

// selectionUncovered reports whether no registered index can serve sel, answering
// from the memo while the catalog epoch it was derived at is current. It reports
// false — run the builders — whenever there is no memo, no index manager, or a
// leaf shape the coverage rule does not describe.
func (b *buildOpts) selectionUncovered(sel *ir.Selection, idxMgr *index.Manager) bool {
	if b == nil || b.accessMemo == nil || idxMgr == nil || sel == nil || sel.PredicateExpr == nil {
		return false
	}
	memo := b.accessMemo
	epoch := idxMgr.CatalogEpoch()
	if v, ok := memo.m.Load(sel); ok {
		//nolint:forcetypeassert // the memo is unexported and stores only *uncoveredVerdict
		vd := v.(*uncoveredVerdict)
		if vd.mgr == idxMgr && vd.epoch == epoch {
			if vd.uncovered && memo.counting {
				memo.hits.Add(1)
			}
			return vd.uncovered
		}
	}
	uncovered, known := selectionCoverage(sel, idxMgr)
	if !known {
		return false
	}
	vd := &uncoveredVerdict{mgr: idxMgr, epoch: epoch, uncovered: uncovered}
	if _, loaded := memo.m.Load(sel); loaded {
		// Replacing a verdict of an older epoch does not grow the table.
		memo.m.Store(sel, vd)
	} else if memo.entries.Load() < accessPathMemoMaxEntries {
		if _, loaded := memo.m.LoadOrStore(sel, vd); !loaded {
			memo.entries.Add(1)
		}
	}
	return uncovered
}

// maxCoverageProps bounds the distinct property keys [selectionCoverage] tracks;
// a predicate reading more declines to answer (known == false).
const maxCoverageProps = 8

// selectionCoverage derives the verdict: uncovered is true when no bound index in
// idxMgr covers (a leaf label, a property of the leaf variable that sel's predicate
// reads). known is false for a leaf shape no access path recognises, or a predicate
// beyond the tracked property bound, in which case the caller runs the builders.
func selectionCoverage(sel *ir.Selection, idxMgr *index.Manager) (uncovered, known bool) {
	nodeVar, scanLabel, extra, ok := seekLeaf(sel.Child)
	if !ok {
		return false, false
	}
	var propBuf [maxCoverageProps]string
	props := propBuf[:0]
	for n := range ast.Walk(sel.PredicateExpr) {
		p, isProp := n.(*ast.Property)
		if !isProp {
			continue
		}
		v, isVar := p.Receiver.(*ast.Variable)
		if !isVar || v.Name != nodeVar {
			continue
		}
		dup := false
		for _, k := range props {
			if k == p.Key {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if len(props) == maxCoverageProps {
			return false, false
		}
		props = append(props, p.Key)
	}
	if len(props) == 0 {
		// No property of the leaf variable is read, so no access path applies.
		return true, true
	}
	for _, name := range idxMgr.ListIndexes() {
		sub, err := idxMgr.GetIndex(name)
		if err != nil {
			continue
		}
		b, isBound := sub.(boundNodeIndex)
		if !isBound {
			continue
		}
		bl, bp, bound := b.BoundNode()
		if !bound || !labelInLeaf(bl, scanLabel, extra) {
			continue
		}
		for _, k := range props {
			if k == bp {
				return false, true
			}
		}
	}
	return true, true
}

// labelInLeaf reports whether label is the scan label or one of the extra labels
// of a seek leaf.
func labelInLeaf(label, scanLabel string, extra []string) bool {
	if label == scanLabel {
		return true
	}
	for _, l := range extra {
		if l == label {
			return true
		}
	}
	return false
}
