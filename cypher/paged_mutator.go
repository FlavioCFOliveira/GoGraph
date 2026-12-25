package cypher

// paged_mutator.go — the Cypher write surface on the paged engine (sprint 382
// task 3450, catalogue need N67; decisions D1a, D6b, D16a, D19).
//
// # Responsibility
//
// [pagedMutatorAdapter] implements [exec.GraphMutator] over one storage
// transaction of the store-backed graph ([paged.Tx]): every write operator of
// cypher/exec writes through it, and every write is an in-place stamped write
// of the transaction (D1a) with its before-image in the transaction's undo.
// The adapter keeps no undo of its own: a failed statement, a panic and
// Rollback abort the storage transaction ([paged.Tx.Rollback], undo pages and
// CLRs). It does not maintain property indexes (the commit fan-out, task
// 3444), counters (the transaction's count deltas) or statistics (task 3443).
//
// # Node keys
//
// The operators address nodes by string key. On the paged engine the adapter's
// key space has three parts, none of which is a stored user key unless the
// caller supplied one:
//
//   - a canonical id key ([pagedIDKey]) for every node: [pagedMutatorAdapter.ResolveNodeLabel]
//     returns it, so every key a row's node id turns into names the node
//     exactly, with no lookup;
//   - the synthetic keys CREATE and MERGE mint (internal/synthkey prefix):
//     AddNode of one creates the node keyed by it through the transaction's
//     user-key store ([paged.Tx.MergeNode], InternCreated), exactly as the
//     in-memory engine keys every Cypher-created node; a rolled-back
//     transaction's key insert is undone with it. The key is also remembered
//     in a bounded ring ([pagedMintRing]) so the operator call that minted it
//     resolves it without a user-key lookup;
//   - any other string is a user key, resolved and created through the
//     transaction's user-key map ([paged.Tx.NodeID], [paged.Tx.MergeNode]).
//
// # Relationships
//
// A relationship's identity — the handle of the operators' contract — is its
// relationship id (D6b), and its type is fixed when it is created
// ([exec.TypedRelCreator]); the in-memory engine's typing and multiplicity
// calls are accepted as no-ops. Id 0 is reserved in both id spaces (format
// §5.4), so a handle the operators read as "no handle" never names a
// relationship; the per-pair methods act on the pair's first relationship in
// traversal order.
//
// # Creation
//
// CREATE writes a node with its labels and properties, and a relationship
// with its type and properties, as one record version
// ([exec.NodeCreator], [exec.TypedRelCreator]); UNIQUE values are inserted
// after that write (the write-before-index protocol).
//
// # Visibility
//
// The adapter's own reads see every write of the transaction
// ([paged.Tx.Snapshot]). The statement's operators read through
// [pagedStmtSource], which advances the statement's write sequence before the
// first snapshot captured after a write: a cursor opened before a write does
// not see it (Halloween protection), one opened after does (gap analysis
// §13.7).
//
// # Concurrency
//
// A pagedMutatorAdapter is owned by the goroutine running its statement, like
// every [exec.GraphMutator]; only its [pagedStmtSource] is shared with the
// statement's morsel workers.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// errPagedUnknownNode reports a node key the paged write transaction cannot
// resolve to the node it must name: a canonical key of no node, or a freshly
// minted key another node already holds.
var errPagedUnknownNode = errors.New("cypher: node key is not known to the paged write transaction")

// errPagedRelTypeImmutable reports a request to give a relationship a type
// other than the one it was created with: on the paged engine a type is part
// of the relationship record and never changes (D6b).
var errPagedRelTypeImmutable = errors.New("cypher: a relationship's type is fixed when it is created")

// errNotPagedEngine refuses a statement over a graph whose storage backend is
// not the paged engine: the engine reads and writes only through it (D645).
var errNotPagedEngine = errors.New("cypher: the graph's storage backend is not the paged engine")

// pagedGraphOf returns the paged graph backing g, or nil when g is nil or its
// backend is another implementation (none exists in this module).
func pagedGraphOf(g *lpg.Graph[string, float64]) *paged.Graph[string, float64] {
	if g == nil {
		return nil
	}
	pg, _ := g.Backend().(*paged.Graph[string, float64])
	return pg
}

// pagedIDKeyLen is the length of a canonical id key: a zero byte and the id as
// eight big-endian bytes. No synthetic key starts with a zero byte, and the
// paged write surface never hands out a user key, so the forms cannot collide
// inside the adapter's key space.
const pagedIDKeyLen = 9

// pagedIDKey returns the canonical key of node id.
func pagedIDKey(id uint64) string {
	var b [pagedIDKeyLen]byte
	for i := 8; i >= 1; i-- {
		b[i] = byte(id)
		id >>= 8
	}
	return string(b[:])
}

// pagedKeyID decodes a canonical id key; ok is false for any other string.
func pagedKeyID(k string) (uint64, bool) {
	if len(k) != pagedIDKeyLen || k[0] != 0 {
		return 0, false
	}
	var id uint64
	for i := 1; i < pagedIDKeyLen; i++ {
		id = id<<8 | uint64(k[i])
	}
	return id, true
}

// pagedMintRingSize bounds the synthetic keys an adapter remembers. A minted
// key is used only inside the operator call that minted it (CreateNode, Merge,
// MergePattern create every node of one row and then use its key), so the
// window is far wider than any use; a lookup that misses falls back to the
// user-key store, which holds every minted key.
const pagedMintRingSize = 256

// pagedMintRing maps the synthetic keys an adapter minted to the nodes it
// created for them, newest first. It is owned by its adapter.
type pagedMintRing struct {
	keys [pagedMintRingSize]string
	ids  [pagedMintRingSize]uint64
	n    uint64
}

// add records key → id, evicting the oldest entry when the ring is full.
func (r *pagedMintRing) add(key string, id uint64) {
	i := r.n % pagedMintRingSize
	r.keys[i], r.ids[i] = key, id
	r.n++
}

// lookup returns the node minted for key, newest entry first. A nil ring
// holds nothing.
func (r *pagedMintRing) lookup(key string) (uint64, bool) {
	if r == nil {
		return 0, false
	}
	lim := min(r.n, pagedMintRingSize)
	for j := uint64(1); j <= lim; j++ {
		i := (r.n - j) % pagedMintRingSize
		if r.keys[i] == key {
			return r.ids[i], true
		}
	}
	return 0, false
}

// pagedKeyCacheSize is the number of canonical keys an adapter keeps, direct
// mapped by id, so a node a row resolves several times costs one key string.
const pagedKeyCacheSize = 32

// pagedKeyCache is a direct-mapped cache of canonical id keys.
type pagedKeyCache struct {
	ids  [pagedKeyCacheSize]uint64
	keys [pagedKeyCacheSize]string
}

// key returns the canonical key of id, building it on a miss.
func (c *pagedKeyCache) key(id uint64) string {
	i := id % pagedKeyCacheSize
	if k := c.keys[i]; k != "" && c.ids[i] == id {
		return k
	}
	k := pagedIDKey(id)
	c.ids[i], c.keys[i] = id, k
	return k
}

// pagedStmtSource is the read seam ([exec.PagedSource]) of one statement of a
// paged write transaction: the transaction's view ([paged.Tx.View]) whose
// write sequence advances lazily after the statement writes.
//
// Every write of a statement carries the transaction's current cid, and a
// cursor sees an own write only when its cid is below the cid the cursor
// captured. [pagedStmtSource.PagedSnapshot] therefore starts a new cid
// ([paged.Tx.NextStatement]) before handing out the first snapshot after a
// write: a cursor opened after the write sees it, one opened before keeps
// the older cid and does not.
//
// It is safe for concurrent use by the statement's morsel workers; the writes
// that mark it come from the statement's own goroutine.
type pagedStmtSource struct {
	v     *paged.ReadView[string, float64]
	tx    *paged.Tx[string, float64]
	mu    sync.Mutex
	dirty atomic.Bool
	// startCID and ownRels serve the relationships the statement deleted
	// ([pagedStmtSource.deletedRel]).
	startCID uint32
	ownRels  map[uint64]expr.RelationshipValue // guarded by mu
	// first is the first part of a `CALL { … } IN TRANSACTIONS` statement, whose
	// rows this batch reads; nil otherwise.
	first *firstPart
}

// exec.PagedSource contract.
var _ exec.PagedSource = (*pagedStmtSource)(nil)

// init binds s to tx's view.
func (s *pagedStmtSource) init(tx *paged.Tx[string, float64]) {
	s.v, s.tx = tx.View(), tx
	s.dirty.Store(false)
	s.startCID, s.ownRels, s.first = tx.CID(), nil, nil
}

// wrote records that the statement wrote since the last snapshot it handed
// out.
func (s *pagedStmtSource) wrote() { s.dirty.Store(true) }

// PagedKernel implements [exec.PagedSource].
func (s *pagedStmtSource) PagedKernel() *kernel.Kernel { return s.v.PagedKernel() }

// PagedSnapshot implements [exec.PagedSource]: the statement's snapshot, after
// starting a new cid when the statement wrote since the last call. The cid is
// advanced and the flag cleared under mu, so a concurrent caller that finds
// the flag clear reads the advanced cid.
func (s *pagedStmtSource) PagedSnapshot() mvcc.Snapshot {
	if s.dirty.Load() {
		s.mu.Lock()
		if s.dirty.Load() {
			s.tx.NextStatement()
			s.dirty.Store(false)
		}
		s.mu.Unlock()
	}
	return s.v.PagedSnapshot()
}

// PagedTokens implements [exec.PagedSource].
func (s *pagedStmtSource) PagedTokens() *record.TokenStore { return s.v.PagedTokens() }

// PagedCountDeltas implements [exec.PagedSource].
func (s *pagedStmtSource) PagedCountDeltas() *count.TxDeltas { return s.v.PagedCountDeltas() }

// PagedReadFailed implements [exec.PagedSource]: the failure is recorded on the
// view and on the transaction, which then refuses to commit.
func (s *pagedStmtSource) PagedReadFailed(err error) { s.v.PagedReadFailed(err) }

// Err returns the first read failure recorded on the statement's view.
func (s *pagedStmtSource) Err() error { return s.v.Err() }

// pagedTxState is the part of a paged write transaction's state that spans its
// statements: what the commit-time constraint checks need, and the effects to
// publish once it commits.
//
// It is owned by the transaction's goroutine and not safe for concurrent use.
type pagedTxState struct {
	// conGen is the constraint catalogue generation when the transaction
	// started; a constraint added later is re-checked against the entities the
	// transaction wrote ([pagedCommitChecks]).
	conGen uint64
	// nodes and rels are the entities the transaction created or whose labels
	// or properties it wrote, possibly repeated; the commit-time checks sort
	// and deduplicate them.
	nodes []uint64
	rels  []uint64
	// ops counts the transaction's writes in the granularity of a
	// store/txn op — a node or relationship created or deleted, and each
	// label or property written or removed — for the store's per-transaction
	// op cap ([pagedCheckTxnOps]).
	ops int
}

// reset prepares s for a new transaction started at catalogue generation gen.
func (s *pagedTxState) reset(gen uint64) {
	s.conGen = gen
	s.nodes, s.rels = s.nodes[:0], s.rels[:0]
	s.ops = 0
}

// pagedConstraintNames resolves the token ids a paged constraint violation
// carries ([exec.PagedConstraintNames]). It holds only the token store and is
// safe for concurrent use.
type pagedConstraintNames struct{ ts *record.TokenStore }

// TokenName implements [exec.PagedConstraintNames].
func (n pagedConstraintNames) TokenName(e pagedindex.Entity, token uint32) (string, bool) {
	s, ok, err := n.ts.Resolve(context.Background(), pagedTokenKind(e), token)
	if err != nil {
		return "", false
	}
	return s, ok
}

// PropertyKeyName implements [exec.PagedConstraintNames].
func (n pagedConstraintNames) PropertyKeyName(key uint32) (string, bool) {
	s, ok, err := n.ts.Resolve(context.Background(), record.TokenPropKey, key)
	if err != nil {
		return "", false
	}
	return s, ok
}

// pagedMutatorAdapter is the [exec.GraphMutator] of one statement of a paged
// write transaction; see the file comment.
//
// It is NOT safe for concurrent use: one operator tree owns one adapter.
type pagedMutatorAdapter struct {
	eng *Engine
	pg  *paged.Graph[string, float64]
	tx  *paged.Tx[string, float64]
	// ctx bounds every storage call the adapter makes for its statement.
	ctx context.Context //nolint:containedctx // the statement's context, for the GraphMutator methods that take none
	// src is the statement's read seam (see [pagedStmtSource]).
	src pagedStmtSource
	// st is the transaction's cross-statement state: stStore for an
	// autocommit statement, the explicit transaction's own otherwise.
	st      *pagedTxState
	stStore pagedTxState
	// counters is the statement's write effects (#2212), backed inline.
	counters      *exec.QueryCounters
	countersStore exec.QueryCounters
	// countingOff marks a DELETE's internal teardown
	// ([exec.EffectCountingSuppressor]).
	countingOff bool
	// werr is the first failure of a method whose signature returns no error;
	// it fails the statement.
	werr error
	// nowReg, buildScratch and written are the per-statement scaffolding the
	// engine's other write adapters carry inline (rmp #2339, #3222).
	nowReg       nowAwareRegistry
	buildScratch buildScratch
	written      writtenEntities
	// minted is allocated by the first synthetic key the statement mints.
	minted *pagedMintRing
	keys   pagedKeyCache
	// lastRel is the relationship this adapter created last, so the typing
	// call the operators issue after creating it needs no read.
	lastRel struct {
		id  uint64
		typ string
		ok  bool
	}
	// Scratch reused across calls.
	lbl    []uint32
	rels   []uint64
	pprops []paged.Property
}

// Optional capabilities the write operators and the engine assert.
var (
	_ exec.GraphMutator             = (*pagedMutatorAdapter)(nil)
	_ exec.TypedRelCreator          = (*pagedMutatorAdapter)(nil)
	_ exec.NodeCreator              = (*pagedMutatorAdapter)(nil)
	_ exec.EffectCountingSuppressor = (*pagedMutatorAdapter)(nil)
	_ exec.SynthKeyMinter           = (*pagedMutatorAdapter)(nil)
	_ writtenEntitySource           = (*pagedMutatorAdapter)(nil)
)

// newPagedMutator returns the adapter of one statement of tx under ctx. st is
// the transaction's cross-statement state, or nil for an autocommit statement,
// whose state the adapter holds inline. The graph's synthetic-key sequence is
// seeded from the store's durable synthetic-key high-water (D585), not by the
// in-memory engine's scan over every node: on a store larger than RAM that
// scan is a full node-file read, and it cannot see the keys of deleted nodes.
// A minted key is written only after [pagedMutatorAdapter.reserveSynthKey]
// made the high-water cover it, so no key is handed out twice over the
// store's life, restarts and crash recovery included.
func newPagedMutator(ctx context.Context, e *Engine, pg *paged.Graph[string, float64], tx *paged.Tx[string, float64], st *pagedTxState) *pagedMutatorAdapter {
	a := &pagedMutatorAdapter{eng: e, pg: pg, tx: tx, ctx: ctx}
	a.src.init(tx)
	if st == nil {
		a.stStore.reset(pg.Constraints().Generation())
		st = &a.stStore
	}
	a.st = st
	a.counters = &a.countersStore
	e.g.KeySequence().SeedOnce(pg.SynthKeys().HighWater)
	return a
}

// reserveSynthKey makes the store's synthetic-key high-water cover key before
// the key is written (D585). A key whose suffix is not a sequence value
// reserves nothing; a key already covered costs one atomic load.
//
// When a reservation is needed it covers, beyond the key, every block a
// writer has taken so far (the sequence's current value) plus one more block
// per undo stream (D599): each writer then finds its next block already
// covered, so concurrent writers starting blocks share one high-water record
// and one WAL sync instead of paying one each. A reopen skips the unused rest
// of that range, so no value is handed out twice.
func (a *pagedMutatorAdapter) reserveSynthKey(key string) error {
	v, ok := synthkey.Value(key)
	if !ok {
		return nil
	}
	hw := a.pg.SynthKeys()
	if v <= hw.HighWater() {
		return nil
	}
	v = max(v, a.eng.g.KeySequence().Load())
	ahead := uint64(a.pg.Components().Status.Streams()) * record.SynthKeyBlock
	if v <= math.MaxUint64-ahead {
		v += ahead
	} else {
		v = math.MaxUint64
	}
	if err := hw.Reserve(a.ctx, v); err != nil {
		return fmt.Errorf("cypher: reserve synthetic node key: %w", err)
	}
	return nil
}

// names returns the token-name resolver of constraint violations.
func (a *pagedMutatorAdapter) names() pagedConstraintNames {
	return pagedConstraintNames{ts: a.pg.Tokens()}
}

// kernel returns the store's cursor API.
func (a *pagedMutatorAdapter) kernel() *kernel.Kernel { return a.pg.Kernel() }

// fail records err, the failure of a method that cannot return one: on the
// adapter, which fails the statement, and on the statement's view, which
// refuses every later write of the transaction and its commit.
func (a *pagedMutatorAdapter) fail(err error) {
	if err == nil {
		return
	}
	if a.werr == nil {
		a.werr = err
	}
	a.src.PagedReadFailed(err)
}

// readFail records err, a read failure of a method that cannot return one.
func (a *pagedMutatorAdapter) readFail(err error) {
	if err != nil {
		a.src.PagedReadFailed(err)
	}
}

// changedNode records a write to a node that may already be held by a value: the
// value is read again when it is observed (rmp #3222, #3878).
func (a *pagedMutatorAdapter) changedNode(id uint64) {
	a.written.addNode(id)
	a.touchNode(id)
}

// changedRel is changedNode for a relationship.
func (a *pagedMutatorAdapter) changedRel(id uint64) {
	a.written.addRel(id)
	a.touchRel(id)
}

// touchNode records a write to node id: the statement's next snapshot sees it, and
// the commit-time checks consider the node.
func (a *pagedMutatorAdapter) touchNode(id uint64) {
	a.src.wrote()
	if n := len(a.st.nodes); n == 0 || a.st.nodes[n-1] != id {
		a.st.nodes = append(a.st.nodes, id)
	}
}

// touchRel records a write to relationship id (see touchNode).
func (a *pagedMutatorAdapter) touchRel(id uint64) {
	a.src.wrote()
	if n := len(a.st.rels); n == 0 || a.st.rels[n-1] != id {
		a.st.rels = append(a.st.rels, id)
	}
}

// Effect counters (#2212): each attempt counts on its own adapter, so an
// aborted or re-run attempt reports nothing.

// SuppressEffectCounting implements [exec.EffectCountingSuppressor].
func (a *pagedMutatorAdapter) SuppressEffectCounting(on bool) { a.countingOff = on }

func (a *pagedMutatorAdapter) countPropertySet() {
	if !a.countingOff {
		a.counters.PropertiesSet++
	}
}

func (a *pagedMutatorAdapter) countPropertyRemoved() {
	if !a.countingOff {
		a.counters.PropertiesRemoved++
	}
}

func (a *pagedMutatorAdapter) countLabelAdded() {
	if !a.countingOff {
		a.counters.LabelsAdded++
	}
}

func (a *pagedMutatorAdapter) countLabelRemoved() {
	if !a.countingOff {
		a.counters.LabelsRemoved++
	}
}

// writtenEntities implements [writtenEntitySource].
func (a *pagedMutatorAdapter) writtenEntities() *writtenEntities { return &a.written }

// readSource implements [writtenEntitySource].
func (a *pagedMutatorAdapter) readSource() exec.PagedSource { return &a.src }

// ─── node keys ──────────────────────────────────────────────────────────────

// nodeOf resolves a node key of the adapter's key space (see the file
// comment). ok is false for a key that names no node; a canonical key is
// decoded without checking that its node exists.
func (a *pagedMutatorAdapter) nodeOf(n string) (uint64, bool, error) {
	if id, ok := pagedKeyID(n); ok {
		return id, true, nil
	}
	if id, ok := a.minted.lookup(n); ok {
		return id, true, nil
	}
	id, ok, err := a.tx.NodeID(a.ctx, n)
	if err != nil {
		return 0, false, fmt.Errorf("cypher: resolve node key: %w", err)
	}
	return id, ok, nil
}

// lookupNode is nodeOf for the methods that cannot return an error: a failed
// lookup is recorded as a read failure and reported as unknown.
func (a *pagedMutatorAdapter) lookupNode(n string) (uint64, bool) {
	id, ok, err := a.nodeOf(n)
	if err != nil {
		a.readFail(err)
		return 0, false
	}
	return id, ok
}

// ensureNode resolves n for a method whose contract inserts n when absent:
// a user key is created (and counted) when no node has it; a canonical or
// synthetic key must name a node already.
func (a *pagedMutatorAdapter) ensureNode(n string) (uint64, error) {
	id, ok, err := a.nodeOf(n)
	if err != nil {
		return 0, err
	}
	if ok {
		return id, nil
	}
	if _, canonical := pagedKeyID(n); canonical {
		return 0, errPagedUnknownNode
	}
	gid, err := a.AddNode(n)
	return uint64(gid), err
}

// ResolveNodeID implements [exec.GraphMutator].
func (a *pagedMutatorAdapter) ResolveNodeID(n string) (graph.NodeID, bool) {
	id, ok := a.lookupNode(n)
	return graph.NodeID(id), ok
}

// ResolveNodeLabel implements [exec.GraphMutator]: the node's canonical key.
// Every id resolves; whether the node exists is the caller's next read.
func (a *pagedMutatorAdapter) ResolveNodeLabel(id graph.NodeID) (string, bool) {
	return a.keys.key(uint64(id)), true
}

// KeySequence implements [exec.GraphMutator].
func (a *pagedMutatorAdapter) KeySequence() *lpg.KeySequence { return a.eng.g.KeySequence() }

// NextSynthKeyValue implements [exec.SynthKeyMinter]: the next value of the
// block of the transaction's undo stream (paged.Tx.NextSynthKeyValue, D599).
func (a *pagedMutatorAdapter) NextSynthKeyValue() (uint64, bool) {
	v, err := a.tx.NextSynthKeyValue(a.ctx, a.eng.g.KeySequence())
	return v, err == nil
}

// WalkNodeIDs implements [exec.GraphMutator]: one kernel node scan at the
// statement's snapshot. The cursor holds no latch between rows, so fn may call
// back into the adapter.
func (a *pagedMutatorAdapter) WalkNodeIDs(fn func(graph.NodeID) bool) {
	pagedWalkNodeIDs(&a.src, fn)
}

// ─── node reads (every own write visible) ──────────────────────────────────

// nodeExists reports whether node id exists as the transaction sees it. It
// reads the node's slot, never its body (kernel.Kernel.NodeExists).
func (a *pagedMutatorAdapter) nodeExists(id uint64) (bool, error) {
	ok, err := a.kernel().NodeExists(a.ctx, a.tx.Snapshot(), id)
	if err != nil {
		return false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	return ok, nil
}

// nodeLabelTokens returns the label tokens of node id, reusing a.lbl.
func (a *pagedMutatorAdapter) nodeLabelTokens(id uint64) ([]uint32, bool, error) {
	toks, ok, err := pagedNodeLabelTokens(a.ctx, a.kernel(), a.tx.Snapshot(), id, a.lbl[:0])
	a.lbl = toks
	return toks, ok, err
}

// nodeState reads node id's label names and/or property map.
func (a *pagedMutatorAdapter) nodeState(id uint64, wantLabels, wantProps bool) (labels []string, props map[string]lpg.PropertyValue, ok bool, err error) {
	k := a.kernel()
	nc := k.NodeCursor()
	defer nc.Close()
	ok, err = nc.Single(a.ctx, a.tx.Snapshot(), id)
	if err != nil || !ok {
		if err != nil {
			err = fmt.Errorf("cypher: paged read of node %d: %w", id, err)
		}
		return nil, nil, false, err
	}
	ts := a.pg.Tokens()
	if wantLabels && nc.LabelCount() > 0 {
		toks, lerr := nc.Labels(a.lbl[:0])
		a.lbl = toks
		if lerr != nil {
			return nil, nil, false, fmt.Errorf("cypher: paged labels of node %d: %w", id, lerr)
		}
		labels = make([]string, 0, len(toks))
		for _, t := range toks {
			name, named, rerr := ts.Resolve(a.ctx, record.TokenLabel, t)
			if rerr != nil {
				return nil, nil, false, fmt.Errorf("cypher: resolve label token %d: %w", t, rerr)
			}
			if named {
				labels = append(labels, name)
			}
		}
	}
	if wantProps {
		pc := k.PropertyCursor()
		defer pc.Close()
		if perr := nc.Properties(pc); perr != nil {
			return nil, nil, false, fmt.Errorf("cypher: paged properties of node %d: %w", id, perr)
		}
		if props, err = pagedPropMap(a.ctx, ts, pc); err != nil {
			return nil, nil, false, fmt.Errorf("cypher: paged properties of node %d: %w", id, err)
		}
	}
	return labels, props, true, nil
}

// NodeProperties implements [exec.GraphMutator]: n's properties as the
// transaction sees them.
func (a *pagedMutatorAdapter) NodeProperties(n string) map[string]lpg.PropertyValue {
	id, ok := a.lookupNode(n)
	if !ok {
		return nil
	}
	_, props, _, err := a.nodeState(id, false, true)
	a.readFail(err)
	return props
}

// NodeLabels implements [exec.GraphMutator].
func (a *pagedMutatorAdapter) NodeLabels(n string) []string {
	id, ok := a.lookupNode(n)
	if !ok {
		return nil
	}
	labels, _, _, err := a.nodeState(id, true, false)
	a.readFail(err)
	return labels
}

// NodePropertiesInTx, NodeLabelsInTx, HasNodeLabelInTx and NodePropertyInTx are
// the transaction-visible readers cypher/exec asserts (rmp #2352, #2943). The
// adapter's plain readers already read as the transaction sees, so these are
// the same reads.

// NodePropertiesInTx returns n's properties as the transaction sees them.
func (a *pagedMutatorAdapter) NodePropertiesInTx(n string) map[string]lpg.PropertyValue {
	return a.NodeProperties(n)
}

// NodeLabelsInTx returns n's labels as the transaction sees them.
func (a *pagedMutatorAdapter) NodeLabelsInTx(n string) []string { return a.NodeLabels(n) }

// HasNodeLabelInTx reports whether n carries label as the transaction sees it.
func (a *pagedMutatorAdapter) HasNodeLabelInTx(n, label string) bool {
	id, ok := a.lookupNode(n)
	if !ok {
		return false
	}
	tok, found, err := a.pg.Tokens().Lookup(a.ctx, record.TokenLabel, label)
	if err != nil || !found {
		a.readFail(err)
		return false
	}
	toks, exists, err := a.nodeLabelTokens(id)
	if err != nil {
		a.readFail(err)
		return false
	}
	return exists && slices.Contains(toks, tok)
}

// NodePropertyInTx returns n's value for key as the transaction sees it.
func (a *pagedMutatorAdapter) NodePropertyInTx(n, key string) (lpg.PropertyValue, bool) {
	id, ok := a.lookupNode(n)
	if !ok {
		return lpg.PropertyValue{}, false
	}
	tok, found, err := a.pg.Tokens().Lookup(a.ctx, record.TokenPropKey, key)
	if err != nil || !found {
		a.readFail(err)
		return lpg.PropertyValue{}, false
	}
	v, has, err := pagedEntityProp(a.ctx, a.kernel(), a.tx.Snapshot(), pagedindex.EntityNode, id, tok)
	if err != nil {
		a.readFail(err)
		return lpg.PropertyValue{}, false
	}
	return v, has
}

// IsTombstoned implements [exec.GraphMutator]: whether id names no node as the
// transaction sees it.
func (a *pagedMutatorAdapter) IsTombstoned(id graph.NodeID) bool {
	ok, err := a.nodeExists(uint64(id))
	if err != nil {
		a.readFail(err)
		return false
	}
	return !ok
}

// ─── node writes ────────────────────────────────────────────────────────────
//
// A property or label write to a node this transaction has deleted does nothing, as one
// to a deleted relationship (cypher/exec/rel_instance.go; rmp #3913). The kernel rules on
// the claim first, so a node that another transaction deleted is still a serialization
// conflict. A relationship cannot be created at a deleted node: that stays an error.

// AddNode implements [exec.GraphMutator]: a synthetic key creates the node
// keyed by it, a user key interns (or revives) the keyed node, and a
// canonical key names an existing node.
func (a *pagedMutatorAdapter) AddNode(n string) (graph.NodeID, error) {
	if id, ok := pagedKeyID(n); ok {
		exists, err := a.nodeExists(id)
		if err != nil {
			return 0, err
		}
		if !exists {
			return 0, fmt.Errorf("cypher: %w: %d", paged.ErrNodeNotFound, id)
		}
		return graph.NodeID(id), nil
	}
	if strings.HasPrefix(n, synthkey.Prefix) {
		if id, ok := a.minted.lookup(n); ok {
			return graph.NodeID(id), nil
		}
		// The minted key becomes the node's user key, as on the in-memory
		// engine (graph/io exporters address nodes by key, task 3459). The
		// user-key insert is a write of the transaction, so an abort removes
		// it with the node.
		if err := a.reserveSynthKey(n); err != nil {
			return 0, err
		}
		id, created, err := a.tx.MergeNode(a.ctx, n)
		if err != nil {
			return 0, err
		}
		if !created {
			// mintNodeKey probed the key free; a node already holding it is a
			// key written outside the sequence, never taken over.
			return 0, fmt.Errorf("%w: synthetic key already held by node %d", errPagedUnknownNode, id)
		}
		if a.minted == nil {
			a.minted = &pagedMintRing{}
		}
		a.minted.add(n, id)
		a.counters.NodesCreated++
		a.st.ops++
		a.touchNode(id)
		return graph.NodeID(id), nil
	}
	id, created, err := a.tx.MergeNode(a.ctx, n)
	if err != nil {
		return 0, err
	}
	if created {
		a.counters.NodesCreated++
		a.st.ops++
		a.touchNode(id)
	}
	return graph.NodeID(id), nil
}

// AddNodeWith implements [exec.NodeCreator]. A synthetic key the statement has
// not used yet creates the node keyed by it with its labels and properties as
// one record version ([paged.Tx.CreateKeyedNode], which also inserts the
// node's values into its labels' indexes and UNIQUE constraints, task 3444).
// The effect counters are
// those of the calls it replaces: one node created, one label added per
// distinct label, one property set per entry. Any other key takes the
// sequential route: AddNode, SetNodeLabel per label, SetNodeProperty per
// entry.
func (a *pagedMutatorAdapter) AddNodeWith(key string, labels []string, props []exec.PropEntry) (graph.NodeID, error) {
	if _, used := a.minted.lookup(key); used || !strings.HasPrefix(key, synthkey.Prefix) {
		return a.addNodeSequential(key, labels, props)
	}
	for _, l := range labels {
		if err := lpg.CheckToken("node label", l); err != nil {
			return 0, err
		}
	}
	for i := range props {
		if err := lpg.CheckToken("node property key", props[i].Key); err != nil {
			return 0, err
		}
	}
	if err := a.reserveSynthKey(key); err != nil {
		return 0, err
	}
	ps := a.storageProps(props)
	id, created, err := a.tx.CreateKeyedNode(a.ctx, key, labels, ps)
	clear(ps)
	if err != nil {
		return 0, exec.FromPagedConstraintError(err, a.names())
	}
	if !created {
		// mintNodeKey probed the key free; a node already holding it is a key
		// written outside the sequence, never taken over.
		return 0, fmt.Errorf("%w: synthetic key already held by node %d", errPagedUnknownNode, id)
	}
	if a.minted == nil {
		a.minted = &pagedMintRing{}
	}
	a.minted.add(key, id)
	a.counters.NodesCreated++
	a.st.ops += 1 + len(labels) + len(props)
	for i, l := range labels {
		if !slices.Contains(labels[:i], l) {
			a.countLabelAdded()
		}
	}
	for range props {
		a.countPropertySet()
	}
	a.touchNode(id)
	a.recordStatsCreate(id, props)
	return graph.NodeID(id), nil
}

// addNodeSequential is AddNodeWith's route for a key that is not a fresh
// synthetic key: the calls the one-write creation replaces, in order.
func (a *pagedMutatorAdapter) addNodeSequential(key string, labels []string, props []exec.PropEntry) (graph.NodeID, error) {
	id, err := a.AddNode(key)
	if err != nil {
		return 0, err
	}
	for _, l := range labels {
		if err := a.SetNodeLabel(key, l); err != nil {
			return 0, err
		}
	}
	for i := range props {
		if err := a.SetNodeProperty(key, props[i].Key, props[i].Value); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// SetNodeLabel implements [exec.GraphMutator]. A label the node gains puts the
// node under that label's indexes and UNIQUE constraints: [paged.Tx.AddLabel]
// inserts its values after the record write (the write-before-index
// protocol).
func (a *pagedMutatorAdapter) SetNodeLabel(n, label string) error {
	if err := lpg.CheckToken("node label", label); err != nil {
		return err
	}
	id, err := a.ensureNode(n)
	if err != nil {
		return err
	}
	added, err := a.tx.AddLabel(a.ctx, id, label)
	if errors.Is(err, paged.ErrNodeDeleted) {
		return nil
	}
	if err != nil {
		return exec.FromPagedConstraintError(err, a.names())
	}
	if !added {
		return nil
	}
	a.countLabelAdded()
	a.st.ops++
	a.changedNode(id)
	return nil
}

// SetNodeLabels implements [exec.ListWriter]; see SetNodeLabel.
func (a *pagedMutatorAdapter) SetNodeLabels(n string, labels []string) error {
	for _, l := range labels {
		if err := lpg.CheckToken("node label", l); err != nil {
			return err
		}
	}
	id, err := a.ensureNode(n)
	if err != nil {
		return err
	}
	added, err := a.tx.AddLabels(a.ctx, id, labels)
	if errors.Is(err, paged.ErrNodeDeleted) {
		return nil
	}
	if err != nil {
		return exec.FromPagedConstraintError(err, a.names())
	}
	if added == 0 {
		return nil
	}
	for range added {
		a.countLabelAdded()
	}
	a.st.ops += added
	a.changedNode(id)
	return nil
}

// RemoveNodeLabel implements [exec.GraphMutator]. During a DELETE's teardown
// (counting suppressed) it writes nothing: the node's delete stamp, written
// next by RemoveNode, retires its labels with it.
func (a *pagedMutatorAdapter) RemoveNodeLabel(n, label string) error {
	if err := lpg.CheckToken("node label", label); err != nil {
		return err
	}
	if a.countingOff {
		return nil
	}
	id, ok, err := a.nodeOf(n)
	if err != nil || !ok {
		return err
	}
	removed, err := a.tx.RemoveLabel(a.ctx, id, label)
	if errors.Is(err, paged.ErrNodeDeleted) {
		return nil
	}
	if err != nil {
		return err
	}
	if removed {
		a.countLabelRemoved()
		a.st.ops++
		a.changedNode(id)
	}
	return nil
}

// RemoveNodeLabels implements [exec.ListWriter]; see RemoveNodeLabel.
func (a *pagedMutatorAdapter) RemoveNodeLabels(n string, labels []string) error {
	for _, l := range labels {
		if err := lpg.CheckToken("node label", l); err != nil {
			return err
		}
	}
	if a.countingOff {
		return nil
	}
	id, ok, err := a.nodeOf(n)
	if err != nil || !ok {
		return err
	}
	removed, err := a.tx.RemoveLabels(a.ctx, id, labels)
	if errors.Is(err, paged.ErrNodeDeleted) {
		return nil
	}
	if err != nil || removed == 0 {
		return err
	}
	for range removed {
		a.countLabelRemoved()
	}
	a.st.ops += removed
	a.changedNode(id)
	return nil
}

// RemoveNode implements [exec.GraphMutator]: the node's delete stamp. A node
// the transaction does not see is left alone; any other failure fails the
// statement.
func (a *pagedMutatorAdapter) RemoveNode(n string) {
	id, ok := a.lookupNode(n)
	if !ok {
		return
	}
	exists, err := a.nodeExists(id)
	if err != nil {
		a.fail(err)
		return
	}
	if !exists {
		return
	}
	a.recordStatsDelete(id)
	if err := a.tx.DeleteNode(a.ctx, id); err != nil {
		if errors.Is(err, paged.ErrNodeNotFound) {
			return
		}
		a.fail(err)
		return
	}
	a.counters.NodesDeleted++
	a.st.ops++
	a.src.wrote()
	a.written.addNode(id)
}

// SetNodeProperty implements [exec.GraphMutator].
func (a *pagedMutatorAdapter) SetNodeProperty(n, key string, value lpg.PropertyValue) error {
	if err := lpg.CheckToken("node property key", key); err != nil {
		return err
	}
	id, err := a.ensureNode(n)
	if err != nil {
		return err
	}
	// Statistics staleness (FINDING 5777): whether a value is replaced is read
	// before the write, and only when a statistic tracks key.
	st, tracked := a.statsTarget(key)
	hadPrev := tracked && a.hadValue(st, id)
	if err := a.tx.SetNodeProperty(a.ctx, id, key, value); err != nil {
		if errors.Is(err, paged.ErrNodeDeleted) {
			return nil
		}
		return exec.FromPagedConstraintError(err, a.names())
	}
	a.st.ops++
	a.countPropertySet()
	a.changedNode(id)
	if tracked {
		a.recordStatsWrite(st, id, hadPrev)
	}
	return nil
}

// UniqueProperties implements [exec.ListWriter]. Without a UNIQUE constraint it is one
// atomic load.
func (a *pagedMutatorAdapter) UniqueProperties(labels []string) (keys []string, err error) {
	c := a.pg.Components().Constraints
	if !c.AnyUnique() {
		return nil, nil
	}
	ts := a.pg.Tokens()
	var of []*pagedindex.Constraint
	if labels == nil {
		of = c.Since(0, nil)
	}
	for _, l := range labels {
		tok, found, err := ts.Lookup(a.ctx, record.TokenLabel, l)
		if err != nil {
			return nil, fmt.Errorf("cypher: label token of %q: %w", l, err)
		}
		if found { // else no constraint names it
			of = append(of, c.For(pagedindex.EntityNode, tok)...)
		}
	}
	for _, k := range of {
		if k.Index == nil {
			continue // not UNIQUE
		}
		key, named, err := ts.Resolve(a.ctx, record.TokenPropKey, k.PropKey)
		if err != nil {
			return nil, fmt.Errorf("cypher: property key token %d: %w", k.PropKey, err)
		}
		if named {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

// EditNodeProperties implements [exec.ListWriter]; see SetNodeProperty and DelNodeProperty.
func (a *pagedMutatorAdapter) EditNodeProperties(n string, e *exec.PropsEdit) error {
	if err := checkEditKeys("node property key", e); err != nil {
		return err
	}
	var id uint64
	var err error
	if len(e.Set) > 0 {
		if id, err = a.ensureNode(n); err != nil {
			return err
		}
	} else {
		var ok bool
		if id, ok, err = a.nodeOf(n); err != nil || !ok {
			return err
		}
	}
	stats := a.editStats(id, e)
	had, removed, err := a.tx.EditNodeProperties(a.ctx, id, a.storageEdit(e))
	clear(a.pprops)
	if errors.Is(err, paged.ErrNodeDeleted) {
		return nil
	}
	if err != nil {
		return exec.FromPagedConstraintError(err, a.names())
	}
	if a.countEdit(e, had, removed) {
		a.changedNode(id)
	}
	for i := range stats {
		a.recordStatsWrite(stats[i].st, id, stats[i].hadPrev)
	}
	return nil
}

// statsWrite is one write a statistic tracks: hadPrev says that a value went.
type statsWrite struct {
	st      pagedStatsTarget
	hadPrev bool
}

// editStats returns the writes of e to node id that a statistic tracks. It is called
// before them: whether a value goes is read from the node as it is.
func (a *pagedMutatorAdapter) editStats(id uint64, e *exec.PropsEdit) (writes []statsWrite) {
	if c := a.eng.statsCollector.Load(); c == nil || !c.Tracking() {
		return nil
	}
	set := make(map[string]struct{}, len(e.Set))
	add := func(key string, isSet bool) {
		if st, tracked := a.statsTarget(key); tracked {
			if had := a.hadValue(st, id); had || isSet {
				writes = append(writes, statsWrite{st, had})
			}
		}
	}
	for i := range e.Set {
		if _, twice := set[e.Set[i].Key]; !twice {
			set[e.Set[i].Key] = struct{}{}
			add(e.Set[i].Key, true)
		}
	}
	gone := e.Remove
	if e.Replace {
		_, props, _, err := a.nodeState(id, false, true)
		a.readFail(err)
		gone = slices.Collect(maps.Keys(props))
	}
	for _, key := range gone {
		if _, ok := set[key]; !ok {
			add(key, false)
		}
	}
	return writes
}

// checkEditKeys is [lpg.CheckToken] for every key of e.
func checkEditKeys(what string, e *exec.PropsEdit) error {
	for i := range e.Set {
		if err := lpg.CheckToken(what, e.Set[i].Key); err != nil {
			return err
		}
	}
	for _, key := range e.Remove {
		if err := lpg.CheckToken(what, key); err != nil {
			return err
		}
	}
	return nil
}

// storageEdit returns e for the store. Its properties are in the buffer of a.
func (a *pagedMutatorAdapter) storageEdit(e *exec.PropsEdit) paged.PropEdit {
	return paged.PropEdit{Set: a.storageProps(e.Set), Remove: e.Remove, Replace: e.Replace}
}

// countEdit counts the effects of e, and reports whether it had one: had of the properties
// it set had a value before, and removed are gone.
func (a *pagedMutatorAdapter) countEdit(e *exec.PropsEdit, had, removed int) bool {
	if e.Replace && e.CountReplaced {
		removed += had
	}
	a.st.ops += len(e.Set) + removed
	for range e.Set {
		a.countPropertySet()
	}
	for range removed {
		a.countPropertyRemoved()
	}
	return len(e.Set)+removed > 0
}

// DelNodeProperty implements [exec.GraphMutator]. A NOT NULL constraint is not
// checked here: it holds on the transaction's final state, checked at commit
// ([pagedCommitChecks] over the touched nodes), so a later clause of the same
// transaction may still remove the constrained label or set the property again
// (REMOVE n.email REMOVE n:Acct). During a DELETE's teardown it writes nothing
// (see RemoveNodeLabel).
func (a *pagedMutatorAdapter) DelNodeProperty(n, key string) error {
	if err := lpg.CheckToken("node property key", key); err != nil {
		return err
	}
	if a.countingOff {
		return nil
	}
	id, ok, err := a.nodeOf(n)
	if err != nil || !ok {
		return err
	}
	present, err := a.tx.RemoveNodeProperty(a.ctx, id, key)
	if errors.Is(err, paged.ErrNodeDeleted) {
		return nil
	}
	if err != nil {
		return err
	}
	if present {
		a.st.ops++
		a.countPropertyRemoved()
		a.changedNode(id)
		if st, tracked := a.statsTarget(key); tracked {
			a.recordStatsWrite(st, id, true) // a removed value (FINDING 5777)
		}
	}
	return nil
}

// ─── constraints at the write ───────────────────────────────────────────────

// pagedInsertUnique is the UNIQUE insert of tx ([paged.Tx.InsertUnique]),
// a violation rendered as the engine's constraint error. A conflict with a
// transaction still in flight is returned as it is (retriable).
func pagedInsertUnique(ctx context.Context, tx *paged.Tx[string, float64], k *pagedindex.Constraint, v lpg.PropertyValue, id uint64, names pagedConstraintNames) error {
	if err := tx.InsertUnique(ctx, k, v, id); err != nil {
		return exec.FromPagedConstraintError(err, names)
	}
	return nil
}

// ─── relationship reads ─────────────────────────────────────────────────────

// pairRel returns the relationship of the stored pair (s, d) the per-pair
// surface acts on: the pair's first relationship in traversal order (see the
// file comment).
func (a *pagedMutatorAdapter) pairRel(s, d uint64) (uint64, bool, error) {
	cur := a.kernel().RelTraversalCursor()
	defer cur.Close()
	cur.InitInto(a.ctx, a.tx.Snapshot(), s, record.Outgoing, nil, d)
	for cur.Next() {
		if cur.Source() == s && cur.Target() == d {
			return cur.RelID(), true, nil
		}
	}
	if err := cur.Err(); err != nil {
		return 0, false, fmt.Errorf("cypher: paged relationships %d->%d: %w", s, d, err)
	}
	return 0, false, nil
}

// pairOf resolves both keys of a pair; ok is false when either is unknown.
func (a *pagedMutatorAdapter) pairOf(src, dst string) (s, d uint64, ok bool) {
	s, sok := a.lookupNode(src)
	d, dok := a.lookupNode(dst)
	return s, d, sok && dok
}

// pairRelOf is pairRel over keys, for the methods that cannot return an error.
func (a *pagedMutatorAdapter) pairRelOf(src, dst string) (uint64, bool) {
	s, d, ok := a.pairOf(src, dst)
	if !ok {
		return 0, false
	}
	id, found, err := a.pairRel(s, d)
	if err != nil {
		a.readFail(err)
		return 0, false
	}
	return id, found
}

// relStored reports whether relationship id exists as the transaction sees it
// and is stored from the node keyed src to the node keyed dst, and returns its
// type token.
func (a *pagedMutatorAdapter) relStored(src, dst string, id uint64) (typ uint32, ok bool) {
	s, d, known := a.pairOf(src, dst)
	if !known {
		return 0, false
	}
	rs, rd, t, exists, err := pagedRelInfo(a.ctx, a.kernel(), a.tx.Snapshot(), id)
	if err != nil {
		a.readFail(err)
		return 0, false
	}
	return t, exists && rs == s && rd == d
}

// relTypeName resolves a relationship-type token, recording a read failure.
func (a *pagedMutatorAdapter) relTypeName(t uint32) (string, bool) {
	name, ok, err := a.pg.Tokens().Resolve(a.ctx, record.TokenRelType, t)
	if err != nil {
		a.readFail(fmt.Errorf("cypher: resolve relationship type token %d: %w", t, err))
		return "", false
	}
	return name, ok
}

// relProps reads relationship id's properties as the transaction sees them.
func (a *pagedMutatorAdapter) relProps(id uint64) map[string]lpg.PropertyValue {
	k := a.kernel()
	rc := k.RelCursor()
	defer rc.Close()
	ok, err := rc.Single(a.ctx, a.tx.Snapshot(), id)
	if err != nil || !ok {
		if err != nil {
			a.readFail(fmt.Errorf("cypher: paged read of relationship %d: %w", id, err))
		}
		return nil
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	if err := rc.Properties(pc); err != nil {
		a.readFail(fmt.Errorf("cypher: paged properties of relationship %d: %w", id, err))
		return nil
	}
	props, err := pagedPropMap(a.ctx, a.pg.Tokens(), pc)
	if err != nil {
		a.readFail(fmt.Errorf("cypher: paged properties of relationship %d: %w", id, err))
		return nil
	}
	return props
}

// HasEdge implements [exec.GraphMutator]: whether a relationship is stored from
// src to dst.
func (a *pagedMutatorAdapter) HasEdge(src, dst string) bool {
	_, ok := a.pairRelOf(src, dst)
	return ok
}

// EdgeHandles implements [exec.GraphMutator]: the ids of the relationships
// stored from src to dst, in traversal order.
func (a *pagedMutatorAdapter) EdgeHandles(src, dst string, buf []uint64) []uint64 {
	s, d, ok := a.pairOf(src, dst)
	if !ok {
		return buf
	}
	cur := a.kernel().RelTraversalCursor()
	defer cur.Close()
	cur.InitInto(a.ctx, a.tx.Snapshot(), s, record.Outgoing, nil, d)
	for cur.Next() {
		if cur.Source() == s && cur.Target() == d {
			buf = append(buf, cur.RelID())
		}
	}
	if err := cur.Err(); err != nil {
		a.readFail(fmt.Errorf("cypher: paged relationships %d->%d: %w", s, d, err))
	}
	return buf
}

// FirstEdgeHandle implements [exec.GraphMutator]: the first relationship stored
// from src to dst (its id, never 0: id 0 is reserved).
func (a *pagedMutatorAdapter) FirstEdgeHandle(src, dst string) (uint64, bool) {
	s, d, ok := a.pairOf(src, dst)
	if !ok {
		return 0, false
	}
	id, found, err := a.pairRel(s, d)
	if err != nil {
		a.readFail(err)
		return 0, false
	}
	return id, found
}

// HasEdgeHandle implements [exec.GraphMutator]: whether relationship handle is
// stored from src to dst.
func (a *pagedMutatorAdapter) HasEdgeHandle(src, dst string, handle uint64) bool {
	_, ok := a.relStored(src, dst, handle)
	return ok
}

// EdgeLabelsByHandle implements [exec.GraphMutator]: the type of relationship
// handle when it is stored from src to dst.
func (a *pagedMutatorAdapter) EdgeLabelsByHandle(src, dst string, handle uint64) []string {
	labels, _ := a.EdgeSlotTypesByHandle(src, dst, handle)
	return labels
}

// EdgeSlotTypesByHandle implements the relationship-slot type reader
// cypher/exec asserts (rmp #3356).
func (a *pagedMutatorAdapter) EdgeSlotTypesByHandle(src, dst string, handle uint64) ([]string, bool) {
	t, ok := a.relStored(src, dst, handle)
	if !ok {
		return nil, false
	}
	name, named := a.relTypeName(t)
	if !named {
		return nil, true
	}
	return []string{name}, true
}

// EdgePropertiesByHandle implements [exec.GraphMutator]: the properties of
// relationship handle when it is stored from src to dst, else nil.
func (a *pagedMutatorAdapter) EdgePropertiesByHandle(src, dst string, handle uint64) map[string]lpg.PropertyValue {
	if _, ok := a.relStored(src, dst, handle); !ok {
		return nil
	}
	return a.relProps(handle)
}

// EdgePropertiesByHandleInTx is EdgePropertiesByHandle: the adapter reads as
// the transaction sees (rmp #2943).
func (a *pagedMutatorAdapter) EdgePropertiesByHandleInTx(src, dst string, handle uint64) map[string]lpg.PropertyValue {
	return a.EdgePropertiesByHandle(src, dst, handle)
}

// EdgeProperties implements [exec.GraphMutator]: the per-pair surface's
// relationship's properties (see pairRel).
func (a *pagedMutatorAdapter) EdgeProperties(src, dst string) map[string]lpg.PropertyValue {
	id, ok := a.pairRelOf(src, dst)
	if !ok {
		return nil
	}
	return a.relProps(id)
}

// EdgeLabels implements [exec.GraphMutator]: the per-pair surface's
// relationship's type (see pairRel).
func (a *pagedMutatorAdapter) EdgeLabels(src, dst string) []string {
	id, ok := a.pairRelOf(src, dst)
	if !ok {
		return nil
	}
	_, _, t, exists, err := pagedRelInfo(a.ctx, a.kernel(), a.tx.Snapshot(), id)
	if err != nil || !exists {
		a.readFail(err)
		return nil
	}
	name, named := a.relTypeName(t)
	if !named {
		return nil
	}
	return []string{name}
}

// EdgeLabelsAt and EdgePropertiesAt implement [exec.GraphMutator]: the paged
// engine keeps no per-CREATE instance index; a relationship is its record.
func (a *pagedMutatorAdapter) EdgeLabelsAt(string, string, int64) []string { return nil }

// EdgePropertiesAt implements [exec.GraphMutator]; see EdgeLabelsAt.
func (a *pagedMutatorAdapter) EdgePropertiesAt(string, string, int64) map[string]lpg.PropertyValue {
	return nil
}

// EdgeCreateCount implements [exec.GraphMutator]: no CREATE multiplicity is
// kept; MERGE counts the relationships themselves ([pagedMutatorAdapter.EdgeHandles]).
func (a *pagedMutatorAdapter) EdgeCreateCount(string, string) int64 { return 0 }

// IncEdgeCreateCount implements [exec.GraphMutator]; see EdgeCreateCount.
func (a *pagedMutatorAdapter) IncEdgeCreateCount(string, string) int64 { return 0 }

// DecEdgeCreateCount implements [exec.GraphMutator]; see EdgeCreateCount.
func (a *pagedMutatorAdapter) DecEdgeCreateCount(string, string) {}

// OutNeighbours implements [exec.GraphMutator]: one key per relationship
// stored from n (self-loops included), as the transaction sees them.
func (a *pagedMutatorAdapter) OutNeighbours(n string) []string {
	return a.neighbours(n, record.Outgoing, false)
}

// InNeighbours implements [exec.GraphMutator]: one source key per incoming
// relationship of n, self-loops excluded.
func (a *pagedMutatorAdapter) InNeighbours(n string) []string {
	return a.neighbours(n, record.Incoming, true)
}

// InNeighboursInTx is InNeighbours (rmp #2884, #2988).
func (a *pagedMutatorAdapter) InNeighboursInTx(n string) []string { return a.InNeighbours(n) }

// HasInNeighbourInTx reports whether n has an incoming relationship other than
// a self-loop.
func (a *pagedMutatorAdapter) HasInNeighbourInTx(n string) bool {
	return a.degree(n, record.Incoming, true, true) > 0
}

// OutDegree implements [exec.GraphMutator]: the relationships stored from n,
// self-loops included.
func (a *pagedMutatorAdapter) OutDegree(n string) int {
	return a.degree(n, record.Outgoing, false, false)
}

// OutDegreeInTx is OutDegree (rmp #2884).
func (a *pagedMutatorAdapter) OutDegreeInTx(n string) int { return a.OutDegree(n) }

// neighbours lists the other endpoint's key of each relationship of n in
// direction dir; inOnly keeps only the IN segment (no self-loop).
func (a *pagedMutatorAdapter) neighbours(n string, dir record.Direction, inOnly bool) []string {
	id, ok := a.lookupNode(n)
	if !ok {
		return nil
	}
	cur := a.kernel().RelTraversalCursor()
	defer cur.Close()
	cur.Init(a.ctx, a.tx.Snapshot(), id, dir, nil)
	var out []string
	for cur.Next() {
		if inOnly && cur.Dir() != record.DirIn {
			continue
		}
		out = append(out, a.keys.key(cur.Other()))
	}
	if err := cur.Err(); err != nil {
		a.readFail(fmt.Errorf("cypher: paged relationships of node %d: %w", id, err))
	}
	return out
}

// degree counts the relationships of n in direction dir (inOnly: IN segment
// only), stopping at the first when first is set.
func (a *pagedMutatorAdapter) degree(n string, dir record.Direction, inOnly, first bool) int {
	id, ok := a.lookupNode(n)
	if !ok {
		return 0
	}
	cur := a.kernel().RelTraversalCursor()
	defer cur.Close()
	cur.Init(a.ctx, a.tx.Snapshot(), id, dir, nil)
	c := 0
	for cur.Next() {
		if inOnly && cur.Dir() != record.DirIn {
			continue
		}
		c++
		if first {
			return c
		}
	}
	if err := cur.Err(); err != nil {
		a.readFail(fmt.Errorf("cypher: paged relationships of node %d: %w", id, err))
	}
	return c
}

// ─── relationship writes ────────────────────────────────────────────────────

// endpoint resolves a relationship endpoint key, creating the node of a user
// key when no node has it (the in-memory engine's AddEdge contract).
func (a *pagedMutatorAdapter) endpoint(n string) (uint64, error) {
	return a.ensureNode(n)
}

// AddEdgeTyped implements [exec.TypedRelCreator]: one relationship record of
// type relType (D6b), its id the relationship's identity.
func (a *pagedMutatorAdapter) AddEdgeTyped(src, dst string, w float64, relType string) (graph.NodeID, graph.NodeID, uint64, error) {
	return a.AddEdgeTypedWith(src, dst, w, relType, nil)
}

// AddEdgeTypedWith implements [exec.TypedRelCreator]: one relationship record
// of type relType carrying props, written as one version
// ([paged.Tx.CreateRel]); then its values are inserted under the type's
// UNIQUE constraints. Each entry counts as one property set, as the by-handle
// writes it replaces did.
func (a *pagedMutatorAdapter) AddEdgeTypedWith(src, dst string, w float64, relType string, props []exec.PropEntry) (graph.NodeID, graph.NodeID, uint64, error) {
	if err := lpg.CheckToken("relationship type", relType); err != nil {
		return 0, 0, 0, err
	}
	for i := range props {
		if err := lpg.CheckToken("edge property key", props[i].Key); err != nil {
			return 0, 0, 0, err
		}
	}
	s, err := a.endpoint(src)
	if err != nil {
		return 0, 0, 0, err
	}
	d, err := a.endpoint(dst)
	if err != nil {
		return 0, 0, 0, err
	}
	ps := a.storageProps(props)
	id, err := a.tx.CreateRel(a.ctx, s, d, relType, w, ps)
	clear(ps)
	if errors.Is(err, paged.ErrNodeNotFound) {
		// The row was bound to the node, so this statement deleted it (rmp #3926).
		return 0, 0, 0, fmt.Errorf("%w: %w", &expr.EvalError{Msg: "EntityNotFound: DeletedEntityAccess: cannot create a relationship at a deleted node"}, err)
	}
	if err != nil {
		return 0, 0, 0, exec.FromPagedConstraintError(err, a.names())
	}
	a.counters.RelationshipsCreated++
	a.st.ops += 1 + len(props)
	for range props {
		a.countPropertySet()
	}
	a.touchRel(id)
	a.lastRel.id, a.lastRel.typ, a.lastRel.ok = id, relType, true
	return graph.NodeID(s), graph.NodeID(d), id, nil
}

// storageProps converts props into the adapter's reusable property buffer.
func (a *pagedMutatorAdapter) storageProps(props []exec.PropEntry) []paged.Property {
	ps := a.pprops[:0]
	for i := range props {
		ps = append(ps, paged.Property{Key: props[i].Key, Value: props[i].Value})
	}
	a.pprops = ps
	return ps
}

// AddEdge implements [exec.GraphMutator]: a relationship of
// [paged.DefaultRelType]; Cypher creates through AddEdgeTyped.
func (a *pagedMutatorAdapter) AddEdge(src, dst string, w float64) (graph.NodeID, graph.NodeID, error) {
	s, d, _, err := a.AddEdgeTyped(src, dst, w, paged.DefaultRelType)
	return s, d, err
}

// AddEdgeH implements [exec.GraphMutator]; see AddEdge.
func (a *pagedMutatorAdapter) AddEdgeH(src, dst string, w float64) (graph.NodeID, graph.NodeID, uint64, error) {
	return a.AddEdgeTyped(src, dst, w, paged.DefaultRelType)
}

// deleteRel deletes relationship id; one already gone is left alone.
func (a *pagedMutatorAdapter) deleteRel(id uint64) {
	if a.counters.RelationshipsCreated > 0 {
		if err := a.src.keepOwnRel(a.ctx, id); err != nil {
			a.fail(err)
			return
		}
	}
	if err := a.tx.DeleteRel(a.ctx, id); err != nil {
		if errors.Is(err, paged.ErrRelNotFound) {
			return
		}
		a.fail(err)
		return
	}
	a.counters.RelationshipsDeleted++
	a.written.addRel(id)
	a.st.ops++
	a.src.wrote()
}

// RemoveEdge implements [exec.GraphMutator]: the per-pair surface's
// relationship (see pairRel).
func (a *pagedMutatorAdapter) RemoveEdge(src, dst string) {
	if id, ok := a.pairRelOf(src, dst); ok {
		a.deleteRel(id)
	}
}

// RemoveEdgeByHandle implements [exec.GraphMutator]: relationship handle when
// it is stored from src to dst as the transaction sees it. A relationship a
// concurrent transaction deleted after this transaction's snapshot is still
// seen, so its deletion meets that transaction's claim (first-updater-wins).
func (a *pagedMutatorAdapter) RemoveEdgeByHandle(src, dst string, handle uint64) {
	if _, ok := a.relStored(src, dst, handle); ok {
		a.deleteRel(handle)
	}
}

// RemoveAllEdgesFrom implements [exec.GraphMutator]: every relationship stored
// from n, self-loops included.
func (a *pagedMutatorAdapter) RemoveAllEdgesFrom(n string) {
	id, ok := a.lookupNode(n)
	if !ok {
		return
	}
	cur := a.kernel().RelTraversalCursor()
	cur.Init(a.ctx, a.tx.Snapshot(), id, record.Outgoing, nil)
	rels := a.rels[:0]
	for cur.Next() {
		rels = append(rels, cur.RelID())
	}
	err := cur.Err()
	cur.Close()
	a.rels = rels
	if err != nil {
		a.fail(fmt.Errorf("cypher: paged relationships of node %d: %w", id, err))
		return
	}
	for _, r := range rels {
		a.deleteRel(r)
	}
}

// RemoveEdgeInstance implements [exec.GraphMutator]: no per-CREATE instance
// metadata exists on the paged engine.
func (a *pagedMutatorAdapter) RemoveEdgeInstance(string, string, int64) {}

// RemoveEdgeInstanceByHandle implements [exec.GraphMutator]: a relationship's
// metadata is its record, retired with it by RemoveEdgeByHandle; it reports
// a handle no relationship of the pair carries.
func (a *pagedMutatorAdapter) RemoveEdgeInstanceByHandle(src, dst string, handle uint64) error {
	if _, ok := a.relStored(src, dst, handle); !ok {
		return fmt.Errorf("cypher: relationship %d: %w", handle, lpg.ErrEdgeHandleNotFound)
	}
	return nil
}

// checkRelType accepts the type the operators re-assert after creating a
// relationship when it is the relationship's own, and refuses any other.
func (a *pagedMutatorAdapter) checkRelType(src, dst string, handle uint64, label string) error {
	if err := lpg.CheckToken("relationship type", label); err != nil {
		return err
	}
	if a.lastRel.ok && a.lastRel.id == handle {
		if a.lastRel.typ == label {
			return nil
		}
		return fmt.Errorf("%w: relationship %d", errPagedRelTypeImmutable, handle)
	}
	t, ok := a.relStored(src, dst, handle)
	if !ok {
		return fmt.Errorf("cypher: relationship %d: %w", handle, lpg.ErrEdgeHandleNotFound)
	}
	name, _ := a.relTypeName(t)
	if name != label {
		return fmt.Errorf("%w: relationship %d", errPagedRelTypeImmutable, handle)
	}
	return nil
}

// SetEdgeLabel implements [exec.GraphMutator]: the in-memory engine's per-pair
// type union has no paged counterpart (a type is part of its relationship's
// record), so it only validates the name.
func (a *pagedMutatorAdapter) SetEdgeLabel(_, _, label string) error {
	return lpg.CheckToken("relationship type", label)
}

// SetEdgeLabelAt implements [exec.GraphMutator]; see SetEdgeLabel.
func (a *pagedMutatorAdapter) SetEdgeLabelAt(_, _ string, _ int64, label string) error {
	return lpg.CheckToken("relationship type", label)
}

// SetEdgePropertyAt implements [exec.GraphMutator]: the property is written by
// the by-handle write that follows it in every operator.
func (a *pagedMutatorAdapter) SetEdgePropertyAt(_, _ string, _ int64, key string, _ lpg.PropertyValue) error {
	return lpg.CheckToken("edge property key", key)
}

// SetEdgeLabelByHandle implements [exec.GraphMutator]: the type relationship
// handle was created with, re-asserted; a different type is refused.
func (a *pagedMutatorAdapter) SetEdgeLabelByHandle(src, dst string, handle uint64, label string) error {
	return a.checkRelType(src, dst, handle, label)
}

// setRelProp writes key = value on relationship id; [paged.Tx.SetRelProperty]
// inserts it into the relationship type's indexes and UNIQUE constraints.
func (a *pagedMutatorAdapter) setRelProp(id uint64, key string, value lpg.PropertyValue) error {
	if err := lpg.CheckToken("edge property key", key); err != nil {
		return err
	}
	if err := a.tx.SetRelProperty(a.ctx, id, key, value); err != nil {
		return exec.FromPagedConstraintError(err, a.names())
	}
	a.st.ops++
	a.countPropertySet()
	a.changedRel(id)
	return nil
}

// delRelProp removes key from relationship id. A NOT NULL constraint of the
// relationship's type is checked on the final state at commit, as for nodes
// (see DelNodeProperty).
func (a *pagedMutatorAdapter) delRelProp(id uint64, key string) error {
	if err := lpg.CheckToken("edge property key", key); err != nil {
		return err
	}
	present, err := a.tx.RemoveRelProperty(a.ctx, id, key)
	if err != nil {
		return err
	}
	if present {
		a.st.ops++
		a.countPropertyRemoved()
		a.changedRel(id)
	}
	return nil
}

// SetEdgePropertyByHandle implements [exec.GraphMutator].
func (a *pagedMutatorAdapter) SetEdgePropertyByHandle(_, _ string, handle uint64, key string, value lpg.PropertyValue) error {
	return a.setRelProp(handle, key, value)
}

// EditEdgePropertiesByHandle implements [exec.ListWriter]; see setRelProp and delRelProp.
func (a *pagedMutatorAdapter) EditEdgePropertiesByHandle(_, _ string, handle uint64, e *exec.PropsEdit) error {
	if err := checkEditKeys("edge property key", e); err != nil {
		return err
	}
	had, removed, err := a.tx.EditRelProperties(a.ctx, handle, a.storageEdit(e))
	clear(a.pprops)
	if err != nil {
		return exec.FromPagedConstraintError(err, a.names())
	}
	if a.countEdit(e, had, removed) {
		a.changedRel(handle)
	}
	return nil
}

// DelEdgePropertyByHandle implements [exec.GraphMutator].
func (a *pagedMutatorAdapter) DelEdgePropertyByHandle(_, _ string, handle uint64, key string) error {
	return a.delRelProp(handle, key)
}

// DelEdgePropertyOnInstance implements the instance property remover
// cypher/exec asserts (#2500): -properties counts only a present property.
func (a *pagedMutatorAdapter) DelEdgePropertyOnInstance(_, _ string, handle uint64, key string) error {
	return a.delRelProp(handle, key)
}

// SetEdgeProperty implements [exec.GraphMutator]: the per-pair surface's
// relationship (see pairRel). A pair without a relationship has nothing to
// set.
func (a *pagedMutatorAdapter) SetEdgeProperty(src, dst, key string, value lpg.PropertyValue) error {
	if err := lpg.CheckToken("edge property key", key); err != nil {
		return err
	}
	id, ok := a.pairRelOf(src, dst)
	if !ok {
		return nil
	}
	return a.setRelProp(id, key, value)
}

// DelEdgeProperty implements [exec.GraphMutator]; see SetEdgeProperty.
func (a *pagedMutatorAdapter) DelEdgeProperty(src, dst, key string) error {
	if err := lpg.CheckToken("edge property key", key); err != nil {
		return err
	}
	id, ok := a.pairRelOf(src, dst)
	if !ok {
		return nil
	}
	return a.delRelProp(id, key)
}

// ─── shared paged read helpers ──────────────────────────────────────────────

// pagedNodeLabelTokens appends node id's label tokens at s to dst; ok is false
// when the node does not exist at s.
func pagedNodeLabelTokens(ctx context.Context, k *kernel.Kernel, s mvcc.Snapshot, id uint64, dst []uint32) ([]uint32, bool, error) {
	nc := k.NodeCursor()
	defer nc.Close()
	ok, err := nc.Single(ctx, s, id)
	if err != nil {
		return dst, false, fmt.Errorf("cypher: paged read of node %d: %w", id, err)
	}
	if !ok {
		return dst, false, nil
	}
	out, err := nc.Labels(dst)
	if err != nil {
		return dst, false, fmt.Errorf("cypher: paged labels of node %d: %w", id, err)
	}
	return out, true, nil
}

// pagedRelInfo reads relationship id's stored endpoints and type token at s.
func pagedRelInfo(ctx context.Context, k *kernel.Kernel, s mvcc.Snapshot, id uint64) (src, dst uint64, typ uint32, ok bool, err error) {
	rc := k.RelCursor()
	defer rc.Close()
	ok, err = rc.Single(ctx, s, id)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("cypher: paged read of relationship %d: %w", id, err)
	}
	if !ok {
		return 0, 0, 0, false, nil
	}
	return rc.Source(), rc.Target(), rc.Type(), true, nil
}

// pagedEntityProp reads property token key of entity id of kind e at s; has is
// false when the entity does not exist or holds no such property.
func pagedEntityProp(ctx context.Context, k *kernel.Kernel, s mvcc.Snapshot, e pagedindex.Entity, id uint64, key uint32) (v lpg.PropertyValue, has bool, err error) {
	pc := k.PropertyCursor()
	defer pc.Close()
	var exists bool
	if e == pagedindex.EntityRel {
		exists, err = pc.InitRel(ctx, s, id)
	} else {
		exists, err = pc.InitNode(ctx, s, id)
	}
	if err != nil || !exists {
		if err != nil {
			err = fmt.Errorf("cypher: paged read of entity %d: %w", id, err)
		}
		return v, false, err
	}
	found, err := pc.Find(key)
	if err != nil || !found {
		return v, false, err
	}
	if v, err = pc.Value(); err != nil {
		return v, false, fmt.Errorf("cypher: paged property %d of entity %d: %w", key, id, err)
	}
	return v, true, nil
}

// pagedPropMap materialises the properties pc is positioned on as a map keyed
// by property name; a version with none yields nil.
func pagedPropMap(ctx context.Context, ts *record.TokenStore, pc *kernel.PropertyCursor) (map[string]lpg.PropertyValue, error) {
	var props map[string]lpg.PropertyValue
	for pc.Next() {
		name, ok, err := ts.Resolve(ctx, record.TokenPropKey, pc.Key())
		if err != nil {
			return nil, fmt.Errorf("resolve property key token %d: %w", pc.Key(), err)
		}
		if !ok {
			continue
		}
		v, err := pc.Value()
		if err != nil {
			return nil, err
		}
		if props == nil {
			props = make(map[string]lpg.PropertyValue)
		}
		props[name] = v
	}
	return props, pc.Err()
}
