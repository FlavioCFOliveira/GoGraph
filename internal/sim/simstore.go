package sim

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// defaultSimStoreDir is the SimDisk directory a [SimStore] lives in when its
// configuration names none.
const defaultSimStoreDir = "db"

// simStoreCloseTimeout bounds the Close of a store, crashed or not: a Close
// that does not return within it is reported as an error, never waited on.
const simStoreCloseTimeout = 30 * time.Second

// simStoreConfig describes the store a [SimStore] is opened with. The engine is
// fixed to string keys and float64 weights, the specialisation the Cypher
// engine takes.
type simStoreConfig struct {
	// dir is the store directory on the disk; empty selects
	// [defaultSimStoreDir].
	dir string
	// maxTxnOps is the per-transaction operation cap of the transactional
	// store: 0 selects txn.DefaultMaxTxnOps, a negative value disables it.
	maxTxnOps int
	// syncLatency, when non-nil, delays every WAL fsync of the store by a
	// seeded random duration (paged.Options.SyncLatency): it restores the
	// fsync window a real device has, which an in-memory disk closes.
	syncLatency *wal.SyncLatency
}

// storeDir is the directory the store lives in.
func (c simStoreConfig) storeDir() string {
	if c.dir == "" {
		return defaultSimStoreDir
	}
	return c.dir
}

// defaultSimStoreConfig is the configuration of the standalone SimStore tests
// and of the crash-mode [Simulator]: the default directory and the production
// per-transaction cap.
func defaultSimStoreConfig() simStoreConfig { return simStoreConfig{} }

// simulatorStoreConfig is the configuration the crash-mode [Simulator] opens
// its store with.
func simulatorStoreConfig() simStoreConfig { return defaultSimStoreConfig() }

// simStoreOptions is the paged-engine configuration of every [SimStore]: a
// small page cache (eviction write-back happens under ordinary workloads), few
// undo streams, the smallest WAL buffer, and no background checkpoint — the
// simulator checkpoints explicitly ([SimStore.Checkpoint]) so a run's
// checkpoints are a function of its seed.
func simStoreOptions() *paged.Options {
	return &paged.Options{
		PageCacheBytes:     2 << 20,
		Streams:            16,
		WALBufferBytes:     wal.MinBufferBytes,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Label:              "sim-store",
	}
}

func simStoreGraphConfig() paged.Config[string, float64] {
	return paged.Config[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// SimStore is the production persistence stack of store.OpenPagedCtx — the
// paged engine (graph/lpg/paged), its transactional store
// (store/txn/pagedcommit) and a store-backed [cypher.Engine] — whose data files
// and write-ahead log live on an in-memory [SimDisk] (sprint 382 task 3476).
// A crash of the disk is a crash of the store, and [OpenSimStore] reopens the
// surviving image through the engine's own recovery (redo from the last
// checkpoint, loser rollback).
//
// # Concurrency contract
//
// SimStore's own methods are NOT safe for concurrent use; the simulator drives
// them from one goroutine. The engine it returns ([SimStore.Engine]) is as safe
// for concurrent use as any [cypher.Engine].
//
//nolint:revive // "Sim" prefix is the DST harness naming scheme (see SimDisk).
type SimStore struct {
	disk   *SimDisk
	pg     *paged.Graph[string, float64]
	store  *txn.Store[string, float64]
	engine *cypher.Engine
	cfg    simStoreConfig
	// outcome is what the open's recovery restored; nil for a store whose WAL
	// held no frame.
	outcome *recovery.PagedOutcome
}

// OpenSimStore opens the store at cfg's directory on disk, creating an empty
// one when the directory is absent, and returns it started. A reopen runs the
// paged engine's recovery over what the disk holds; a WAL that does not end
// cleanly, or any other recovery failure, is returned as an error and nothing
// stays open.
func OpenSimStore(disk *SimDisk, cfg simStoreConfig) (*SimStore, error) {
	if disk == nil {
		return nil, errors.New("sim: OpenSimStore: nil disk")
	}
	ctx := context.Background()
	dir := cfg.storeDir()
	if !disk.Exists(dir) {
		weight, err := record.DetectWeightEncoding[float64](txn.NewFloat64WeightCodec(), record.WeightCopyDefault)
		if err != nil {
			return nil, fmt.Errorf("sim: OpenSimStore: weight codec: %w", err)
		}
		if err := CreatePagedStore(ctx, disk, dir, weight); err != nil {
			return nil, fmt.Errorf("sim: OpenSimStore: %w", err)
		}
	}
	opts := simStoreOptions()
	opts.SyncLatency = cfg.syncLatency
	g, err := OpenSimPaged(ctx, disk, dir, simStoreGraphConfig(), opts)
	if err != nil {
		return nil, err
	}
	lg, err := lpg.NewWithBackend[string, float64](g)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("sim: OpenSimStore: graph: %w", err), closePaged(g))
	}
	st, err := pagedcommit.NewStore(lg, txn.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}, simMaxTxnOpsOption(cfg.maxTxnOps))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("sim: OpenSimStore: transactional store: %w", err), closePaged(g))
	}
	return &SimStore{
		disk:    disk,
		pg:      g,
		store:   st,
		engine:  cypher.NewEngineWithStore(st),
		cfg:     cfg,
		outcome: g.Components().Recovery,
	}, nil
}

// simMaxTxnOpsOption maps the simulator's maxTxnOps convention (0 -> default,
// <0 -> unlimited) onto the transactional store's: 0 -> default,
// [txn.MaxTxnOpsUnlimited] -> no cap, positive verbatim.
func simMaxTxnOpsOption(maxTxnOps int) int {
	if maxTxnOps < 0 {
		return txn.MaxTxnOpsUnlimited
	}
	return maxTxnOps
}

// closePaged closes g within [simStoreCloseTimeout].
func closePaged(g *paged.Graph[string, float64]) error {
	ctx, cancel := context.WithTimeout(context.Background(), simStoreCloseTimeout)
	defer cancel()
	return g.Close(ctx)
}

// Config returns the configuration the store was opened with; it survives a
// crash so the store can be reopened with the same layout.
func (s *SimStore) Config() simStoreConfig { return s.cfg }

// Engine returns the store-backed Cypher engine.
func (s *SimStore) Engine() *cypher.Engine { return s.engine }

// Paged returns the store-backed graph of the paged engine.
func (s *SimStore) Paged() *paged.Graph[string, float64] { return s.pg }

// Store returns the transactional store the engine commits through.
func (s *SimStore) Store() *txn.Store[string, float64] { return s.store }

// WAL returns the store's write-ahead-log writer, for oracles that read its
// own view of durability (durable offset, statistics). It is owned by the
// store: a caller only reads it.
func (s *SimStore) WAL() *wal.Writer {
	if s.pg == nil {
		return nil
	}
	return s.pg.Components().WAL
}

// WALPath returns the base path of the store's write-ahead log on the disk
// (control file and segment directory), empty for a closed or crashed store.
func (s *SimStore) WALPath() string {
	if s.pg == nil {
		return ""
	}
	return s.pg.Components().WALPath
}

// simStoreWALPath returns the base path of the write-ahead log of the store
// opened with cfg: what [SimStore.WALPath] returns while it is open, and what a
// test reads after a crash.
func simStoreWALPath(cfg simStoreConfig) string {
	return path.Join(cfg.storeDir(), paged.WALFileName)
}

// Dir returns the store directory on the disk.
func (s *SimStore) Dir() string { return s.cfg.storeDir() }

// Recovery returns what the open's recovery restored, nil when the WAL held
// no frame.
func (s *SimStore) Recovery() *recovery.PagedOutcome { return s.outcome }

// WALOps reports how many committed transactions the open's recovery redid:
// the COMMIT records it scanned past the redo position (0 for a fresh store,
// or for one whose every commit precedes its last checkpoint's redo position).
func (s *SimStore) WALOps() int {
	if s.outcome == nil {
		return 0
	}
	return int(s.outcome.Stats.Commits)
}

// Clean reports whether the open's recovery stopped at a clean log end (a
// benign torn final frame is clean). An unclean log is refused by the open, so
// an open store is always clean; the method keeps the oracle explicit.
func (s *SimStore) Clean() bool { return s.outcome == nil || s.outcome.IsClean() }

// RecoveredMaxCommitTS reports the clock floor the open's recovery restored:
// the highest durable commit timestamp. It is 0 when nothing was recovered.
func (s *SimStore) RecoveredMaxCommitTS() uint64 {
	if s.outcome == nil {
		return 0
	}
	return s.outcome.MaxCommitTS
}

// ClockNow reports the MVCC clock's read timestamp: read immediately after a
// reopen it is the recovered floor; during a run it advances with every
// published commit.
func (s *SimStore) ClockNow() uint64 {
	if s.pg == nil {
		return 0
	}
	return s.pg.Components().Clock.ReadTS()
}

// ActiveSnapshots reports how many readers and writers are registered with
// the MVCC horizon: every open snapshot and transaction holds one slot.
func (s *SimStore) ActiveSnapshots() int {
	if s.pg == nil {
		return 0
	}
	return s.pg.Components().Horizon.Active()
}

// Crash models a HOST crash; it is [SimStore.CrashHost].
func (s *SimStore) Crash() { s.CrashHost() }

// CrashHost models a power failure: the disk keeps only what a successful
// fsync made durable ([SimDisk.CrashHost]), and the store's goroutines are
// stopped without any of its I/O reaching the image (every I/O of the crashed
// incarnation fails). The SimStore must not be used afterwards; reopen with
// [OpenSimStore].
func (s *SimStore) CrashHost() {
	if s.disk != nil {
		s.disk.CrashHost()
	}
	s.abandon()
}

// CrashProcess models a SIGKILL: every byte written survives, fsynced or not
// ([SimDisk.CrashProcess]); the in-memory state of the process is lost.
func (s *SimStore) CrashProcess() {
	if s.disk != nil {
		s.disk.CrashProcess()
	}
	s.abandon()
}

// abandon stops the goroutines of a crashed store: its disk incarnation is
// gone, so Close fails every I/O and only releases goroutines and memory. The
// context is already cancelled: the transactions of the dead process never
// end, and Close must not wait for them (it stops every goroutine whatever
// its context; the context bounds only its waits).
func (s *SimStore) abandon() {
	if s.pg != nil {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = s.pg.Close(ctx) // the crashed store's I/O is dead: an error is the expected outcome
	}
	s.pg, s.store, s.engine = nil, nil, nil
}

// Checkpoint runs one synchronous checkpoint of the paged engine: every dirty
// page flushed and fsynced, a checkpoint record written, the WAL prefix before
// its redo position released.
func (s *SimStore) Checkpoint() error {
	if s.pg == nil {
		return errors.New("sim: Checkpoint on a closed or crashed store")
	}
	if err := s.pg.Components().Checkpoint.RunOnce(context.Background()); err != nil {
		return fmt.Errorf("sim: checkpoint: %w", err)
	}
	return nil
}

// Close shuts the store down cleanly (the engine's shutdown, final checkpoint
// included). Closing a closed or crashed store is a no-op.
func (s *SimStore) Close() error {
	if s.pg == nil {
		return nil
	}
	err := closePaged(s.pg)
	s.pg, s.store, s.engine = nil, nil, nil
	return err
}

// simPagedCloser adapts a paged store to [io.Closer] — the shape a Bolt
// server's Options.Closer takes — with a bounded close.
type simPagedCloser struct{ g *paged.Graph[string, float64] }

// Close closes the store within [simStoreCloseTimeout]; it is idempotent.
func (c simPagedCloser) Close() error { return closePaged(c.g) }

// simStoreClosedErr reports whether err is a closed store's refusal of a new
// transaction: the paged store's [paged.ErrClosed], or its WAL's
// [wal.ErrWriterClosed].
func simStoreClosedErr(err error) bool {
	return errors.Is(err, paged.ErrClosed) || errors.Is(err, wal.ErrWriterClosed)
}
