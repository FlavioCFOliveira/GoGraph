package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// Errors of the tail step.
var (
	// ErrInvalidConfig reports a [TailConfig] without a WAL path or a node
	// codec, or a [ReplayTail] without a paged graph or a gate report.
	ErrInvalidConfig = errors.New("migrate: invalid tail configuration")
	// ErrTailNotClean reports an old WAL tail that the previous engine's
	// recovery would classify as not clean ([recovery.Result.IsClean] false):
	// genuine corruption, a committed transaction with an undecodable op, an
	// over-cap transaction, or a snapshot that does not reach the log. It
	// wraps the stop reason. Nothing is migrated from such a store.
	ErrTailNotClean = errors.New("migrate: the old WAL tail is not clean")
	// ErrTailNeedsOldRecovery reports a tail holding a committed transaction
	// whose old semantics only the previous engine's in-memory recovery
	// implements: a legacy undirected or simple-graph store, a history written
	// before rmp #3138, or a snapshot that records no WAL redo position (the
	// log may overlap the image, which only an idempotent replay onto the old
	// graph tolerates). Opening the store once with the previous release
	// checkpoints the tail under the snapshot; the store can then be migrated.
	ErrTailNeedsOldRecovery = errors.New("migrate: the old WAL tail needs the previous engine's recovery")
	// ErrTailChanged reports a replay that did not read the tail the gate
	// scan read (another transaction count or end position): the source
	// changed between the two passes. The paged store must be discarded.
	ErrTailChanged = errors.New("migrate: the old WAL tail changed after the gate scan")
)

// localHandleBit marks a handle the replay gives a relationship created by the
// transaction being replayed. Relationship-record ids never reach bit 63 (the
// rule store/txn's paged store relies on for its own local handles), so a
// local handle never equals the id of an existing relationship.
const localHandleBit uint64 = 1 << 63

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
	Constraints []recovery.ConstraintRecord
	Indexes     []recovery.IndexRecord
	MaxTxnOps   int
	Legacy      snapshot.LegacyShape
}

// TailReport is what a scan or replay of the tail found.
//
// Txns and Ops count the committed transactions and op frames at or above the
// snapshot's redo position; End is the end of the valid log. MaxCommitTS is the
// highest commit timestamp the log carries and SnapshotCommitTS the snapshot's
// instant: the paged store's commit-timestamp floor is their maximum.
// Constraints and Indexes are the old store's schema after the tail (the
// snapshot's sets with every CREATE/DROP of the log applied), which the bulk
// build must create; the replay applies no schema DDL. A TailReport is a plain
// value.
type TailReport struct {
	Constraints      []recovery.ConstraintRecord
	Indexes          []recovery.IndexRecord
	End              int64
	Txns             int
	Ops              int
	MaxCommitTS      uint64
	SnapshotCommitTS uint64
}

// Floor returns the commit-timestamp floor the paged store needs before the
// first replayed commit: max(SnapshotCommitTS, MaxCommitTS).
func (r *TailReport) Floor() uint64 { return max(r.SnapshotCommitTS, r.MaxCommitTS) }

// ScanTail is the gate of the tail step: it reads the old WAL from the
// snapshot's redo position to the end of the valid log, decoding every frame
// and every committed transaction (CRC, magic and version checked by the WAL
// reader, op records by store/recovery), and applies nothing. It returns
// [ErrTailNotClean] wrapping the stop reason when the previous engine's
// recovery would report the tail not clean, and [ErrTailNeedsOldRecovery] when
// the tail holds a committed transaction this package cannot replay. The
// source is never written.
func ScanTail[N comparable, W any](ctx context.Context, cfg TailConfig[N, W]) (TailReport, error) {
	defer metrics.Time("internal.migrate.ScanTail").Stop()
	if err := cfg.check(); err != nil {
		return TailReport{}, err
	}
	return scan(ctx, &cfg, func(context.Context, *recovery.TailTxn[N, W]) error { return nil })
}

// ReplayTail replays the old WAL tail into g, the paged store built from the
// old snapshot, and returns what it replayed. gate is the report of a
// successful [ScanTail] of the same cfg; the replay must read the same tail
// ([ErrTailChanged] otherwise).
//
// Before the first commit it raises g's commit-timestamp floor to
// [TailReport.Floor], so every replayed and later commit gets a larger
// timestamp; the old commit order is preserved because the transactions are
// committed one at a time, in log order. Each old committed transaction
// becomes one transaction of g, applied and made durable by the paged commit
// path (pagedcommit): it is visible whole once its commit returns, and a
// failure leaves nothing of it. Ops name nodes by user key; a relationship of
// the snapshot by its record id, which the bulk build set to the old edge
// handle; a relationship created by an earlier replayed transaction by the id
// the paged engine gave it. Schema-DDL ops are skipped: the bulk build created
// the schema after the tail ([TailReport.Constraints], [TailReport.Indexes]).
//
// An op the paged record model cannot express (a relationship-type change, a
// metadata-only relationship removal) fails the replay with an error wrapping
// [txn.ErrNotSupportedByPagedStore]. The replay stops at the first error, which
// it returns with the report so far: the transactions before it are committed
// in g, so a failed migration discards g. ctx is checked before every
// transaction. g must have no other writer while the replay runs.
func ReplayTail[N comparable, W any](ctx context.Context, cfg TailConfig[N, W], g *paged.Graph[N, W], gate *TailReport) (TailReport, error) {
	defer metrics.Time("internal.migrate.ReplayTail").Stop()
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
	r := &replayer[N, W]{
		backend: backend,
		remap:   make(map[uint64]uint64),
		inBatch: make(map[uint64]uint64),
	}
	rep, err := scan(ctx, &cfg, r.commit)
	if err != nil {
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

// scan runs one [recovery.ScanTail] over cfg's tail, calling fn per committed
// transaction after the old-semantics check, and classifies the outcome.
func scan[N comparable, W any](ctx context.Context, cfg *TailConfig[N, W], fn func(context.Context, *recovery.TailTxn[N, W]) error) (TailReport, error) {
	src, err := recovery.OpenTail(cfg.WALPath, cfg.SnapshotDir, cfg.Manifest)
	if err != nil {
		if errors.Is(err, recovery.ErrForeignSnapshot) || errors.Is(err, recovery.ErrSnapshotTooOld) ||
			errors.Is(err, recovery.ErrMissingSnapshot) {
			return TailReport{}, fmt.Errorf("%w: %w", ErrTailNotClean, err)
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
	res, err := recovery.ScanTail(ctx, src, recovery.TailOptions[N, W]{
		Codec: cfg.Codec, WeightCodec: cfg.WeightCodec, MaxTxnOps: cfg.MaxTxnOps,
		Constraints: cfg.Constraints, Indexes: cfg.Indexes,
	}, func(ctx context.Context, t *recovery.TailTxn[N, W]) error {
		if needsOld != "" {
			return fmt.Errorf("%w: %s, committed transaction at WAL frame %d", ErrTailNeedsOldRecovery, needsOld, t.Frame)
		}
		return fn(ctx, t)
	})
	rep := TailReport{
		Constraints: res.Constraints, Indexes: res.Indexes,
		End: res.End, Txns: res.Txns, Ops: res.Ops, MaxCommitTS: res.MaxCommitTS,
	}
	if cfg.Manifest != nil {
		rep.SnapshotCommitTS = cfg.Manifest.CommitTS
	}
	if err != nil {
		return rep, err
	}
	if !res.IsClean() {
		return rep, fmt.Errorf("%w: %w", ErrTailNotClean, res.TailErr)
	}
	return rep, nil
}

// replayer is the apply side of one [ReplayTail]; it is owned by the
// goroutine running the replay.
type replayer[N comparable, W any] struct {
	backend *pagedcommit.Backend[N, W]
	// remap maps the old handle of every relationship a committed replayed
	// transaction created, and no later one deleted, to its paged id.
	remap map[uint64]uint64
	// inBatch maps the old handle of each relationship the transaction being
	// replayed creates to its local handle; localOld is the inverse, indexed
	// by the local sequence minus one. removed lists the old handles of
	// earlier-created relationships the transaction deletes.
	inBatch  map[uint64]uint64
	localOld []uint64
	removed  []uint64
	ops      []txn.Op[N, W]
}

// commit replays one old committed transaction as one paged transaction.
func (r *replayer[N, W]) commit(ctx context.Context, t *recovery.TailTxn[N, W]) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clear(r.inBatch)
	r.localOld, r.removed = r.localOld[:0], r.removed[:0]
	ops := r.ops[:0]
	for i := range t.Ops {
		op := t.Ops[i]
		switch op.Kind {
		case txn.OpCreateConstraint, txn.OpDropConstraint, txn.OpCreateIndex, txn.OpDropIndex:
			continue
		case txn.OpAddEdgeH:
			r.localOld = append(r.localOld, op.Handle)
			local := localHandleBit | uint64(len(r.localOld))
			r.inBatch[op.Handle] = local
			op.Handle = local
		case txn.OpSetEdgeLabelByHandle, txn.OpSetEdgePropertyByHandle, txn.OpDelEdgePropertyByHandle,
			txn.OpRemoveEdgeInstanceByHandle:
			op.Handle = r.resolve(op.Handle)
		case txn.OpRemoveEdgeByHandle:
			if _, ok := r.inBatch[op.Handle]; !ok {
				r.removed = append(r.removed, op.Handle)
			}
			op.Handle = r.resolve(op.Handle)
		}
		ops = append(ops, op)
	}
	r.ops = ops
	if len(ops) == 0 {
		return nil
	}
	err := r.backend.CommitOpsCreated(ctx, ops, r.created)
	clear(ops)
	if err != nil {
		return fmt.Errorf("migrate: replay old transaction %d (WAL frame %d): %w", t.TxnSeq, t.Frame, err)
	}
	for _, h := range r.removed {
		delete(r.remap, h)
	}
	metrics.IncCounter("internal.migrate.ReplayTail.txns", 1)
	return nil
}

// resolve returns the handle the paged commit path must see for old handle h:
// the local handle of a relationship the transaction creates, the paged id of
// one an earlier replayed transaction created, or h itself, the record id the
// bulk build gave a snapshot relationship.
func (r *replayer[N, W]) resolve(h uint64) uint64 {
	if l, ok := r.inBatch[h]; ok {
		return l
	}
	if id, ok := r.remap[h]; ok {
		return id
	}
	return h
}

// created records the paged id of a relationship the committed transaction
// created under local handle local.
func (r *replayer[N, W]) created(local, id uint64) {
	seq := local &^ localHandleBit
	if local&localHandleBit == 0 || seq == 0 || seq > uint64(len(r.localOld)) {
		return
	}
	r.remap[r.localOld[seq-1]] = id
}
