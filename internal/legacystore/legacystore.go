// Package legacystore opens a store directory in the legacy snapshot + WAL
// format with the old in-memory engine, for reading and writing.
//
// Migration-only; retires with internal/migrate. [store.OpenCtx] opens only
// the paged format and refuses a legacy directory with store.ErrLegacyFormat.
// This package keeps the legacy open sequence that store.OpenCtx ran before
// sprint 382 decision D632, so the migration's test fixtures, the crash
// scenarios that migrate a legacy store, and the tests of the legacy recovery
// can still produce and reopen legacy stores. It is not a runtime path:
// nothing outside those producers and tests imports it.
//
// [OpenCtx] runs, in order: recovery ([recovery.OpenCtx]) of the snapshot, if
// any, and the WAL tail; the clean gate (a recovery that is not clean is
// refused with an error wrapping [store.ErrUncleanRecovery] and the
// recovery's TailErr, and nothing is opened for writing); the WAL open for
// append ([wal.OpenWithSyncLatency]), which takes the directory's WAL lock;
// and the transactional store built from the recovery result
// ([recovery.Result.NewStoreCapped]). The returned [Opened] embeds a
// [store.DB] whose Close closes the WAL under the store's commit lock, after
// the store's id reservations are closed.
//
// A legacy checkpoint (snapshot capture, publish, WAL truncation) is taken
// with the snapshot checkpointer of store/checkpoint, wired to
// [Opened.Graph], [Opened.WAL] and [Opened.Store].
package legacystore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// walFileName is the WAL's file name inside a store directory.
const walFileName = "wal"

// Options configures [OpenCtx]. It is a plain configuration value.
type Options[N comparable, W any] struct {
	// Codec serialises node identifiers; required. It must be the codec the
	// directory was written with: it replays the WAL and encodes every later
	// append.
	Codec txn.Codec[N]
	// WeightCodec serialises edge weights: non-nil for a weight-codec store,
	// nil for a codec-only store.
	WeightCodec txn.WeightCodec[W]
	// ReplayMaxTxnOps bounds the ops recovery buffers for one transaction
	// ([recovery.Options.MaxTxnOps]).
	ReplayMaxTxnOps int
	// MaxTxnOps is the producer's per-transaction op cap, clamped to the
	// replay bound by [recovery.Result.NewStoreCapped].
	MaxTxnOps int
	// ResumeTxnSeq is an optional floor for the transaction sequence, ratcheted
	// with the recovered [recovery.Result.MaxTxnSeq].
	ResumeTxnSeq uint64
	// SyncLatency, when non-nil, delays every WAL data and directory fsync by
	// a seeded random duration ([wal.SyncLatency]); a testing instrument.
	SyncLatency *wal.SyncLatency
}

// Opened is a legacy store directory opened for reading and writing.
//
// Concurrency: Opened is safe for concurrent use. Its accessors return values
// fixed at open; the [txn.Store] and [lpg.Graph] carry their own contracts.
// Close is safe from any number of goroutines, as documented on [store.DB].
type Opened[N comparable, W any] struct {
	*store.DB
	st   *txn.Store[N, W]
	wlog *wal.Writer
	res  recovery.Result[N, W]
}

// Store returns the transactional store bound to the WAL.
func (o *Opened[N, W]) Store() *txn.Store[N, W] { return o.st }

// Graph returns the recovered in-memory graph; it is Store().Graph().
func (o *Opened[N, W]) Graph() *lpg.Graph[N, W] { return o.st.Graph() }

// WAL returns the WAL writer the store appends to. The embedded [store.DB]
// owns it; do not close it directly.
func (o *Opened[N, W]) WAL() *wal.Writer { return o.wlog }

// Recovery returns the recovery result the store was built from.
func (o *Opened[N, W]) Recovery() recovery.Result[N, W] { return o.res }

// Open is [OpenCtx] with a background context.
func Open[N comparable, W any](dir string, opts Options[N, W]) (*Opened[N, W], error) {
	return OpenCtx(context.Background(), dir, opts)
}

// OpenCtx opens, or creates when dir is absent or empty, the legacy store in
// dir (see the package documentation for the sequence). It must not run
// concurrently with another open of the same directory; a second process
// fails at the WAL lock with [wal.ErrWALLocked].
func OpenCtx[N comparable, W any](ctx context.Context, dir string, opts Options[N, W]) (*Opened[N, W], error) {
	if dir == "" {
		return nil, errors.New("legacystore: open: empty directory")
	}
	if opts.Codec == nil {
		return nil, fmt.Errorf("legacystore: open %q: nil codec", dir)
	}
	res, err := recovery.OpenCtx(ctx, dir, recovery.Options[N, W]{
		Codec:       opts.Codec,
		WeightCodec: opts.WeightCodec,
		MaxTxnOps:   opts.ReplayMaxTxnOps,
	})
	if err != nil && res.IsClean() {
		return nil, fmt.Errorf("legacystore: open %q: recover: %w", dir, err)
	}
	if !res.IsClean() {
		tailErr := res.TailErr
		if err != nil {
			tailErr = err
		}
		if res.Graph != nil {
			_ = res.Graph.CloseCtx(context.WithoutCancel(ctx)) // a refused graph; its error adds nothing to the refusal
		}
		return nil, fmt.Errorf("legacystore: open %q: %w: %w", dir, store.ErrUncleanRecovery, tailErr)
	}
	wlog, err := wal.OpenWithSyncLatency(filepath.Join(dir, walFileName), opts.SyncLatency)
	if err != nil {
		return nil, fmt.Errorf("legacystore: open %q: wal: %w", dir, err)
	}
	st := res.NewStoreCapped(wlog, txn.Options[N, W]{
		Codec:        opts.Codec,
		WeightCodec:  opts.WeightCodec,
		ResumeTxnSeq: opts.ResumeTxnSeq,
	}, opts.MaxTxnOps)
	// The quiesce also closes the store's id reservations: with writers
	// drained, the exact per-shard id marks are appended just before the WAL's
	// final flush and fsync.
	db := store.New(wlog, store.WithQuiesce(func(fn func() error) error {
		return st.RunUnderCommitLock(func() error {
			idErr := st.Close()
			if err := fn(); err != nil {
				return err
			}
			return idErr
		})
	}))
	return &Opened[N, W]{DB: db, st: st, wlog: wlog, res: res}, nil
}
