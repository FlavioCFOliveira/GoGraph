package record

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Schema store (docs/storage-format-v1.md §12.1 tree 3, §12.3, §13.3; decision
// D25). Index and constraint definitions are versioned records keyed by
// schemaID u32 BE in the SCHEMA tree of index.bin. Every write is made by its
// DDL transaction: it stamps the new version with the transaction's txid and
// appends an UPDATE undo record (target kind SCHEMA) holding the replaced
// version, so the definition commits or rolls back with the transaction and,
// after a crash, only committed DDL remains (recovery undoes losers through the
// same undo records). Readers at a snapshot keep using the RAM
// constraint-version chain (gap analysis §2.4); this store is the store of
// record the RAM schema cache is loaded from at open.

// SchemaDefKind is the defKind byte of a schema record (§12.3). It is a plain
// value, safe for concurrent use.
type SchemaDefKind uint8

// Definition kinds.
const (
	// SchemaIndex is an index definition.
	SchemaIndex SchemaDefKind = 1
	// SchemaConstraint is a constraint definition.
	SchemaConstraint SchemaDefKind = 2
)

// SchemaEntity is the entity byte of a schema record (§12.3). It is a plain
// value, safe for concurrent use.
type SchemaEntity uint8

// Entities.
const (
	// SchemaNodes: the definition applies to nodes.
	SchemaNodes SchemaEntity = 1
	// SchemaRelationships: the definition applies to relationships.
	SchemaRelationships SchemaEntity = 2
)

// SchemaState is the state byte of a schema record (§12.3). It is a plain
// value, safe for concurrent use.
type SchemaState uint8

// States.
const (
	// SchemaPopulating: the backing index is being built.
	SchemaPopulating SchemaState = 1
	// SchemaOnline: the definition is in force.
	SchemaOnline SchemaState = 2
	// SchemaFailed: building the backing index failed.
	SchemaFailed SchemaState = 3
)

// Schema id range and record layout (§12.3).
const (
	// FirstSchemaID is the first schema id (meta slot 3 starts at 0, which no
	// definition uses).
	FirstSchemaID uint32 = 1
	// MaxSchemaID is the largest schema id.
	MaxSchemaID uint32 = math.MaxUint32 - 1
	// NoPropKey is the propKeyID of a definition without a property key.
	NoPropKey uint32 = math.MaxUint32
	// SchemaTextInlineMaxBytes is SchemaTextInlineMaxBytes of §2.1: a
	// definition whose name and type text together exceed it keeps them in an
	// overflow chain (TEXT_CHAIN).
	SchemaTextInlineMaxBytes = 512
	// MaxSchemaTextBytes bounds the name and the type text (u16 lengths).
	MaxSchemaTextBytes = math.MaxUint16

	// schemaKeyBytes is the SCHEMA key: schemaID u32 BE (undo.SchemaKeyBytes).
	schemaKeyBytes = undo.SchemaKeyBytes
	// schemaBodyFixedBytes is the fixed part after the record header
	// (offsets 24–47).
	schemaBodyFixedBytes = 24
	// schemaFlagTextChain is schemaFlags bit 0 (TEXT_CHAIN).
	schemaFlagTextChain = 1
	// schemaMaxIndexSubKind and schemaMaxConstraintSubKind bound subKind:
	// cypher.IndexKind 1–6 and cypher.ConstraintKind 1–3 (§12.3).
	schemaMaxIndexSubKind      = 6
	schemaMaxConstraintSubKind = 3
	// schemaConstraintPropertyType is the property-type constraint subKind,
	// the only one with a type text.
	schemaConstraintPropertyType = 3
	// schemaChainOwnerBit separates the owner ids of schema text chains from
	// those of token name chains (kind<<32 | id, below 2^34).
	schemaChainOwnerBit = uint64(1) << 40
	// maxSchemaVersionSteps bounds a walk back through uncommitted versions
	// (§1.4 rule 4).
	maxSchemaVersionSteps = 1 << 20
	// maxSchemaHeadAttempts bounds the reads of [SchemaStore.Head] when the
	// version it read changes under it; a definition changes only through
	// writers serialised on the store's semaphore, so a few attempts suffice.
	maxSchemaHeadAttempts = 4
)

// Errors of the schema store.
var (
	// ErrInvalidSchema reports a definition the store refuses (see
	// [SchemaDef.Validate]) or an undo record that is not a SCHEMA UPDATE.
	ErrInvalidSchema = errors.New("record: invalid schema definition")
	// ErrSchemaExists reports a create of a schema id already present.
	ErrSchemaExists = errors.New("record: schema definition already exists")
	// ErrSchemaNotFound reports a change of a definition that does not exist
	// or is dropped.
	ErrSchemaNotFound = errors.New("record: schema definition not found")
	// ErrSchemaConflict reports a write of a definition whose newest version
	// belongs to another transaction still in flight or rolling back.
	// Nothing changed. The error also wraps a *mvcc.Conflict naming that
	// transaction, which a write loop waits out when it ends by itself: a
	// bounded one, or one rolling back, a recovery loser included
	// (mvcc.CommitStatus.MayWait). An explicit one may stay open, and the
	// caller fails at once.
	ErrSchemaConflict = errors.New("record: schema definition written by another transaction")
	// ErrSchemaIDSpace reports exhausted schema ids (MaxSchemaID).
	ErrSchemaIDSpace = errors.New("record: schema id space exhausted")
)

// SchemaDef is one index or constraint definition (§12.3).
//
// A SchemaDef is a plain value and safe for concurrent use.
type SchemaDef struct {
	// Name is the definition's name (UTF-8).
	Name string
	// TypeText is the property-type constraint's type text (UTF-8); empty
	// for every other definition.
	TypeText string
	// ID is the schema id.
	ID uint32
	// TokenID is the label or relationship-type token id; 0 for a lookup
	// index.
	TokenID uint32
	// PropKeyID is the property-key token id, or NoPropKey.
	PropKeyID uint32
	// TreeID is the backing index tree id; 0 = none.
	TreeID uint32
	// Kind says whether this is an index or a constraint.
	Kind SchemaDefKind
	// Entity says whether it applies to nodes or relationships.
	Entity SchemaEntity
	// SubKind is cypher.IndexKind (1–6) for an index, cypher.ConstraintKind
	// (1–3) for a constraint.
	SubKind uint8
	// State is the definition's state.
	State SchemaState
}

// Validate reports whether d is a definition the store accepts: known kind,
// entity, subKind and state; a type text only on a property-type constraint;
// texts of at most MaxSchemaTextBytes bytes of valid UTF-8; token ids in the
// token id range (TokenID 0 allowed for a lookup index, PropKeyID NoPropKey);
// a tree id that is 0 or a user tree id. It returns an error wrapping
// [ErrInvalidSchema].
func (d *SchemaDef) Validate() error {
	switch {
	case d.ID < FirstSchemaID || d.ID > MaxSchemaID:
		return fmt.Errorf("%w: schema id %d", ErrInvalidSchema, d.ID)
	case d.Kind == SchemaIndex && (d.SubKind < 1 || d.SubKind > schemaMaxIndexSubKind),
		d.Kind == SchemaConstraint && (d.SubKind < 1 || d.SubKind > schemaMaxConstraintSubKind),
		d.Kind != SchemaIndex && d.Kind != SchemaConstraint:
		return fmt.Errorf("%w: kind %d subKind %d", ErrInvalidSchema, d.Kind, d.SubKind)
	case d.Entity != SchemaNodes && d.Entity != SchemaRelationships:
		return fmt.Errorf("%w: entity %d", ErrInvalidSchema, d.Entity)
	case d.State < SchemaPopulating || d.State > SchemaFailed:
		return fmt.Errorf("%w: state %d", ErrInvalidSchema, d.State)
	case d.TypeText != "" && (d.Kind != SchemaConstraint || d.SubKind != schemaConstraintPropertyType):
		return fmt.Errorf("%w: type text on a definition that is not a property-type constraint", ErrInvalidSchema)
	case len(d.Name) > MaxSchemaTextBytes || len(d.TypeText) > MaxSchemaTextBytes:
		return fmt.Errorf("%w: text longer than %d bytes", ErrInvalidSchema, MaxSchemaTextBytes)
	case !utf8.ValidString(d.Name) || !utf8.ValidString(d.TypeText):
		return fmt.Errorf("%w: text is not valid UTF-8", ErrInvalidSchema)
	case d.TokenID > MaxTokenID:
		return fmt.Errorf("%w: token id %d", ErrInvalidSchema, d.TokenID)
	case d.PropKeyID != NoPropKey && (d.PropKeyID < FirstTokenID || d.PropKeyID > MaxTokenID):
		return fmt.Errorf("%w: property key id %d", ErrInvalidSchema, d.PropKeyID)
	case d.TreeID != 0 && (d.TreeID < btree.FirstUserTree || d.TreeID >= btree.MaxTrees):
		return fmt.Errorf("%w: tree id %d", ErrInvalidSchema, d.TreeID)
	}
	return nil
}

// SchemaVersion is the newest version of a definition, whatever its stamp:
// its record header and its definition (also kept by a delete stamp).
//
// A SchemaVersion is a plain value and safe for concurrent use.
type SchemaVersion struct {
	Def    SchemaDef
	Header Header
}

// Deleted reports whether the version is a delete stamp (DROP).
func (v *SchemaVersion) Deleted() bool { return v.Header.Has(FlagDeleted) }

// SchemaStoreConfig configures [NewSchemaStore]. Every field is required.
//
// A SchemaStoreConfig is a plain value; NewSchemaStore keeps the pointers, not
// the struct.
type SchemaStoreConfig struct {
	// Dir is the B+tree directory of index.bin (tree SCHEMA; created on first
	// open).
	Dir *btree.Directory
	// Chains writes and reads the overflow chains of long texts (props.bin).
	Chains *ChainStore
	// Undo reads the undo records of uncommitted versions.
	Undo *undo.Store
	// Status resolves version stamps (commit-status table).
	Status *mvcc.CommitStatus
	// Pager, Frames, Arena and Logger are the page cache serving index.bin.
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	Logger *pagecache.PageLogger
	// WAL is the paged write-ahead log Logger appends to.
	WAL *wal.Writer
}

// SchemaWrite names the DDL transaction a schema write belongs to.
//
// A SchemaWrite is owned by the transaction's goroutine; it is not safe for
// concurrent use.
type SchemaWrite struct {
	// Tx is the transaction's undo handle (undo.Store.Begin); the write's
	// UPDATE undo record is appended to its stream.
	Tx *undo.Tx
	// Chain records the CHAINALLOC undo of a text chain; it is required only
	// when a created definition's texts exceed SchemaTextInlineMaxBytes.
	Chain ChainUndo
	// Hint selects the props.bin space-map group of a text chain, normally the
	// transaction's undo stream id (3390 C16).
	Hint uint32
	// CID is the write's sequence inside its transaction (§7.1), from 1.
	CID uint32
}

// SchemaStore persists the index and constraint definitions of one paged
// store (§12.3, D25).
//
// SchemaStore is safe for concurrent use by any number of goroutines. Reads
// ([SchemaStore.Head], [SchemaStore.Committed], [SchemaStore.All]) take no
// lock. Writes, rollback restores and id allocation serialise on one
// ctx-aware semaphore of the store: DDL is rare and each write is a
// read-modify-write of one definition. The store assumes it is the only
// writer of the SCHEMA tree and of the schema high-water slot of index.bin's
// meta page.
type SchemaStore struct {
	env    sysEnv
	tree   *btree.Tree
	chains *ChainStore
	undo   *undo.Store
	status *mvcc.CommitStatus
	sem    chan struct{}
	bufs   sync.Pool
	hw     atomic.Uint64
}

// schemaScratch is the per-call working memory of a SchemaStore.
type schemaScratch struct {
	val []byte
	rb  undo.ReadBuffer
}

// NewSchemaStore returns the schema store over cfg. It opens (creating it on
// first use) the SCHEMA tree and reads the schema high-water slot of
// index.bin's meta page; it reads no definition.
func NewSchemaStore(ctx context.Context, cfg SchemaStoreConfig) (*SchemaStore, error) {
	env := sysEnv{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, logger: cfg.Logger, wal: cfg.WAL}
	if err := env.validate("schema store"); err != nil {
		return nil, err
	}
	if cfg.Dir == nil || cfg.Chains == nil || cfg.Undo == nil || cfg.Status == nil {
		return nil, fmt.Errorf("%w: schema store needs a B+tree directory, chain store, undo store and commit-status table", ErrInvalidConfig)
	}
	tree, err := sysOpenTree(ctx, cfg.Dir, btree.TreeSchema)
	if err != nil {
		return nil, err
	}
	var hw [1]uint64
	if err := env.readMetaSlots(ctx, []int{pagefile.MetaSlotSchemaHighWater}, hw[:]); err != nil {
		return nil, err
	}
	if hw[0] > uint64(MaxSchemaID)+1 {
		return nil, sysMetaCorrupt("schema high-water above the schema id range")
	}
	s := &SchemaStore{
		env:    env,
		tree:   tree,
		chains: cfg.Chains,
		undo:   cfg.Undo,
		status: cfg.Status,
		sem:    make(chan struct{}, 1),
	}
	s.hw.Store(hw[0])
	s.bufs.New = func() any { return new(schemaScratch) }
	return s, nil
}

// scratch takes a scratch buffer from the pool.
func (s *SchemaStore) scratch() *schemaScratch {
	sc, ok := s.bufs.Get().(*schemaScratch)
	if !ok {
		sc = new(schemaScratch)
	}
	return sc
}

// acquire takes the store's write semaphore, honouring ctx.
func (s *SchemaStore) acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// release returns the write semaphore.
func (s *SchemaStore) release() { <-s.sem }

// NextID allocates a schema id: one redo-only SYS META_SET record (txid 0)
// advances the schema high-water slot (§5.2 slot 3). An id whose definition
// is never created, or whose creation rolls back, is never reused.
func (s *SchemaStore) NextID(ctx context.Context) (uint32, error) {
	if err := s.acquire(ctx); err != nil {
		return 0, err
	}
	defer s.release()
	hw := s.hw.Load()
	next := sysNextID(hw)
	if next > uint64(MaxSchemaID) {
		return 0, ErrSchemaIDSpace
	}
	if err := s.env.logMetaSet(ctx, pagefile.MetaSlotSchemaHighWater, hw, next+1); err != nil {
		return 0, err
	}
	s.hw.Store(next + 1)
	return uint32(next), nil
}

// Create writes def as a new definition of w's transaction: an INSERTED
// version stamped with its txid and an UPDATE undo record with FlagInserted
// (§12.3, §13.3), so its rollback removes it. When def names a backing tree
// (def.TreeID != 0) the record's image is the created value, which purge of a
// rolled-back CREATE reads to release the tree ([SchemaPurger]). def.ID comes from
// [SchemaStore.NextID]. Texts longer together than SchemaTextInlineMaxBytes
// are first written to an overflow chain by the transaction (CHAINALLOC undo
// through w.Chain).
//
// Errors: ErrInvalidSchema, ErrSchemaExists, ErrInvalidConfig (missing w.Tx,
// or w.Chain for a chained text), the undo store's errors (ErrTxUndoLimit,
// …), corruption, page-cache and WAL errors, and ctx's error. On error no
// version was written.
func (s *SchemaStore) Create(ctx context.Context, w *SchemaWrite, def SchemaDef) error {
	if err := def.Validate(); err != nil {
		return err
	}
	return s.write(ctx, w, def.ID, func(_ *SchemaVersion, found bool) (schemaChange, error) {
		if found {
			return schemaChange{}, fmt.Errorf("%w: schema id %d", ErrSchemaExists, def.ID)
		}
		return schemaChange{def: def, hdrFlags: FlagInUse | FlagInserted, undoFlags: undo.FlagInserted, insert: true}, nil
	})
}

// SetState writes a new version of definition id with state st (for example
// POPULATING → ONLINE once its index is built). The replaced version goes to
// the undo record, so a rollback restores it. Errors are those of
// [SchemaStore.Create], with ErrSchemaNotFound for a missing or dropped
// definition and ErrSchemaConflict.
func (s *SchemaStore) SetState(ctx context.Context, w *SchemaWrite, id uint32, st SchemaState) error {
	if st < SchemaPopulating || st > SchemaFailed {
		return fmt.Errorf("%w: state %d", ErrInvalidSchema, st)
	}
	return s.write(ctx, w, id, func(head *SchemaVersion, found bool) (schemaChange, error) {
		if !found || head.Deleted() {
			return schemaChange{}, fmt.Errorf("%w: schema id %d", ErrSchemaNotFound, id)
		}
		def := head.Def
		def.State = st
		return schemaChange{def: def, hdrFlags: FlagInUse}, nil
	})
}

// Drop writes a delete stamp of definition id (a DELETED version keeping the
// definition, §12.3) and an UPDATE undo record with FlagDelete and
// FlagPurgeAction: rollback restores the definition; purge of the committed
// drop (task 3428) removes the entry and frees the backing tree and text
// chain. Errors are those of [SchemaStore.SetState].
func (s *SchemaStore) Drop(ctx context.Context, w *SchemaWrite, id uint32) error {
	return s.write(ctx, w, id, func(head *SchemaVersion, found bool) (schemaChange, error) {
		if !found || head.Deleted() {
			return schemaChange{}, fmt.Errorf("%w: schema id %d", ErrSchemaNotFound, id)
		}
		return schemaChange{def: head.Def, hdrFlags: FlagInUse | FlagDeleted, undoFlags: undo.FlagDelete | undo.FlagPurgeAction}, nil
	})
}

// schemaChange is the new version a write produces.
type schemaChange struct {
	def       SchemaDef
	hdrFlags  Flags
	undoFlags undo.Flags
	insert    bool
}

// schemaWriteLog is the [btree.Logger] and [btree.ValueFiller] of a schema
// write: under the SCHEMA leaf's exclusive latch it prepares the UPDATE undo
// record (latching the undo tail after the leaf, §15.1) and stores the new
// version's header naming it; then it logs the leaf change and the undo record
// in one WRITE record (Tx.LogWrite).
type schemaWriteLog struct {
	tx       *undo.Tx
	credits  *wal.Credits
	update   *undo.Update
	hdr      Header
	data     [1]pagecache.PageChange
	cid      uint32
	called   bool
	prepared bool
}

// FillValue implements [btree.ValueFiller]: value starts with the record
// header, whose undo pointer it sets.
func (l *schemaWriteLog) FillValue(ctx context.Context, value []byte) error {
	if len(value) < RecordHeaderBytes {
		return fmt.Errorf("%w: schema value shorter than a record header", ErrInvalidSchema)
	}
	ptr, err := l.tx.PrepareUpdate(ctx, l.update)
	if err != nil {
		return err
	}
	l.prepared = true
	h := l.hdr
	h.UndoPtr = ptr
	schemaAppendHeader(value[:0], h)
	return nil
}

// AbandonFill implements [btree.ValueFiller].
func (l *schemaWriteLog) AbandonFill() {
	if l.prepared && !l.called {
		l.tx.Cancel()
		l.prepared = false
	}
}

// HeldCredits implements [btree.CreditHolder]: a split before the leaf change
// yields the record's credits (FINDING 4652 on task 3436).
func (l *schemaWriteLog) HeldCredits() *wal.Credits { return l.credits }

// LogLeaf implements [btree.Logger].
func (l *schemaWriteLog) LogLeaf(c pagecache.PageChange) error {
	l.called = true
	l.data[0] = c
	_, err := l.tx.LogWrite(l.credits, l.data[:], l.cid)
	l.data[0] = pagecache.PageChange{}
	return err
}

// write is the read-modify-write of definition id by w's transaction.
//
// Order (§15.1, 3390 C8), holding the store semaphore: read the newest
// version (optimistic, no latch) and check that no other transaction has it
// in flight; write a text chain if needed; reserve undo space and WAL credits
// holding no latch; write the leaf: under the SCHEMA leaf's exclusive latch
// the leaf's [btree.ValueFiller] prepares the UPDATE undo record — latching
// the transaction's own undo tail page after the leaf, the data-then-undo
// order of §15.1 (sprint 382 DECISION 543) — and stores the new version's
// header with that pointer; the leaf change and the undo record are logged as
// one WRITE record from the leaf's Logger.
func (s *SchemaStore) write(ctx context.Context, w *SchemaWrite, id uint32, change func(head *SchemaVersion, found bool) (schemaChange, error)) error {
	if w == nil || w.Tx == nil {
		return fmt.Errorf("%w: a schema write needs the transaction's undo handle", ErrInvalidConfig)
	}
	if id < FirstSchemaID || id > MaxSchemaID {
		return fmt.Errorf("%w: schema id %d", ErrInvalidSchema, id)
	}
	if err := s.acquire(ctx); err != nil {
		return err
	}
	defer s.release()
	return s.writeLocked(ctx, w, id, change)
}

// writeLocked is the body of [SchemaStore.write]; the caller holds the
// store's write semaphore and has checked w and id.
func (s *SchemaStore) writeLocked(ctx context.Context, w *SchemaWrite, id uint32, change func(head *SchemaVersion, found bool) (schemaChange, error)) error {
	sc := s.scratch()
	defer s.bufs.Put(sc)
	txid := w.Tx.TxID()
	key := schemaKey(id)

	head, prevBody, found, err := s.head(ctx, id, sc)
	if err != nil {
		return err
	}
	if found && head.Header.Stamp >= mvcc.TxIDBase && head.Header.Stamp != txid {
		switch st, _ := s.status.Resolve(head.Header.Stamp); st {
		case mvcc.StatusActive, mvcc.StatusAborting:
			// The refusal carries the blocker, so that the writer's loop waits
			// it out and runs again when it ends by itself
			// (mvcc.CommitStatus.MayWait): a rollback in progress, a recovery
			// loser included (rmp #3752 F5), and a bounded transaction, such
			// as a step of an index build that a DROP meets (rmp #4038). An
			// explicit transaction may stay open: the refusal is returned.
			return fmt.Errorf("%w: schema id %d: %w", ErrSchemaConflict, id,
				&mvcc.Conflict{Store: mvcc.StoreSchema, HeadTS: head.Header.Stamp, TxID: txid})
		case mvcc.StatusInvalid:
			return corrupt("schema version stamped by a txid never minted")
		}
	}
	ch, err := change(&head, found)
	if err != nil {
		return err
	}
	ch.def.ID = id

	// The new version's body: a new definition encodes its texts (chained
	// when long); a state change or drop keeps the texts — and the chain,
	// which is immutable — of the version it replaces.
	var body []byte
	if ch.insert {
		var chain ChainRef
		chained := len(ch.def.Name)+len(ch.def.TypeText) > SchemaTextInlineMaxBytes
		if chained {
			if w.Chain == nil {
				return fmt.Errorf("%w: a schema text chain needs the transaction's chain undo", ErrInvalidConfig)
			}
			text := make([]byte, 0, len(ch.def.Name)+len(ch.def.TypeText))
			text = append(append(text, ch.def.Name...), ch.def.TypeText...)
			chain, err = s.chains.WriteChain(ctx, ChainWrite{Undo: w.Chain, TxID: txid, Owner: schemaChainOwner(id), Hint: w.Hint}, text)
			if err != nil {
				return err
			}
		}
		body = appendSchemaBody(nil, &ch.def, chain, chained)
	} else {
		body = make([]byte, len(prevBody))
		copy(body, prevBody)
		body[3] = byte(ch.def.State)
	}

	var image []byte
	var prevHdr [RecordHeaderWords]uint64
	switch {
	case !ch.insert:
		image = prevBody
		prevHdr = head.Header.Words()
	case ch.def.TreeID != 0:
		// A CREATE naming a backing tree keeps the created value in its
		// INSERTED record, so purge of a rolled-back CREATE can name the tree
		// to release once rollback has removed the entry (§12.3, §13.3;
		// DECISION 548, task 3436).
		image = body
	}
	if err := w.Tx.Reserve(ctx, undo.UpdateBytes(schemaKeyBytes, len(image))); err != nil {
		return err
	}
	var cr wal.Credits
	if err := s.env.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
		return err
	}
	defer s.env.wal.ReleaseCredits(&cr)
	hdr := Header{Stamp: txid, CID: w.CID, Flags: ch.hdrFlags}
	value := schemaAppendHeader(make([]byte, 0, RecordHeaderBytes+len(body)), hdr)
	value = append(value, body...)
	lg := &schemaWriteLog{
		tx:      w.Tx,
		credits: &cr,
		cid:     w.CID,
		hdr:     hdr,
		update: &undo.Update{
			Key:        key[:],
			Image:      image,
			PrevHeader: prevHdr,
			CID:        w.CID,
			TargetKind: undo.TargetSchema,
			Flags:      ch.undoFlags,
		},
	}
	e := btree.Entry{Key: key[:], Value: value}
	if ch.insert {
		err = s.tree.Insert(ctx, e, lg)
	} else {
		err = s.tree.Update(ctx, e, lg)
	}
	lg.AbandonFill()
	return err
}

// Restore undoes the schema write recorded by rec, an UPDATE undo record of
// target kind SCHEMA read by rollback or recovery (§15.5): a version created
// by the write (FlagInserted) is removed, any other is replaced by the
// version the record holds (prevHeader and before-image). The leaf change is
// logged through lg, which the caller builds to log the CLR record (§14.5).
// The definition's newest version must be the one rec's write produced (its
// undo pointer is rec.Ptr); anything else is corruption. Restore never
// allocates a chain and never writes undo.
func (s *SchemaStore) Restore(ctx context.Context, rec *undo.Record, lg btree.Logger) error {
	if rec == nil || rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetSchema || len(rec.Key) != schemaKeyBytes {
		return fmt.Errorf("%w: not a schema UPDATE undo record", ErrInvalidSchema)
	}
	id := binary.BigEndian.Uint32(rec.Key)
	if err := s.acquire(ctx); err != nil {
		return err
	}
	defer s.release()
	// The CLR's WAL credits after the write semaphore, never before it
	// (task 3427; NOTE 4708 on task 3436).
	if err := takeCLRCredits(ctx, lg); err != nil {
		return err
	}
	sc := s.scratch()
	defer s.bufs.Put(sc)
	head, _, found, err := s.head(ctx, id, sc)
	if err != nil {
		return err
	}
	if !found || head.Header.Stamp != rec.TxID || head.Header.UndoPtr != rec.Ptr {
		return corrupt("schema version to restore is not the one its undo record produced")
	}
	key := schemaKey(id)
	if rec.Flags&undo.FlagInserted != 0 {
		if _, err := s.tree.Delete(ctx, key[:], lg); err != nil {
			return err
		}
		return nil
	}
	prev := HeaderFromWords(rec.PrevHeader)
	if err := prev.Validate(); err != nil {
		return err
	}
	if !prev.InUse() {
		return corrupt("schema before-image header is not in use")
	}
	if _, _, err := decodeSchemaBody(id, rec.Image); err != nil {
		return err
	}
	value := schemaAppendHeader(make([]byte, 0, RecordHeaderBytes+len(rec.Image)), prev)
	value = append(value, rec.Image...)
	return s.tree.Update(ctx, btree.Entry{Key: key[:], Value: value}, lg)
}

// Head returns the newest version of definition id, whatever its stamp
// (uncommitted and delete stamps included), and true; false when the id has
// no entry. It takes no lock.
//
// Without a lock, the text chain of the version Head read may be freed while
// Head reads it: by the purge of a committed DROP or by the rollback of a
// CREATE, each of which removes the SCHEMA entry no later than it frees the
// chain (one PURGE REMOVE record; the restore CLR before the CHAINALLOC undo).
// A chain page freed and reused carries another owner, so the read fails
// rather than returning foreign text. On such a failure Head reads the entry
// again: gone, the definition no longer exists and Head returns false; the
// same version, the failure is genuine and is returned; another version, it
// retries, at most maxSchemaHeadAttempts times.
func (s *SchemaStore) Head(ctx context.Context, id uint32) (SchemaVersion, bool, error) {
	sc := s.scratch()
	defer s.bufs.Put(sc)
	var (
		prev    Header
		readErr error
	)
	for attempt := range maxSchemaHeadAttempts {
		h, body, found, err := s.headValue(ctx, id, sc)
		if err != nil || !found {
			return SchemaVersion{}, false, err
		}
		if attempt > 0 && h == prev {
			return SchemaVersion{}, false, readErr // the entry did not change: a genuine failure
		}
		def, err := s.decodeDef(ctx, id, body)
		if err == nil {
			return SchemaVersion{Def: def, Header: h}, true, nil
		}
		if ctx.Err() != nil {
			return SchemaVersion{}, false, err
		}
		prev, readErr = h, err
	}
	return SchemaVersion{}, false, readErr
}

// headValue reads the SCHEMA entry of id and splits it into its header and
// its value from offset 24 (aliasing sc.val); it decodes no text chain.
func (s *SchemaStore) headValue(ctx context.Context, id uint32, sc *schemaScratch) (Header, []byte, bool, error) {
	key := schemaKey(id)
	v, flags, found, err := s.tree.Get(ctx, key[:], sc.val[:0])
	sc.val = v[:0]
	if err != nil || !found {
		return Header{}, nil, false, err
	}
	if flags != 0 {
		return Header{}, nil, false, corrupt("SCHEMA entry carries entry flags")
	}
	h, body, err := splitSchemaValue(v)
	if err != nil {
		return Header{}, nil, false, err
	}
	return h, body, true, nil
}

// Committed returns the newest committed state of definition id: the newest
// version whose stamp resolves COMMITTED (or is a commit timestamp), stepping
// back through the undo records of versions written by transactions in
// flight, rolling back or rolled back. It returns false when that state is
// absent (never created, created by an uncommitted transaction, or dropped).
// It takes no lock. At open, after recovery, it is how the RAM schema cache
// sees through the versions of losers still being rolled back (§15.7).
func (s *SchemaStore) Committed(ctx context.Context, id uint32) (SchemaDef, bool, error) {
	sc := s.scratch()
	defer s.bufs.Put(sc)
	key := schemaKey(id)
	v, flags, found, err := s.tree.Get(ctx, key[:], sc.val[:0])
	sc.val = v[:0]
	if err != nil || !found {
		return SchemaDef{}, false, err
	}
	if flags != 0 {
		return SchemaDef{}, false, corrupt("SCHEMA entry carries entry flags")
	}
	return s.committed(ctx, id, v, sc)
}

// All yields the newest committed state of every definition (see
// [SchemaStore.Committed]) in ascending id order; dropped and uncommitted
// definitions are skipped. Iteration stops at the first error, yielded with a
// zero SchemaDef. It holds no latch between definitions.
func (s *SchemaStore) All(ctx context.Context) iter.Seq2[SchemaDef, error] {
	return func(yield func(SchemaDef, error) bool) {
		sc := s.scratch()
		defer s.bufs.Put(sc)
		c := s.tree.Seek(ctx, nil, nil)
		defer c.Close()
		var val []byte
		for c.Next() {
			k := c.Key()
			if len(k) != schemaKeyBytes || c.Flags() != 0 {
				yield(SchemaDef{}, corrupt("SCHEMA key malformed"))
				return
			}
			id := binary.BigEndian.Uint32(k)
			val = append(val[:0], c.Value()...)
			def, ok, err := s.committed(ctx, id, val, sc)
			if err != nil {
				yield(SchemaDef{}, err)
				return
			}
			if ok && !yield(def, nil) {
				return
			}
		}
		if err := c.Err(); err != nil {
			yield(SchemaDef{}, err)
		}
	}
}

// head reads and decodes the newest version of id. prevBody is the version's
// value from offset 24 (aliasing sc.val).
func (s *SchemaStore) head(ctx context.Context, id uint32, sc *schemaScratch) (SchemaVersion, []byte, bool, error) {
	h, body, found, err := s.headValue(ctx, id, sc)
	if err != nil || !found {
		return SchemaVersion{}, nil, false, err
	}
	def, err := s.decodeDef(ctx, id, body)
	if err != nil {
		return SchemaVersion{}, nil, false, err
	}
	return SchemaVersion{Def: def, Header: h}, body, true, nil
}

// committed resolves the newest committed state from the version value v of
// id (see [SchemaStore.Committed]).
func (s *SchemaStore) committed(ctx context.Context, id uint32, v []byte, sc *schemaScratch) (SchemaDef, bool, error) {
	h, body, err := splitSchemaValue(v)
	if err != nil {
		return SchemaDef{}, false, err
	}
	key := schemaKey(id)
	for range maxSchemaVersionSteps {
		visible := h.Stamp < mvcc.TxIDBase
		if !visible {
			switch st, _ := s.status.Resolve(h.Stamp); st {
			case mvcc.StatusCommitted, mvcc.StatusAbsent:
				visible = true
			case mvcc.StatusInvalid:
				return SchemaDef{}, false, corrupt("schema version stamped by a txid never minted")
			}
		}
		if visible {
			if h.Has(FlagDeleted) {
				return SchemaDef{}, false, nil
			}
			def, err := s.decodeDef(ctx, id, body)
			if err != nil {
				return SchemaDef{}, false, err
			}
			return def, true, nil
		}
		// Written by a transaction in flight, rolling back or rolled back:
		// step back to the version its undo record holds.
		if h.UndoPtr.IsNull() {
			return SchemaDef{}, false, corrupt("uncommitted schema version without an undo pointer")
		}
		rec, err := s.undo.Read(ctx, h.UndoPtr, undo.Expect{TxID: h.Stamp, Kind: undo.KindUpdate, TargetKind: undo.TargetSchema}, &sc.rb)
		if err != nil {
			return SchemaDef{}, false, err
		}
		if !bytes.Equal(rec.Key, key[:]) {
			return SchemaDef{}, false, corrupt("schema undo record names another definition")
		}
		if rec.Flags&undo.FlagInserted != 0 {
			return SchemaDef{}, false, nil
		}
		h = HeaderFromWords(rec.PrevHeader)
		if err := h.Validate(); err != nil {
			return SchemaDef{}, false, err
		}
		if !h.InUse() {
			return SchemaDef{}, false, corrupt("schema before-image header is not in use")
		}
		body = rec.Image
	}
	return SchemaDef{}, false, corrupt("schema version chain longer than its bound")
}

// decodeDef decodes a version body of id, reading its text chain when it has
// one.
func (s *SchemaStore) decodeDef(ctx context.Context, id uint32, body []byte) (SchemaDef, error) {
	def, ref, err := decodeSchemaBody(id, body)
	if err != nil || ref == nil {
		return def, err
	}
	text, err := s.chains.ReadChain(ctx, *ref, schemaChainOwner(id), nil)
	if err != nil {
		return SchemaDef{}, err
	}
	nameBytes := binary.LittleEndian.Uint16(body[16:])
	if uint64(len(text)) != ref.Total || int(nameBytes) > len(text) {
		return SchemaDef{}, corrupt("schema text chain length differs from its reference")
	}
	if !utf8.Valid(text[:nameBytes]) || !utf8.Valid(text[nameBytes:]) {
		return SchemaDef{}, corrupt("schema text chain is not valid UTF-8")
	}
	def.Name = string(text[:nameBytes])
	def.TypeText = string(text[nameBytes:])
	return def, nil
}

// schemaKey returns the SCHEMA key of id: schemaID u32 BE.
func schemaKey(id uint32) [schemaKeyBytes]byte {
	var k [schemaKeyBytes]byte
	binary.BigEndian.PutUint32(k[:], id)
	return k
}

// schemaChainOwner returns the owner id of the text chain of definition id.
func schemaChainOwner(id uint32) uint64 { return schemaChainOwnerBit | uint64(id) }

// schemaAppendHeader appends h as its 24 little-endian bytes (§7.1).
func schemaAppendHeader(dst []byte, h Header) []byte {
	for _, w := range h.Words() {
		dst = binary.LittleEndian.AppendUint64(dst, w)
	}
	return dst
}

// splitSchemaValue decodes and checks the record header of a SCHEMA value and
// returns it with the body (the value from offset 24).
func splitSchemaValue(v []byte) (Header, []byte, error) {
	if len(v) < RecordHeaderBytes+schemaBodyFixedBytes {
		return Header{}, nil, corrupt("SCHEMA value shorter than its fixed part")
	}
	h := HeaderFromWords([RecordHeaderWords]uint64{
		binary.LittleEndian.Uint64(v[0:]),
		binary.LittleEndian.Uint64(v[8:]),
		binary.LittleEndian.Uint64(v[16:]),
	})
	if err := h.Validate(); err != nil {
		return Header{}, nil, err
	}
	if !h.InUse() || h.Epoch != 0 {
		return Header{}, nil, corrupt("SCHEMA record header not in use or with an epoch")
	}
	return h, v[RecordHeaderBytes:], nil
}

// appendSchemaBody appends the version body of d (§12.3 from offset 24) to
// dst: the fixed fields, then name and type text each padded to 8, or the
// chain reference of both when chained.
func appendSchemaBody(dst []byte, d *SchemaDef, chain ChainRef, chained bool) []byte {
	var f [schemaBodyFixedBytes]byte
	f[0] = byte(d.Kind)
	f[1] = byte(d.Entity)
	f[2] = d.SubKind
	f[3] = byte(d.State)
	binary.LittleEndian.PutUint32(f[4:], d.TokenID)
	binary.LittleEndian.PutUint32(f[8:], d.PropKeyID)
	binary.LittleEndian.PutUint32(f[12:], d.TreeID)
	binary.LittleEndian.PutUint16(f[16:], uint16(len(d.Name)))     //nolint:gosec // G115: Validate bounds it by MaxSchemaTextBytes
	binary.LittleEndian.PutUint16(f[18:], uint16(len(d.TypeText))) //nolint:gosec // G115: Validate bounds it by MaxSchemaTextBytes
	if chained {
		binary.LittleEndian.PutUint16(f[20:], schemaFlagTextChain)
	}
	dst = append(dst, f[:]...)
	if chained {
		return AppendChainRef(dst, chain)
	}
	dst = schemaAppendPadded(dst, d.Name)
	return schemaAppendPadded(dst, d.TypeText)
}

// schemaAppendPadded appends s and zero bytes up to a multiple of 8.
func schemaAppendPadded(dst []byte, s string) []byte {
	dst = append(dst, s...)
	for range schemaPad8(len(s)) - len(s) {
		dst = append(dst, 0)
	}
	return dst
}

// schemaPad8 rounds n up to a multiple of 8.
func schemaPad8(n int) int { return (n + 7) &^ 7 }

// decodeSchemaBody decodes and checks a version body of id (§12.3, §1.4).
// For a chained body it returns the chain reference and leaves the texts
// empty.
func decodeSchemaBody(id uint32, b []byte) (SchemaDef, *ChainRef, error) {
	if len(b) < schemaBodyFixedBytes {
		return SchemaDef{}, nil, corrupt("schema body shorter than its fixed part")
	}
	d := SchemaDef{
		ID:        id,
		Kind:      SchemaDefKind(b[0]),
		Entity:    SchemaEntity(b[1]),
		SubKind:   b[2],
		State:     SchemaState(b[3]),
		TokenID:   binary.LittleEndian.Uint32(b[4:]),
		PropKeyID: binary.LittleEndian.Uint32(b[8:]),
		TreeID:    binary.LittleEndian.Uint32(b[12:]),
	}
	nb := binary.LittleEndian.Uint16(b[16:])
	tb := binary.LittleEndian.Uint16(b[18:])
	n, t := int(nb), int(tb)
	flags := binary.LittleEndian.Uint16(b[20:])
	if flags&^schemaFlagTextChain != 0 || binary.LittleEndian.Uint16(b[22:]) != 0 {
		return SchemaDef{}, nil, corrupt("schema body unknown flags or reserved bytes")
	}
	if err := d.Validate(); err != nil {
		return SchemaDef{}, nil, corrupt("schema body fields out of range")
	}
	if t != 0 && (d.Kind != SchemaConstraint || d.SubKind != schemaConstraintPropertyType) {
		return SchemaDef{}, nil, corrupt("schema body type text on a definition that is not a property-type constraint")
	}
	rest := b[schemaBodyFixedBytes:]
	if flags&schemaFlagTextChain != 0 {
		if len(rest) != ChainRefBytes || n+t <= SchemaTextInlineMaxBytes {
			return SchemaDef{}, nil, corrupt("chained schema body malformed")
		}
		ref, err := DecodeChainRef(rest)
		if err != nil {
			return SchemaDef{}, nil, err
		}
		if ref.Total != uint64(nb)+uint64(tb) {
			return SchemaDef{}, nil, corrupt("schema text chain length differs from the text lengths")
		}
		return d, &ref, nil
	}
	if n+t > SchemaTextInlineMaxBytes || len(rest) != schemaPad8(n)+schemaPad8(t) {
		return SchemaDef{}, nil, corrupt("inline schema body length differs from the text lengths")
	}
	for _, z := range rest[n:schemaPad8(n)] {
		if z != 0 {
			return SchemaDef{}, nil, corrupt("schema body padding not zero")
		}
	}
	for _, z := range rest[schemaPad8(n)+t:] {
		if z != 0 {
			return SchemaDef{}, nil, corrupt("schema body padding not zero")
		}
	}
	name, text := rest[:n], rest[schemaPad8(n):schemaPad8(n)+t]
	if !utf8.Valid(name) || !utf8.Valid(text) {
		return SchemaDef{}, nil, corrupt("schema body text is not valid UTF-8")
	}
	d.Name = string(name)
	d.TypeText = string(text)
	return d, nil, nil
}
