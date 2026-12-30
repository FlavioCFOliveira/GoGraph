package index

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Stripe bounds.
const (
	// DefaultStripes is the default number of entity stripes per entity
	// kind.
	DefaultStripes = 1024
	// MaxStripes bounds Config.Stripes.
	MaxStripes = 1 << 16
	// cacheLine pads each stripe mutex to its own cache line.
	cacheLine = 64
	// maxRetainedBytes bounds the scratch capacity a pooled cursor or the
	// purger keeps between uses; a larger buffer (a huge value) is dropped.
	maxRetainedBytes = 64 << 10
)

// recordCredits is the WAL credit one index record takes, holding no latch,
// before the tree latches its leaf (§15.1, 3390 C8): one B+tree leaf block and
// the undo tail of a WRITE record (§14.7 MaxWriteRecordBytes), or the single
// leaf block of a PURGE record, plus the frame header.
const recordCredits = wal.MaxWriteRecordBytes + wal.PagedHeaderSize

// No-flip obligation records (rmp #3739). An add over a bit or entry that is
// already present changes no leaf, but its transaction logs an undo-only WRITE
// record that names the entry, marked so that its rollback changes nothing
// (the entry may be another version's candidate, FINDING 4274) and purge of
// the rolled-back transaction re-checks the entry against the versions that
// remain and removes it when none justifies it ([Purger]). Without it, purge
// of a removal that ran while the re-adding version was the uncommitted head
// kept the entry for that version, whose rollback then left it for ever.
const (
	// noFlipBitMark marks an IDXBIT record of an add over a set bit: bit 0 of
	// the low half of key word w0, the stripe word, which is 0 in every
	// token-index key.
	noFlipBitMark = 1
	// noFlipKeyMark is the first key byte of an IDXINS record of an insert
	// over an existing entry; the entry key follows. No property-index key
	// starts with it: every value encoding starts with its class byte, 0x10
	// or above (keys.go).
	noFlipKeyMark byte = 0x00
)

// isNoFlipKey reports whether key, the key of an IDXINS record, is the
// no-flip form: the mark followed by a property-index key (a value part and
// the entity id). A KEY_BY_ID key (the id alone) is never one.
func isNoFlipKey(key []byte) bool {
	return len(key) > 1+idBytes && key[0] == noFlipKeyMark
}

// Errors.
var (
	// ErrInvalidConfig reports a [Config] or [PropDef] the indexes cannot run
	// with.
	ErrInvalidConfig = errors.New("index: invalid configuration")
	// ErrUnsupportedSeek reports a seek the index cannot answer exactly: a
	// range over a kind openCypher does not order (lists, points, durations,
	// byte arrays), or an equality on a list holding numbers (whose integer
	// and float elements compare equal across kinds while their encodings
	// differ). The caller scans instead.
	ErrUnsupportedSeek = errors.New("index: seek not supported by the index")
	// ErrEntryUnsettled reports an entry a build ([Writer.Build]) found present and
	// that the rollback of a transaction in flight may remove. Nothing was written;
	// the build inserts it again once that transaction has ended.
	ErrEntryUnsettled = errors.New("index: the entry may be removed by a transaction in flight")
)

// corrupt returns the corruption error of a structure check that failed in
// this package. It satisfies errors.Is(err, record.ErrCorrupt) and therefore
// errors.Is(err, pagefile.ErrCorrupt).
func corrupt(reason string) error {
	return fmt.Errorf("%w: index: %s", record.ErrCorrupt, reason)
}

// Entity is the kind of record an index covers.
//
// Entity is a plain value and safe for concurrent use.
type Entity uint8

// Entity kinds.
const (
	// EntityNode: entries are keyed by node id.
	EntityNode Entity = 1
	// EntityRel: entries are keyed by relationship id.
	EntityRel Entity = 2
)

// valid reports whether e is a known entity kind.
func (e Entity) valid() bool { return e == EntityNode || e == EntityRel }

// PropDef is the definition of one property index: its backing tree (a user
// tree of index.bin, §12.1, created by the schema layer), the entity kind it
// covers, the label or relationship type that scopes it, and the indexed
// property key (§12.3 SCHEMA tokenID, propKeyID, treeID).
//
// A PropDef is a plain value and safe for concurrent use.
type PropDef struct {
	// TreeID is the backing tree id (btree.FirstUserTree and up).
	TreeID uint32
	// Token is the label (EntityNode) or relationship type (EntityRel).
	Token uint32
	// PropKey is the property-key token id.
	PropKey uint32
	// Entity is the entity kind.
	Entity Entity
}

// PropertyDescriptor returns the shape of every property-index tree: a
// SLOTTED BYTES user tree (§12.1, §12.6). The schema layer creates the tree
// with it before registering the index.
func PropertyDescriptor() btree.Descriptor {
	return btree.Descriptor{Layout: btree.LayoutSlotted, KeyFormat: btree.KeyBytes}
}

// Config configures [New]. Every field is required.
//
// A Config is a plain value; New keeps the pointers, which it uses but does
// not own.
type Config struct {
	// Dir is the root directory of index.bin; New opens (creating on first
	// use) LABEL_INDEX and RELTYPE_INDEX, and Register opens property trees.
	Dir *btree.Directory
	// Logger appends the PURGE records of index entries.
	Logger *pagecache.PageLogger
	// WAL supplies the credits of every index record.
	WAL *wal.Writer
	// Undo reads the version chains purge walks.
	Undo *undo.Store
	// Vis resolves the version a reader's snapshot sees (D9a recheck).
	Vis *record.Visibility
	// Status, Clock and Horizon bound the version walk of purge's re-check
	// of a rolled-back transaction's no-flip records (rmp #3739): the
	// commit status of each version's writer, and the oldest snapshot any
	// reader may still hold.
	Status  *mvcc.CommitStatus
	Clock   *mvcc.Clock
	Horizon *mvcc.Horizon
	// Nodes, Rels and Chains read node and relationship versions, their
	// chained label lists and property blocks and out-of-line values.
	Nodes  *record.NodeStore
	Rels   *record.RelStore
	Chains *record.ChainStore
	// Stripes is the number of entity stripes per entity kind, a power of two
	// in [1, MaxStripes]; 0 selects DefaultStripes.
	Stripes int
}

// recheckSeam is the test seam of [Purger]'s re-check of no-flip records:
// hook, when set, runs on the purge goroutine as a re-check starts and
// returns a function run as it ends; rechecks counts the re-checks that
// walked an entity and reads the undo records their walks read. head, when
// set, runs on the purge goroutine when a walk has read the newest version of
// entity id, under its stripe. ahead, when
// set, stands for maxAhead (ahead.go).
type recheckSeam struct {
	hook            atomic.Pointer[func() func()]
	head            atomic.Pointer[func(id uint64)]
	rechecks, reads atomic.Uint64
	looked          atomic.Uint64 // versions read by [Purger.lookOver] and [Purger.known]
	ahead           atomic.Int64
}

// stripe is one entity-range mutex, padded to a cache line.
type stripe struct {
	mu sync.Mutex
	_  [cacheLine - 8]byte
}

// catalog is an immutable view of the registered property indexes.
type catalog struct {
	byTree map[uint32]*PropIndex
	// byToken lists, per entity kind and token, the indexes scoped to it.
	byToken [2]map[uint32][]*PropIndex
}

// Indexes is the token index of labels and relationship types and the set of
// registered property indexes of one paged store (docs/storage-format-v1.md
// §12.5, §12.6), with the entity stripes that serialise every change of their
// entries (see doc.go).
//
// Indexes is safe for concurrent use by any number of goroutines. Reads of
// the registry are one atomic load; Register and Unregister serialise on a
// mutex no reader or writer of entries takes.
type Indexes struct {
	dir     *btree.Directory
	logger  *pagecache.PageLogger
	wal     *wal.Writer
	undo    *undo.Store
	vis     *record.Visibility
	status  *mvcc.CommitStatus
	clock   *mvcc.Clock
	horizon *mvcc.Horizon
	nodes   *record.NodeStore
	rels    *record.RelStore
	chains  *record.ChainStore
	labels  TokenIndex
	types   TokenIndex
	stripes [2][]stripe
	mask    uint64

	regMu sync.Mutex
	cat   atomic.Pointer[catalog]

	// seam observes and steers purge's re-check of no-flip records in tests
	// (export_test.go), and the bound of what it keeps; in production only its
	// counters move.
	seam recheckSeam

	tokCursors  sync.Pool // *tokenScan
	propCursors sync.Pool // *propScan
	lookups     sync.Pool // *lookup
	undone      sync.Pool // *undoneLog
}

// New returns the indexes of the store cfg describes, opening LABEL_INDEX and
// RELTYPE_INDEX (creating each, one SMO record, the first time). It fails
// with an error wrapping [ErrInvalidConfig] for a missing component or an
// invalid stripe count, and with the directory's errors.
func New(ctx context.Context, cfg Config) (*Indexes, error) { //nolint:gocritic // hugeParam: published signature, called once per store open
	if cfg.Dir == nil || cfg.Logger == nil || cfg.WAL == nil || cfg.Undo == nil || cfg.Vis == nil ||
		cfg.Status == nil || cfg.Clock == nil || cfg.Horizon == nil ||
		cfg.Nodes == nil || cfg.Rels == nil || cfg.Chains == nil {
		return nil, fmt.Errorf("%w: indexes need the directory, page logger, WAL, undo store, visibility, commit-status table, clock, horizon, node, relationship and chain stores", ErrInvalidConfig)
	}
	n := cfg.Stripes
	if n == 0 {
		n = DefaultStripes
	}
	if n < 1 || n > MaxStripes || bits.OnesCount(uint(n)) != 1 {
		return nil, fmt.Errorf("%w: %d stripes (a power of two in [1, %d])", ErrInvalidConfig, cfg.Stripes, MaxStripes)
	}
	x := &Indexes{
		dir: cfg.Dir, logger: cfg.Logger, wal: cfg.WAL, undo: cfg.Undo, vis: cfg.Vis,
		status: cfg.Status, clock: cfg.Clock, horizon: cfg.Horizon, nodes: cfg.Nodes, rels: cfg.Rels, chains: cfg.Chains,
		mask: uint64(n - 1),
	}
	x.stripes[0] = make([]stripe, n)
	x.stripes[1] = make([]stripe, n)
	lt, err := openSystemTree(ctx, cfg.Dir, btree.TreeLabelIndex)
	if err != nil {
		return nil, err
	}
	rt, err := openSystemTree(ctx, cfg.Dir, btree.TreeRelTypeIndex)
	if err != nil {
		return nil, err
	}
	x.labels = TokenIndex{x: x, tree: lt, treeID: btree.TreeLabelIndex, entity: EntityNode}
	x.types = TokenIndex{x: x, tree: rt, treeID: btree.TreeRelTypeIndex, entity: EntityRel}
	x.cat.Store(&catalog{byTree: map[uint32]*PropIndex{}, byToken: [2]map[uint32][]*PropIndex{{}, {}}})
	x.tokCursors.New = func() any { return new(tokenScan) }
	x.propCursors.New = func() any { return new(propScan) }
	x.lookups.New = func() any { return new(lookup) }
	return x, nil
}

// errCursorClosed is the error of a closed [TokenCursor] or [PropCursor].
var errCursorClosed = errors.New("index: cursor is closed")

// readable returns why a cursor at s must not read on: ctx's error, or that the reader of s
// has ended.
func readable(ctx context.Context, s mvcc.Snapshot) error {
	if s.Ended() {
		return graph.ErrViewClosed
	}
	return ctx.Err()
}

// openSystemTree opens system tree id, creating it (one SMO record) the first
// time; a concurrent creation is tolerated.
func openSystemTree(ctx context.Context, dir *btree.Directory, id uint32) (*btree.Tree, error) {
	t, err := dir.Open(ctx, id)
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, btree.ErrTreeNotFound) {
		return nil, err
	}
	d, _ := btree.SystemDescriptor(id)
	if err := dir.Create(ctx, id, d); err != nil && !errors.Is(err, btree.ErrTreeExists) {
		return nil, err
	}
	return dir.Open(ctx, id)
}

// Labels returns the token index of node labels (LABEL_INDEX, tree 6).
func (x *Indexes) Labels() *TokenIndex { return &x.labels }

// RelTypes returns the token index of relationship types (RELTYPE_INDEX,
// tree 7).
func (x *Indexes) RelTypes() *TokenIndex { return &x.types }

// Register opens the property index def describes and adds it to the
// registry, which writers ([Indexes.Indexed]), purge and rollback consult. The
// tree must exist with [PropertyDescriptor]'s shape. Registering a tree id
// again returns the registered index when the definition is the same, and an
// error wrapping ErrInvalidConfig otherwise.
func (x *Indexes) Register(ctx context.Context, def PropDef) (*PropIndex, error) {
	return x.register(ctx, def, false)
}

// register is [Indexes.Register]; a newly registered index starts populating
// (populate.go) when populating is set.
func (x *Indexes) register(ctx context.Context, def PropDef, populating bool) (*PropIndex, error) {
	if p, ok := x.Property(def.TreeID); ok && p.def == def {
		return p, nil
	}
	t, err := x.OpenTree(ctx, def)
	if err != nil {
		return nil, err
	}
	return x.enrol(def, t, populating)
}

// OpenTree opens the tree of def and checks that it is one of a property index. It may wait for
// page I/O, honouring ctx; [Indexes.EnrolPopulating] then registers the index without waiting.
func (x *Indexes) OpenTree(ctx context.Context, def PropDef) (*btree.Tree, error) {
	if !def.Entity.valid() || def.TreeID < btree.FirstUserTree || def.TreeID >= btree.MaxTrees {
		return nil, fmt.Errorf("%w: property index %+v", ErrInvalidConfig, def)
	}
	t, err := x.dir.Open(ctx, def.TreeID)
	if err != nil {
		return nil, err
	}
	if t.Descriptor() != PropertyDescriptor() {
		return nil, fmt.Errorf("%w: tree %d has shape %+v", ErrInvalidConfig, def.TreeID, t.Descriptor())
	}
	return t, nil
}

// enrol puts the index of def over its open tree t into the registry.
func (x *Indexes) enrol(def PropDef, t *btree.Tree, populating bool) (*PropIndex, error) {
	x.regMu.Lock()
	defer x.regMu.Unlock()
	old := x.cat.Load()
	if p, ok := old.byTree[def.TreeID]; ok {
		if p.def != def {
			return nil, fmt.Errorf("%w: tree %d already registered as %+v", ErrInvalidConfig, def.TreeID, p.def)
		}
		return p, nil
	}
	p := &PropIndex{x: x, tree: t, def: def}
	p.populating.Store(populating)
	next := old.clone()
	next.byTree[def.TreeID] = p
	m := next.byToken[def.Entity-1]
	m[def.Token] = append(slices.Clip(m[def.Token]), p)
	x.cat.Store(next)
	return p, nil
}

// Unregister removes property index treeID from the registry; the schema
// layer calls it once the DROP is durable and before it is published, so that
// only transactions purge waits for can hold the index (rmp #3962). Writers
// that loaded the registry earlier may still finish an insert into the tree,
// which the drop then discards. Unregistering an unknown id does nothing.
func (x *Indexes) Unregister(treeID uint32) {
	x.regMu.Lock()
	defer x.regMu.Unlock()
	old := x.cat.Load()
	p, ok := old.byTree[treeID]
	if !ok {
		return
	}
	next := old.clone()
	delete(next.byTree, treeID)
	m := next.byToken[p.def.Entity-1]
	list := slices.DeleteFunc(slices.Clone(m[p.def.Token]), func(q *PropIndex) bool { return q == p })
	if len(list) == 0 {
		delete(m, p.def.Token)
	} else {
		m[p.def.Token] = list
	}
	x.cat.Store(next)
}

// clone copies c's maps (the index pointers are shared; slices are copied on
// write by the caller).
func (c *catalog) clone() *catalog {
	n := &catalog{byTree: make(map[uint32]*PropIndex, len(c.byTree)+1)}
	for k, v := range c.byTree {
		n.byTree[k] = v
	}
	for i := range n.byToken {
		n.byToken[i] = make(map[uint32][]*PropIndex, len(c.byToken[i])+1)
		for k, v := range c.byToken[i] {
			n.byToken[i][k] = v
		}
	}
	return n
}

// Property returns the registered property index of tree treeID.
func (x *Indexes) Property(treeID uint32) (*PropIndex, bool) {
	p, ok := x.cat.Load().byTree[treeID]
	return p, ok
}

// Indexed returns the property indexes registered for entity kind e and token
// (a label or relationship type). The slice is shared and must not be
// modified; it stays valid after a later Register or Unregister.
func (x *Indexes) Indexed(e Entity, token uint32) []*PropIndex {
	if !e.valid() {
		return nil
	}
	return x.cat.Load().byToken[e-1][token]
}

// lockEntity takes the stripe of entity id of kind e and returns it.
func (x *Indexes) lockEntity(e Entity, id uint64) *sync.Mutex {
	mu := &x.stripes[e-1][(id>>6)&x.mask].mu
	mu.Lock()
	return mu
}

// header returns the header of the newest version of entity id of kind e, read
// from its slot alone.
func (x *Indexes) header(ctx context.Context, e Entity, id uint64) (record.Header, error) {
	if e == EntityRel {
		var w [record.RelSlotWords]uint64
		sl, err := x.rels.ReadSlot(ctx, id, &w)
		return sl.Header, err
	}
	var w [record.NodeSlotWords]uint64
	sl, err := x.nodes.ReadSlot(ctx, id, &w)
	return sl.Header, err
}

// Writer is a writing transaction's working memory for index writes: its
// undo handle, the write sequence of its current statement, the WAL credits
// and the key scratch. A transaction keeps one Writer and reuses it; nothing
// is allocated per write once its scratch has grown.
//
// A Writer is owned by the goroutine of its transaction; it is not safe for
// concurrent use.
type Writer struct {
	// Tx is the transaction's undo side; required.
	Tx *undo.Tx
	// CID is the write sequence of the current statement; every record an
	// index write logs carries it.
	CID uint32
	// Build says that the writer adds the entries of a build: those of versions
	// others wrote, which it does not claim. An insert then fails with
	// [ErrEntryUnsettled] over an entry that the rollback of another transaction
	// may still remove.
	Build bool

	credits wal.Credits
	log     writeLog
	key     []byte
	mark    []byte // the no-flip IDXINS key: noFlipKeyMark ‖ entry key
	tok     [tokenKeyBytes]byte
	val     [tokenValueBytes]byte
}

// begin takes the record's undo reservation of n bytes, holding no latch and
// no stripe (§15.1). A reservation that links a new undo page takes and
// returns the transaction's own WAL credits inside it, so begin returns
// holding no credits.
func (w *Writer) begin(ctx context.Context, n int) error {
	if w == nil || w.Tx == nil {
		return fmt.Errorf("%w: an index write needs the transaction's undo handle", ErrInvalidConfig)
	}
	return w.Tx.Reserve(ctx, n)
}

// present ends an insert of entry (value, id) that found key in p's tree already.
// The caller holds the stripe of id.
//
// A writer of a record version logs the no-flip record. A build has written no
// version, so it owes none; but it must not take an entry for its own that will go.
// While an index is built, the first entry of a value that committed data holds may
// be that of a transaction in flight that wrote the value again, and its rollback
// removes what it added ([Indexes.UndoInsert], rmp #4035). Such a transaction shows:
// it writes the version before the entry, and its rollback removes the entry, under
// this stripe, before the version. So when the newest version is nobody's in flight,
// the entry stays for as long as a version needs it.
//
// An entry that is not there needs no such care: the build adds it, and only the rollback of
// the build removes it, after which the build looks at the entity again (graph/lpg/paged
// entryBatch). No older transaction can name it by the id of the tree, since that id
// was not given out before the rollbacks of such transactions had ended
// (store/record treerelease.go, rmp #4040).
func (w *Writer) present(ctx context.Context, p *PropIndex, id uint64, key []byte) error {
	if !w.Build {
		return w.logNoFlipInsert(ctx, p.def.TreeID, key)
	}
	return p.settled(ctx, id)
}

// settled decides for a build whether an entry of entity id that is there stays there
// ([Writer.present]); the caller holds the stripe of id.
func (p *PropIndex) settled(ctx context.Context, id uint64) error {
	h, err := p.x.header(ctx, p.def.Entity, id)
	if err != nil || !h.Uncommitted() {
		return err
	}
	switch st, _ := p.x.status.Resolve(h.Stamp); st {
	case mvcc.StatusCommitted, mvcc.StatusAbsent:
		return nil
	case mvcc.StatusInvalid:
		return corrupt("version stamped by a txid never minted")
	}
	return ErrEntryUnsettled
}

// takeCredits takes the record's WAL credits. The caller holds the stripes of
// the write and no latch (§15.1, 3390 C8). Credits are taken after the
// stripe, never before it, as rollback ([Indexes.UndoBit],
// [Indexes.UndoInsert]) and purge ([Purger]) take theirs: no goroutine then
// waits for a stripe while it holds credits. Taken before the stripe, they
// formed a cycle with the bounded credit pool — every holder waiting for the
// stripe whose holder, splitting a leaf, waited for credits to come back —
// and hung the writers at 1024 goroutines (sprint 382 task 3484, FINDINGs
// 5344 and 5362).
func (w *Writer) takeCredits(ctx context.Context, x *Indexes) error {
	if need := recordCredits - w.credits.Bytes(); need > 0 {
		return x.wal.AcquireCredits(ctx, &w.credits, need)
	}
	return nil
}

// logNoFlipBit logs the no-flip IDXBIT record of an add over a set bit of
// tree treeID (key words w0 without the mark, w1): an undo-only WRITE record
// (its only block is the undo tail's APPEND). The caller holds the bit's
// stripe and the record's credits, and reserved [undo.IndexBitBytes].
func (w *Writer) logNoFlipBit(ctx context.Context, treeID uint32, bit uint8, w0, w1 uint64) error {
	if _, err := w.Tx.PrepareIndexBit(ctx, treeID, bit, w0|noFlipBitMark, w1); err != nil {
		return err
	}
	_, err := w.Tx.LogWrite(&w.credits, nil, w.CID)
	return err
}

// logNoFlipInsert logs the no-flip IDXINS record of an insert over the
// existing entry key of tree treeID: an undo-only WRITE record whose key is
// noFlipKeyMark ‖ key. The caller holds the entry's stripe and the record's
// credits, and reserved insertReserve(len(key)).
func (w *Writer) logNoFlipInsert(ctx context.Context, treeID uint32, key []byte) error {
	w.mark = append(append(w.mark[:0], noFlipKeyMark), key...)
	if cap(w.mark) > maxRetainedBytes {
		defer func() { w.mark = nil }()
	}
	if _, err := w.Tx.PrepareIndexInsert(ctx, treeID, w.mark); err != nil {
		return err
	}
	_, err := w.Tx.LogWrite(&w.credits, nil, w.CID)
	return err
}

// insertReserve is the undo reservation of an insert of an entry key of n
// bytes: its IDXINS record, or the no-flip one, a byte longer.
func insertReserve(n int) int { return undo.IndexInsertBytes(n + 1) }

// end returns the credits w did not use.
func (w *Writer) end(x *Indexes) {
	w.log.reset()
	x.wal.ReleaseCredits(&w.credits)
}

// writeKind is the undo record a writeLog prepares.
type writeKind uint8

const (
	writeInsert writeKind = iota + 1 // IDXINS
	writeBit                         // IDXBIT
)

// writeLog is the btree.Logger and btree.ValueFiller of an index write: under
// the leaf's exclusive latch it prepares the IDXINS or IDXBIT undo record
// (latching the undo tail after the leaf, §15.1, DECISION 543); then it logs
// the leaf change and the undo record in one WRITE record (§14.5).
type writeLog struct {
	tx       *undo.Tx
	credits  *wal.Credits
	key      []byte
	w0, w1   uint64
	data     [1]pagecache.PageChange
	treeID   uint32
	cid      uint32
	bit      uint8
	kind     writeKind
	prepared bool
	called   bool
}

// reset drops the references of a finished write.
func (l *writeLog) reset() { *l = writeLog{} }

// FillValue implements [btree.ValueFiller]: it prepares the undo record; the
// entry value is not changed.
func (l *writeLog) FillValue(ctx context.Context, _ []byte) error {
	var err error
	switch l.kind {
	case writeInsert:
		_, err = l.tx.PrepareIndexInsert(ctx, l.treeID, l.key)
	case writeBit:
		_, err = l.tx.PrepareIndexBit(ctx, l.treeID, l.bit, l.w0, l.w1)
	default:
		err = fmt.Errorf("%w: index write without an undo kind", ErrInvalidConfig)
	}
	if err != nil {
		return err
	}
	l.prepared = true
	return nil
}

// AbandonFill implements [btree.ValueFiller].
func (l *writeLog) AbandonFill() {
	if l.prepared && !l.called {
		l.tx.Cancel()
	}
	l.prepared = false
}

// LogLeaf implements [btree.Logger].
func (l *writeLog) LogLeaf(c pagecache.PageChange) error {
	l.called = true
	l.data[0] = c
	_, err := l.tx.LogWrite(l.credits, l.data[:], l.cid)
	l.data[0] = pagecache.PageChange{}
	return err
}

// HeldCredits implements [btree.CreditHolder]: a split before the leaf write
// returns the record credits of [Writer.begin] to the WAL while the split
// takes its own, and takes them back after (sprint 382 task 3436, FINDING
// 4652). An index write is never nested inside another tree's LogLeaf.
func (l *writeLog) HeldCredits() *wal.Credits { return l.credits }

// purgeLog builds the btree.RecordLogger of one PURGE REMOVE record of
// transaction txid (§14.5), with credits taken by the caller.
func (x *Indexes) purgeLog(lg *btree.RecordLogger, cr *wal.Credits, txid uint64) {
	lg.Logger, lg.Credits, lg.TxID, lg.Type = x.logger, cr, txid, wal.RecPurge
	lg.Main = wal.AppendPurgeMain(lg.Main[:0], wal.PurgeRemove, nil)
}

var (
	_ btree.Logger       = (*writeLog)(nil)
	_ btree.ValueFiller  = (*writeLog)(nil)
	_ btree.CreditHolder = (*writeLog)(nil)
)
