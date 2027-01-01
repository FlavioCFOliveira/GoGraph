package cypher

import (
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// layoutMemoMaxEntries bounds each site map of a [layoutMemo]. A cached plan
// reaches a fixed number of build sites; a key that is fresh on every execution
// (a node synthesised by a per-execution rewrite) fills the memo to this
// ceiling and is then answered by a fresh snapshot, which is the behaviour that
// preceded the memo.
const layoutMemoMaxEntries = 256

// layoutMemo caches, for one [planCacheEntry], the row-layout snapshots the read
// build takes of its schema (rmp #3097): the [rowSchema] a Filter predicate binds
// against, and the input-schema copy and general-path [rowSchema] a Projection
// binds against. It also caches the binding programs resolved against those
// snapshots (rmp #3098, see [bindProgram]). Without it every execution of a cached plan copied the schema
// map and rebuilt its column walk at each of those sites — 5.9 copies, 765 B per
// execution of an indexed point read (docs/design-plan-pure-separation.md §1).
//
// # Why a cached snapshot is the one the build would take
//
// A snapshot is a pure function of the schema's CONTENT at the site, and a
// stored snapshot is returned only when the live schema has exactly the same
// entries ([sameLayout]); any other content gets a fresh snapshot, as before. The
// memo therefore never has to know which gates shaped the layout. It is used only
// on executions where no reorder or anchor swap fired (see
// [Engine.buildReadPhysical]); content equality is what makes it exact.
//
// The one observable difference is the ORDER of names that share a column in
// the walk (a named path and its first node): [newSchemaWalk] sorts by column with an
// unstable sort over map iteration order, so that order was already arbitrary
// per build; a cached walk fixes one of the orders a fresh build could produce.
//
// # Concurrency
//
// Safe for concurrent use by every execution of the entry. Each key is stored
// at most once (LoadOrStore) and never overwritten or deleted; a stored
// [rowSchema] and its map, and a stored [bindProgram], are never written after
// publication — every consumer of a snapshot or a program only reads it
// (rowBindPlan, the typed predicate parser, the projection fast paths, the
// per-row binding ladder). Executions therefore share only read-only state.
type layoutMemo struct {
	filter    sync.Map // ast.Expression (pointer) -> *rowSchema
	projInput sync.Map // *ir.ProjectionItem -> *rowSchema

	// programs holds the resolved binding programs of the entry's row-binding
	// sites (rmp #3098): site key (a predicate or projection-item pointer) ->
	// *bindProgram. A stored program is immutable and is reused only when
	// [bindProgram.reusableFor] proves the execution would resolve the same one.
	programs sync.Map

	// fusion holds each projection body's fusion decision (rmp #3329): layout key
	// -> *fusionUnionEntry. See [buildOpts.fusionUnion].
	fusion sync.Map

	// bodyNames and idCarriers hold what the build reads from a part of the plan and
	// that no execution changes (rmp #3381), keyed by that part: the [bodyNames] of a
	// body and the id carriers of a plan ([buildOpts.idCarriersOf]). See [planFact];
	// planFactsEntries counts the entries of both.
	bodyNames        sync.Map
	idCarriers       sync.Map
	planFactsEntries atomic.Int64

	entries       atomic.Int64
	progEntries   atomic.Int64
	fusionEntries atomic.Int64
	// counting enables the seven counters below. They exist only so a test can
	// prove the memo is consulted, so production never writes them: a shared
	// atomic add on every execution of a cached plan is a cross-core cache-line
	// write (rmp #3363). Set from [Engine.countMemoHitsForTest] before the entry
	// is published, never written after.
	counting bool
	// fusionHits counts the fusion decisions answered from the memo.
	fusionHits atomic.Int64
	// hits and misses count the layout lookups the memo answered and those it
	// did not; progHits and progMisses do the same for programs.
	hits, misses         atomic.Int64
	progHits, progMisses atomic.Int64
	// progProofs counts the full comparisons of a stored program with what the
	// execution would resolve ([bindProgram.reusableFor]), and factMisses the plan
	// facts derived by a walk of the plan.
	progProofs, factMisses atomic.Int64

	// bindPlanHint is the most [rowBindPlan]s one execution of the entry has made,
	// at most [bindPlanHintMax] (rmp #3345). A build reads it once and carves its
	// plans from one slab of that size instead of allocating each; see
	// [buildOpts.allocBindPlan]. It only sizes an allocation: a build that makes
	// more plans allocates the rest one by one.
	bindPlanHint atomic.Int32

	// dupKeys holds the schema key of an Expand's source-duplicate slot per source
	// variable (rmp #3345): FromVar -> FromVar+"__dup", so an execution does not
	// concatenate it again. dupEntries bounds it at [layoutMemoMaxEntries].
	dupKeys    sync.Map
	dupEntries atomic.Int64
}

// bindPlanHintMax bounds [layoutMemo.bindPlanHint], and with it the slab one
// build allocates up front.
const bindPlanHintMax = 64

// noteBindPlans raises the entry's bind-plan hint to n, clamped to
// [bindPlanHintMax]. A nil memo is a no-op.
func (lm *layoutMemo) noteBindPlans(n int) {
	if lm == nil || n <= 0 {
		return
	}
	n = min(n, bindPlanHintMax)
	for {
		cur := lm.bindPlanHint.Load()
		if int(cur) >= n || lm.bindPlanHint.CompareAndSwap(cur, int32(n)) {
			return
		}
	}
}

// dupKey returns fromVar+"__dup", the schema key of an Expand's source-duplicate
// slot, from the memo when an earlier execution made it. A nil memo, or a full
// one, concatenates afresh.
func (lm *layoutMemo) dupKey(fromVar string) string {
	if lm == nil {
		return fromVar + "__dup"
	}
	if v, ok := lm.dupKeys.Load(fromVar); ok {
		//nolint:forcetypeassert // dupKeys is unexported and only ever stores string
		return v.(string)
	}
	k := fromVar + "__dup"
	if lm.dupEntries.Load() >= layoutMemoMaxEntries {
		return k
	}
	if _, loaded := lm.dupKeys.LoadOrStore(fromVar, k); !loaded {
		lm.dupEntries.Add(1)
	}
	return k
}

// program returns the program stored for key, or nil.
func (lm *layoutMemo) program(key any) *bindProgram {
	v, ok := lm.programs.Load(key)
	if !ok {
		return nil
	}
	//nolint:forcetypeassert // the program map is unexported and only ever stores *bindProgram
	return v.(*bindProgram)
}

// storeProgram stores prog for key when key holds none yet and the ceiling
// allows. A stored program is never overwritten or deleted.
func (lm *layoutMemo) storeProgram(key any, prog *bindProgram) {
	if lm.progEntries.Load() >= layoutMemoMaxEntries {
		return
	}
	if _, loaded := lm.programs.LoadOrStore(key, prog); !loaded {
		lm.progEntries.Add(1)
	}
}

// rowSchemaAt returns a snapshot of schema for the build site (m, key): the
// stored one when its content equals schema, otherwise a fresh one, stored when
// the key is new and the ceiling allows. A nil memo or key always yields a fresh
// snapshot.
func (lm *layoutMemo) rowSchemaAt(m *sync.Map, key any, schema map[string]int) rowSchema {
	if lm == nil || key == nil {
		return newRowSchema(copySchema(schema))
	}
	if v, ok := m.Load(key); ok {
		//nolint:forcetypeassert // the layout memo is unexported and only ever stores *rowSchema
		rs := v.(*rowSchema)
		if sameLayout(rs.cols, schema) {
			if lm.counting {
				lm.hits.Add(1)
			}
			return *rs
		}
		if lm.counting {
			lm.misses.Add(1)
		}
		return newRowSchema(copySchema(schema))
	}
	if lm.counting {
		lm.misses.Add(1)
	}
	rs := newRowSchema(copySchema(schema))
	if lm.entries.Load() >= layoutMemoMaxEntries {
		return rs
	}
	if _, loaded := m.LoadOrStore(key, &rs); !loaded {
		lm.entries.Add(1)
	}
	return rs
}

// sameLayout reports whether a and b hold exactly the same entries.
func sameLayout(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// filterRowSchema is the [rowSchema] a Filter predicate binds against: from the
// entry's layout memo when the build carries one, otherwise a fresh snapshot.
func (b *buildOpts) filterRowSchema(pred any, schema map[string]int) rowSchema {
	if b == nil || b.layoutMemo == nil {
		return newRowSchema(copySchema(schema))
	}
	return b.layoutMemo.rowSchemaAt(&b.layoutMemo.filter, pred, schema)
}

// projInputSchema is the read-only snapshot of a Projection's input schema; key is
// the projection's first item. Its walk is nil when no memo answers: only the items
// of the general path need one, and [rowSchema.withWalk] makes it then.
func (b *buildOpts) projInputSchema(key any, schema map[string]int) rowSchema {
	if b == nil || b.layoutMemo == nil {
		return rowSchema{cols: copySchema(schema)}
	}
	return b.layoutMemo.rowSchemaAt(&b.layoutMemo.projInput, key, schema)
}

// withWalk returns rs with its column walk, made from cols when rs has none.
func (rs rowSchema) withWalk() rowSchema {
	if rs.walk != nil {
		return rs
	}
	return newRowSchema(rs.cols)
}

// planFact returns derive(part), from facts, a map of lm, when an earlier execution
// stored it there (rmp #3381). derive must depend on nothing but the cached plan, and its
// result is shared by every execution, so nothing may change it. A full memo derives
// afresh.
func planFact[T any](lm *layoutMemo, facts *sync.Map, part ir.LogicalPlan, derive func(ir.LogicalPlan) T) T {
	if v, ok := facts.Load(part); ok {
		//nolint:forcetypeassert // each map holds one type of fact
		return v.(T)
	}
	if lm.counting {
		lm.factMisses.Add(1)
	}
	fact := derive(part)
	if lm.planFactsEntries.Load() < layoutMemoMaxEntries {
		if _, loaded := facts.LoadOrStore(part, fact); !loaded {
			lm.planFactsEntries.Add(1)
		}
	}
	return fact
}
