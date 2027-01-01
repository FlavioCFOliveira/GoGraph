package migrate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/keyident"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate/legacylog"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalbound"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Errors of the tail step.
var (
	// ErrInvalidConfig reports a [TailConfig] without a WAL path or a node
	// codec, or a [ReplayTail] without a paged graph or a gate report.
	ErrInvalidConfig = errors.New("migrate: invalid tail configuration")
	// ErrTailNotClean reports an old WAL tail that the previous engine's
	// recovery would classify as not clean ([recovery.Result.IsClean] false):
	// genuine corruption, a committed transaction with an undecodable op, an
	// over-cap transaction, or a snapshot that does not reach the log; also a read
	// error, and an end that may lack records ([ErrTornTail]). It
	// wraps the stop reason. Nothing is migrated from such a store.
	ErrTailNotClean = errors.New("migrate: the old WAL tail is not clean")
	// ErrTornTail reports a log that ends inside a record, inside a transaction, or
	// without the segment that the previous engine always kept behind the last one. A
	// crash leaves such an end, and so does the loss of acknowledged commits: nothing on
	// disk tells them apart. Config.AcceptTornTail migrates what is before the end. It is
	// always returned under [ErrTailNotClean].
	ErrTornTail = errors.New("migrate: the old WAL may lack its last records")
	// ErrTailNeedsOldRecovery reports a tail holding a committed transaction
	// whose old semantics only the previous engine's in-memory recovery
	// implements: a legacy undirected or simple-graph store, a history written
	// before rmp #3138, or a snapshot that records no WAL redo position (the
	// log may overlap the image, which only an idempotent replay onto the old
	// graph tolerates). [Migrate] also returns it for a tail that creates or
	// drops a constraint. This package no longer embeds the previous engine's
	// recovery (D641). The remedy is to fold the tail into the snapshot with
	// GoGraph v0.19.0, the last tagged release with the previous engine: open
	// the store, run one checkpoint with that release's
	// Checkpointer.RunCheckpoint (or close a store.DB that owns a checkpointer
	// and was given store.WithFinalCheckpoint; a plain close does not
	// checkpoint), then migrate. See docs/migration-v1.md.
	ErrTailNeedsOldRecovery = errors.New("migrate: the old WAL tail needs the previous engine's recovery")
	// ErrLogMismatch reports a transaction of the log that cannot be applied to what the
	// snapshot holds: it deletes a node that still has relationships, writes to an entity
	// that is not there. The previous engine accepted it, so the
	// snapshot is damaged or belongs to another state of the store. It wraps the store's
	// error.
	ErrLogMismatch = errors.New("migrate: the old WAL does not fit the snapshot")
	// ErrConstraintViolated reports data that violates a constraint of the store. The previous
	// engine checked constraints only for Cypher statements, so a program that writes with
	// store/txn could store it. The error names the constraint, and the node where it is
	// known; it wraps the store's error. The new store keeps every constraint, so the data
	// must be corrected, or the constraint dropped, with v0.19.0.
	ErrConstraintViolated = errors.New("migrate: the old store violates a constraint")
	// ErrTailChanged reports a replay that did not read the tail the gate
	// scan read (another transaction count or end position): the source
	// changed between the two passes. The paged store must be discarded.
	ErrTailChanged = errors.New("migrate: the old WAL tail changed after the gate scan")
	// ErrLegacyMirrorConflict reports a legacy undirected store whose two
	// directions of one edge hold different values (a property key with two
	// values, or two different relationship types): a directed relationship has
	// one value, so the migration refuses the store and leaves it unchanged.
	ErrLegacyMirrorConflict = errors.New("migrate: legacy undirected edge holds different values in its two directions")
)

// localHandleBit marks a handle the replay gives a relationship created by the
// transaction being replayed. Relationship-record ids never reach bit 63 (the
// rule store/txn's paged store relies on for its own local handles), so a
// local handle never equals the id of an existing relationship.
const localHandleBit uint64 = 1 << 63

// RelRef is one paged relationship an old edge handle was migrated to. An
// old relationship with several types became one paged relationship per type
// (user decision 551), so one handle may map to several. A RelRef is a plain
// value.
type RelRef struct {
	// Type is the relationship's type.
	Type string
	// ID is the paged relationship id.
	ID uint64
}

// TailConfig names the old store's WAL tail and how to decode it.
//
// WALPath is the old store's WAL path; SnapshotDir and Manifest its published
// snapshot (Manifest nil: no snapshot, the whole log is the history). Legacy is
// the snapshot's legacy shape (internal/snapstream Source.LegacyShape).
// Codec (required) and WeightCodec are the old store's codecs, as recovery
// takes them. Constraints and Indexes are the snapshot's schema
// (constraints.bin, indexdefs.bin), the seeds of [TailReport]'s schema.
// MaxTxnOps is the old store's per-transaction op cap, with the convention of
// recovery.Options.MaxTxnOps.
//
// A TailConfig is a plain value; the functions of this package do not retain
// it.
type TailConfig[N comparable, W any] struct {
	Codec       txn.Codec[N]
	WeightCodec txn.WeightCodec[W]
	Manifest    *snapshot.Manifest
	WALPath     string
	SnapshotDir string
	Constraints []legacylog.ConstraintRecord
	Indexes     []legacylog.IndexRecord
	MaxTxnOps   int
	Legacy      snapshot.LegacyShape
	// AcceptTornTail accepts the log that [ErrTornTail] refuses.
	AcceptTornTail bool
}

// TailReport is what a scan or replay of the tail found.
//
// Txns and Ops count the committed transactions and op frames at or above the
// snapshot's redo position; End is the end of the valid log. MaxCommitTS is the
// highest commit timestamp the log carries and SnapshotCommitTS the snapshot's
// instant: the paged store's commit-timestamp floor is their maximum.
// Constraints and Indexes are the old store's schema after the tail (the
// snapshot's sets with every CREATE/DROP of the log applied), which the bulk
// build must create; the replay applies no schema DDL. ConstraintDDL counts
// the CREATE/DROP CONSTRAINT ops of the committed transactions.
//
// Torn says where the log ends when it may lack records and TailConfig.AcceptTornTail
// accepted that; otherwise it is nil.
//
// Refs is filled by [ScanTail]: one entry per old edge handle that a committed
// transaction names by handle without an earlier transaction of the tail
// having created it — the snapshot relationships the tail references, bounded
// by the tail. ScanTail leaves every value empty; the migration appends the
// paged relationships the bulk build gave each handle it finds in the
// snapshot (ids are not preserved), and [ReplayTail] resolves those
// references through it. An empty value names no relationship. Compat
// reports a history written before rmp #3138.
//
// A TailReport is a plain value; Refs is not safe for concurrent mutation.
type TailReport struct {
	Refs             map[uint64][]RelRef
	Torn             *legacylog.Tear
	Constraints      []legacylog.ConstraintRecord
	Indexes          []legacylog.IndexRecord
	End              int64
	Txns             int
	Ops              int
	ConstraintDDL    int
	MaxCommitTS      uint64
	SnapshotCommitTS uint64
	Compat           bool
	// ByPair is filled by [ScanTail]: the tail names relationships by their endpoints.
	ByPair bool
	// PairTyped, Split and SecondType are filled by the build: the snapshot holds a relationship type
	// that was set on a pair, a relationship with several types, or a second type of a pair
	// (pairs.go).
	PairTyped, Split, SecondType bool
}

// Floor returns the commit-timestamp floor the paged store needs before the
// first replayed commit: max(SnapshotCommitTS, MaxCommitTS).
func (r *TailReport) Floor() uint64 { return max(r.SnapshotCommitTS, r.MaxCommitTS) }

// ScanTail is the gate of the tail step: it reads the old WAL from the
// snapshot's redo position to the end of the valid log, decoding every frame
// and every committed transaction (CRC, magic and version checked by the WAL
// reader, op records by store/recovery), and applies nothing. It returns
// [ErrTailNotClean] wrapping the stop reason when the previous engine's
// recovery would report the tail not clean, or when the log may lack its last records
// ([ErrTornTail], unless accepted), [ErrSourceIncomplete] when a part of it is certainly
// missing, and [ErrTailNeedsOldRecovery] when
// the tail holds a committed transaction this package cannot replay. The
// source is never written.
//
// It also fills [TailReport.Refs] and [TailReport.ConstraintDDL]. Memory: one
// set entry per relationship the tail creates and one map entry per snapshot
// handle it references, both bounded by the tail.
func ScanTail[N comparable, W any](ctx context.Context, cfg TailConfig[N, W]) (TailReport, error) {
	defer metrics.Time("internal.migrate.ScanTail").Stop()
	if err := cfg.check(); err != nil {
		return TailReport{}, err
	}
	refs := make(map[uint64][]RelRef)
	created := make(map[uint64]struct{})
	ddl, byPair := 0, false
	rep, err := scan(ctx, &cfg, func(_ context.Context, t *legacylog.TailTxn[N, W]) error {
		for i := range t.Ops {
			op := &t.Ops[i]
			switch op.Kind {
			case txn.OpCreateConstraint, txn.OpDropConstraint:
				ddl++
			case txn.OpAddEdgeH:
				created[op.Handle] = struct{}{}
			case txn.OpSetEdgeLabel, txn.OpSetEdgeProperty, txn.OpDelEdgeProperty, txn.OpRemoveEdge:
				byPair = true
			case txn.OpSetEdgeLabelByHandle, txn.OpSetEdgePropertyByHandle, txn.OpDelEdgePropertyByHandle,
				txn.OpRemoveEdgeInstanceByHandle, txn.OpRemoveEdgeByHandle:
				if _, ok := created[op.Handle]; !ok {
					refs[op.Handle] = nil
				}
			}
		}
		return nil
	})
	rep.Refs, rep.ConstraintDDL, rep.ByPair = refs, ddl, byPair
	return rep, err
}

// ReplayTail replays the old WAL tail into g, the paged store built from the
// old snapshot, and returns what it replayed. gate is the report of a
// successful [ScanTail] of the same cfg; the replay must read the same tail
// ([ErrTailChanged] otherwise).
//
// Before the first commit it raises g's commit-timestamp floor to
// [TailReport.Floor], so every replayed and later commit gets a larger
// timestamp. Several old transactions that follow one another become one transaction of g,
// applied and made durable by the paged commit path (pagedcommit), and the property writes
// of one entity in it become one version (window.go): the new log then grows with the
// values of the tail and not with the square of their number. Ops name nodes by user key; a relationship of
// the snapshot by the paged ids gate.Refs maps its old handle to (ids are not
// preserved: the bulk build assigned them); a relationship created by an
// earlier replayed transaction by the id the paged engine gave it.
//
// An old relationship split into one paged relationship per type (user
// decision 551) is resolved by this rule: a property write, a property
// removal and a deletion by its handle apply to every relationship it was
// split into, which shared its one property set and its one existence; a
// type assertion (OpSetEdgeLabelByHandle) applies to the relationship of that
// type, else to the one of the smallest type (which fails as a type change,
// as it would on an unsplit relationship); a metadata-only removal applies to
// the one of the smallest type. An op whose
// handle names no relationship the replay knows — absent from the snapshot, or
// deleted earlier in the tail — or a removal whose handle is one of another pair
// changes nothing, as the previous engine's
// replay of a handle naming no slot changed nothing; it is counted under
// internal.migrate.ReplayTail.absentHandle. Schema-DDL ops are skipped: the
// bulk build created the schema after the tail ([TailReport.Constraints],
// [TailReport.Indexes]). An op that names relationships by their endpoints applies to those
// that the previous engine's applied to (pairs.go).
//
// An op the paged record model cannot express (a relationship-type change, a
// metadata-only relationship removal) fails the replay with an error wrapping
// [txn.ErrNotSupportedByPagedStore]; one that does not fit the graph, with an error wrapping
// [ErrLogMismatch], and one that violates a constraint with [ErrConstraintViolated]. The replay stops at the first error, which
// it returns with the report so far: transactions before it are committed
// in g, so a failed migration discards g. ctx is checked before every
// transaction. Memory: one window of operations (windowBytes and one old transaction). g must have no other writer while the replay runs.
func ReplayTail[N comparable, W any](ctx context.Context, cfg TailConfig[N, W], g *paged.Graph[N, W], gate *TailReport) (TailReport, error) {
	defer metrics.Time("internal.migrate.ReplayTail").Stop()
	ctx = temporalbound.KeepStored(ctx) // the tail's values were durable: keep them (rmp #3767)
	if err := cfg.check(); err != nil {
		return TailReport{}, err
	}
	if g == nil || gate == nil {
		return TailReport{}, fmt.Errorf("%w: nil paged graph or gate report", ErrInvalidConfig)
	}
	backend, err := pagedcommit.New(g)
	if err != nil {
		return TailReport{}, fmt.Errorf("migrate: %w", err)
	}
	if f := gate.Floor(); f > 0 {
		// The replay is the store's only writer and no commit is in flight,
		// the precondition of RatchetTo.
		g.Components().Clock.RatchetTo(f)
	}
	r := newReplayer(backend, keyident.New(cfg.Codec), len(gate.Refs), cfg.Constraints, gate.Constraints)
	r.pairTyped, r.split, r.secondType = gate.PairTyped, gate.Split, gate.SecondType
	r.byPair = gate.ByPair || gate.PairTyped
	for h, refs := range gate.Refs {
		if len(refs) == 0 {
			continue
		}
		refs = slices.Clone(refs)
		slices.SortFunc(refs, func(a, b RelRef) int { return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.ID, b.ID)) })
		r.remap[h] = refs[0].ID
		if len(refs) > 1 {
			r.splits[h] = refs
		}
		if r.byPair {
			for _, ref := range refs {
				k := oldRel{handle: h, age: ref.ID}
				if ref.Type != "" {
					k.state = r.snapshotState()
				}
				r.known[ref.ID] = k
			}
		}
	}
	rep, err := scan(ctx, &cfg, r.collect)
	if err != nil {
		return rep, err
	}
	if err := r.commit(ctx); err != nil {
		return rep, err
	}
	if rep.Txns != gate.Txns || rep.End != gate.End {
		return rep, fmt.Errorf("%w: gate read %d transactions to position %d, replay %d to %d",
			ErrTailChanged, gate.Txns, gate.End, rep.Txns, rep.End)
	}
	return rep, nil
}

// check validates the configuration.
func (cfg *TailConfig[N, W]) check() error {
	if cfg.WALPath == "" {
		return fmt.Errorf("%w: empty WAL path", ErrInvalidConfig)
	}
	if cfg.Codec == nil {
		return fmt.Errorf("%w: nil node codec", ErrInvalidConfig)
	}
	return nil
}

// scan runs one [legacylog.ScanTail] over cfg's tail, calling fn per committed
// transaction after the old-semantics check, and classifies the outcome.
func scan[N comparable, W any](ctx context.Context, cfg *TailConfig[N, W], fn func(context.Context, *legacylog.TailTxn[N, W]) error) (TailReport, error) {
	src, err := legacylog.OpenTail(ctx, cfg.WALPath, cfg.SnapshotDir, cfg.Manifest)
	if err != nil {
		if errors.Is(err, legacylog.ErrForeignSnapshot) || errors.Is(err, legacylog.ErrSnapshotTooOld) ||
			errors.Is(err, legacylog.ErrMissingSnapshot) {
			return TailReport{}, fmt.Errorf("%w: %w", ErrTailNotClean, err)
		}
		if errors.Is(err, wal.ErrSegmentGap) || errors.Is(err, wal.ErrMissingControl) || errors.Is(err, wal.ErrLegacyNotSealed) {
			return TailReport{}, fmt.Errorf("%w: %w", ErrSourceIncomplete, err)
		}
		return TailReport{}, fmt.Errorf("migrate: open old WAL: %w", err)
	}
	defer func() { _ = src.Close() }() // read-only source; nothing to flush
	_, positioned := src.RedoPos()
	needsOld := ""
	switch {
	case cfg.Legacy.Undirected:
		needsOld = "legacy undirected store"
	case cfg.Legacy.Simple:
		needsOld = "legacy simple-graph store"
	case src.NeedsCompat():
		needsOld = "history written before rmp #3138"
	case cfg.Manifest != nil && !positioned:
		needsOld = "snapshot records no WAL redo position"
	}
	res, err := legacylog.ScanTail(ctx, src, legacylog.TailOptions[N, W]{
		Codec: cfg.Codec, WeightCodec: cfg.WeightCodec, MaxTxnOps: cfg.MaxTxnOps,
		Constraints: cfg.Constraints, Indexes: cfg.Indexes,
	}, func(ctx context.Context, t *legacylog.TailTxn[N, W]) error {
		if needsOld != "" {
			return fmt.Errorf("%w: %s, committed transaction at WAL frame %d", ErrTailNeedsOldRecovery, needsOld, t.Frame)
		}
		return fn(ctx, t)
	})
	rep := TailReport{
		Compat:      src.NeedsCompat(),
		Constraints: res.Constraints, Indexes: res.Indexes,
		End: res.End, Txns: res.Txns, Ops: res.Ops, MaxCommitTS: res.MaxCommitTS,
	}
	if cfg.Manifest != nil {
		rep.SnapshotCommitTS = cfg.Manifest.CommitTS
	}
	if err != nil {
		return rep, err
	}
	if res.TailErr != nil && !errors.Is(res.TailErr, wal.ErrTornFrame) {
		return rep, fmt.Errorf("%w: %w", ErrTailNotClean, res.TailErr)
	}
	if res.Tear != nil && !cfg.AcceptTornTail {
		return rep, fmt.Errorf("%w: %w: %s; if a crash left it so, open and close the store once with GoGraph v0.19.0, which recovers it, then migrate; see docs/migration-v1.md",
			ErrTailNotClean, ErrTornTail, describeTear(res.Tear))
	}
	rep.Torn = res.Tear
	return rep, nil
}

// describeTear says where the log ends and what is left out.
func describeTear(t *legacylog.Tear) string {
	s := fmt.Sprintf("%s: %s (offset %d, after %d whole records)", t.File, t.Reason, t.Offset, t.Frames)
	if t.Bytes > 0 {
		s += fmt.Sprintf("; %d bytes after it cannot be read", t.Bytes)
	}
	if t.Ops > 0 {
		s += fmt.Sprintf("; %d operations of an unfinished transaction precede it", t.Ops)
	}
	return s
}

// replayer is the apply side of one [ReplayTail]; it is owned by the
// goroutine running the replay.
type replayer[N comparable, W any] struct {
	backend *pagedcommit.Backend[N, W]
	// remap maps the old handle of every live relationship the replay can
	// name to its paged id: the snapshot relationships the tail references
	// (seeded from the gate's Refs) and those a committed replayed transaction
	// created; an entry is removed when a replayed transaction deletes it.
	remap map[uint64]uint64
	// splits holds, for a referenced snapshot handle split into several
	// relationships, all of them in ascending type order (remap holds the
	// first).
	splits map[uint64][]RelRef
	// inBatch maps the old handle of each relationship the window creates to its local
	// handle, and local holds these relationships, by the local sequence minus one.
	inBatch map[uint64]uint64
	local   []*localRel[N]
	// cons are the constraints of the store.
	cons []legacylog.ConstraintRecord
	// ops is the window: the operations of old transactions first to last that are not
	// committed yet, of about size bytes. sorted is where they are ordered.
	ops, sorted []txn.Op[N, W]
	order       *orderer[N, W]
	size, txns  int
	window      int // the size from which the window is committed
	first, last oldTxn
	old         oldTxn // the transaction that is read
	committing  bool   // an error is that of a commit, which names its transactions

	// What the operations on pairs need (pairs.go). byPair reports that there are any, or that
	// a removal can have the effect of one; without them the rest stays empty.
	byPair, pairTyped, split, secondType bool
	// creations counts the relationships the tail created.
	creations uint64
	// known holds, by their ids, the relationships of the store that the tail created or
	// names by handle; one that is not there is an unnamed one of the snapshot.
	known map[uint64]oldRel
	// gone holds the relationships of the store that the window removes, localOf the places
	// in local of those of a pair, and models the pairs the window asked for.
	gone    map[uint64]struct{}
	localOf *keyident.Map[[2]N, []int]
	models  *keyident.Map[[2]N, []*pairRel]
	keys    *keyident.Keys[N]
}

// newReplayer returns a replayer that knows no relationship yet, with room for refs, of a
// store with the constraints of sets.
func newReplayer[N comparable, W any](b *pagedcommit.Backend[N, W], keys *keyident.Keys[N], refs int, sets ...[]legacylog.ConstraintRecord) *replayer[N, W] {
	return &replayer[N, W]{
		backend: b, window: windowBytes,
		remap:   make(map[uint64]uint64, refs),
		splits:  make(map[uint64][]RelRef),
		inBatch: make(map[uint64]uint64),
		order:   newOrderer[N, W](keys, sets...),
		cons:    slices.Concat(sets...),
		known:   make(map[uint64]oldRel),
		gone:    make(map[uint64]struct{}),
		localOf: keyident.NewPairMap[N, []int](keys),
		models:  keyident.NewPairMap[N, []*pairRel](keys),
		keys:    keys,
	}
}

// oldTxn names an old transaction in an error.
type oldTxn struct {
	seq   uint64
	frame int
}

// collect adds one old committed transaction to the window, and commits a full one.
func (r *replayer[N, W]) collect(ctx context.Context, t *legacylog.TailTxn[N, W]) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	metrics.IncCounter("internal.migrate.ReplayTail.txns", 1)
	r.old = oldTxn{t.TxnSeq, t.Frame}
	for i := range t.Ops {
		if err := r.add(ctx, t.Ops[i]); err != nil {
			if r.committing {
				return err // it names its transactions
			}
			return fmt.Errorf("migrate: replay old transaction %d (WAL frame %d): %w", t.TxnSeq, t.Frame, err)
		}
	}
	if r.size < r.window {
		return nil
	}
	return r.commit(ctx)
}

// push adds op to the window.
func (r *replayer[N, W]) push(op *txn.Op[N, W]) {
	if len(r.ops) == 0 {
		r.first, r.txns = r.old, 0
	}
	if r.txns == 0 || r.last != r.old {
		r.txns++
	}
	r.last = r.old
	r.ops = append(r.ops, *op)
	r.size += opSize(op)
}

// add adds what one operation of an old transaction does to the window.
func (r *replayer[N, W]) add(ctx context.Context, op txn.Op[N, W]) error {
	pair := [2]N{op.Src, op.Dst}
	switch op.Kind {
	case txn.OpCreateConstraint, txn.OpDropConstraint, txn.OpCreateIndex, txn.OpDropIndex:
		return nil
	}
	if !r.keys.EqualsItself(op.Src) || !r.keys.EqualsItself(op.Dst) {
		// The previous engine never found such a key again: each operation that names one made a
		// node of its own, and the paged engine has one node for a key. A snapshot with one of them
		// is migrated, one with more is refused (bulk.ErrDuplicateKey).
		return fmt.Errorf("%w: a node key that holds a NaN", ErrTailNeedsOldRecovery)
	}
	switch op.Kind {
	case txn.OpAddEdge:
		var zero W
		op.Weight = zero
		if err := r.createdRel(ctx, &op, 0); err != nil {
			return err
		}
	case txn.OpAddEdgeWeighted:
		if err := r.createdRel(ctx, &op, 0); err != nil {
			return err
		}
	case txn.OpAddEdgeH:
		if err := r.createdRel(ctx, &op, op.Handle); err != nil {
			return err
		}
	case txn.OpSetEdgeProperty, txn.OpDelEdgeProperty:
		return r.pairProps(ctx, op)
	case txn.OpSetEdgeLabel:
		return r.typePair(ctx, pair, op.Label)
	case txn.OpRemoveEdge:
		return r.removeFirst(ctx, op)
	case txn.OpSetEdgeLabelByHandle, txn.OpRemoveEdgeInstanceByHandle:
		h, ok := r.resolve(op.Handle)
		if !ok {
			metrics.IncCounter("internal.migrate.ReplayTail.absentHandle", 1)
			return nil
		}
		refs, split := r.splits[op.Handle]
		if split && op.Kind == txn.OpSetEdgeLabelByHandle {
			if r.pairTyped {
				// It took the types that the pair had given to the relationship from it.
				return fmt.Errorf("%w: a type for one of the relationships of several types", ErrTailNeedsOldRecovery)
			}
			for _, ref := range refs {
				if ref.Type == op.Label {
					h = ref.ID
					break
				}
			}
		}
		old := op.Handle
		op.Handle = h
		if op.Kind == txn.OpSetEdgeLabelByHandle && !split {
			if done, err := r.typeByHandle(ctx, &op, old); done || err != nil {
				return err
			}
		}
	case txn.OpSetEdgePropertyByHandle, txn.OpDelEdgePropertyByHandle, txn.OpRemoveEdgeByHandle:
		h, ok := r.resolve(op.Handle)
		if !ok {
			metrics.IncCounter("internal.migrate.ReplayTail.absentHandle", 1)
			return nil
		}
		refs, split := r.splits[op.Handle]
		if op.Kind == txn.OpRemoveEdgeByHandle {
			// The previous engine logged a removal with a pair that the handle is not
			// of, and removed nothing. It refused the other operations by handle then,
			// so the log holds none of them (rmp #4077).
			ok, err := r.joins(ctx, &op, h)
			if err != nil {
				return err
			}
			if !ok {
				metrics.IncCounter("internal.migrate.ReplayTail.absentHandle", 1)
				return nil
			}
			// An operation after it names no relationship.
			delete(r.inBatch, op.Handle)
			delete(r.remap, op.Handle)
			delete(r.splits, op.Handle)
		}
		if !split {
			refs = []RelRef{{ID: h}}
		}
		for _, ref := range refs {
			op.Handle = ref.ID
			r.push(&op)
			if op.Kind != txn.OpRemoveEdgeByHandle {
				continue
			}
			if !r.byPair {
				r.removedRel(pair, ref.ID)
			} else if err := r.giveBack(ctx, pair, ref.ID); err != nil {
				return err
			}
		}
		return nil
	}
	r.push(&op)
	return nil
}

// commit replays the window as one paged transaction and empties it.
func (r *replayer[N, W]) commit(ctx context.Context) error {
	if len(r.ops) == 0 {
		return nil
	}
	r.committing = true
	r.sorted = r.order.order(r.sorted[:0], r.ops)
	err := r.backend.CommitOpsCreated(ctx, r.sorted, r.created)
	if cap(r.ops) > maxKeptOps {
		r.ops, r.sorted = nil, nil
	}
	clear(r.ops)
	clear(r.sorted)
	r.ops = r.ops[:0]
	if err != nil {
		err = violation[N](r.cons, nil, err)
		for _, m := range []error{paged.ErrNodeHasRelationships, paged.ErrNodeNotFound, paged.ErrRelNotFound} {
			if errors.Is(err, m) {
				err = fmt.Errorf("%w: %w", ErrLogMismatch, err)
				break
			}
		}
		if r.txns > 1 {
			return fmt.Errorf("migrate: replay old transactions %d to %d (WAL frames %d to %d): %w", r.first.seq, r.last.seq, r.first.frame, r.last.frame, err)
		}
		return fmt.Errorf("migrate: replay old transaction %d (WAL frame %d): %w", r.last.seq, r.last.frame, err)
	}
	for id := range r.gone {
		delete(r.known, id)
	}
	clear(r.gone)
	r.localOf.Clear()
	r.models.Clear()
	clear(r.inBatch)
	clear(r.local)
	r.local = r.local[:0]
	r.size, r.txns = 0, 0
	r.committing = false
	return nil
}

// joins reports whether the pair of op is that of the relationship h, which [replayer.resolve]
// returned.
func (r *replayer[N, W]) joins(ctx context.Context, op *txn.Op[N, W], h uint64) (bool, error) {
	if h&localHandleBit != 0 {
		p := r.localAt(h).pair
		return r.keys.Same(p[0], op.Src) && r.keys.Same(p[1], op.Dst), nil
	}
	// It is in the store since an earlier window, and so are its ends.
	return r.backend.Joins(ctx, op.Src, op.Dst, h)
}

// resolve returns the handle the paged commit path must see for old handle h:
// the local handle of a relationship the window creates, or the paged id
// of a snapshot relationship or of one an earlier replayed transaction
// created. ok is false when h names no relationship the replay knows.
func (r *replayer[N, W]) resolve(h uint64) (uint64, bool) {
	if l, ok := r.inBatch[h]; ok {
		return l, true
	}
	id, ok := r.remap[h]
	return id, ok
}

// created records the paged id of a relationship the committed transaction
// created under local handle local.
func (r *replayer[N, W]) created(local, id uint64) {
	seq := local &^ localHandleBit
	if local&localHandleBit == 0 || seq == 0 || seq > uint64(len(r.local)) {
		return
	}
	l := r.localAt(local)
	if l.old != 0 {
		r.remap[l.old] = id
	}
	if r.byPair {
		r.known[id] = oldRel{handle: l.old, age: l.age, state: l.state}
	}
}
