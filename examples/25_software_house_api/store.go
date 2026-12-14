package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// ErrStoreClosed is returned by [dataStore.acquire] once [dataStore.Close]
// has run (or is running). A handler that observes it must reject the
// request — typically as 503 Service Unavailable — rather than touch a
// store whose WAL is being released: a write admitted after Close could
// apply in memory and then lose its WAL append, an in-memory/durable
// divergence at shutdown.
var ErrStoreClosed = errors.New("data store is closed")

// pageCacheBytes is the page-cache arena of the API's paged store: 64 MiB,
// the engine's default, which holds the fixture and the default synthetic
// scale resident.
const pageCacheBytes = 64 << 20

// closeTimeout bounds the store's close (final checkpoint, then the WAL).
const closeTimeout = 60 * time.Second

// dataDirOptions returns the store options for the [string, float64] graph
// shape used throughout the example: the codec pair and the page cache. The
// store is a directed multigraph, which matches the model: every relationship
// type is directional, and the API serves openCypher writes, whose data model
// is a multigraph — a CREATE always adds a relationship, including a second
// relationship between an existing node pair.
func dataDirOptions() store.Options[string, float64] {
	return store.Options[string, float64]{
		Codec:          txn.NewStringCodec(),
		WeightCodec:    txn.NewFloat64WeightCodec(),
		PageCacheBytes: pageCacheBytes,
	}
}

// dataStore bundles the durable resources held for the lifetime of the
// server: the WAL writer, the WAL-backed transactional store, the Cypher
// engine, and the in-memory graph. A single dataStore is opened at
// startup and shared by every HTTP handler.
//
// Concurrency: the engine's read execution is lock-free over an immutable
// snapshot and write commits are atomic, but its plan- and filter-building
// phase reads the live adjacency offsets and interning tables that a
// concurrent write mutates. A dataStore is therefore NOT safe for
// concurrent read+write without serialisation, so it owns that
// serialisation itself: every handler enters through acquire (a shared
// hold for readers, an exclusive hold for writers) and Close takes the
// exclusive hold before releasing the WAL. mu is the store's outermost
// lock — held across the whole engine call (plan-build, drain, and
// Result.Close) — so it cannot invert with the store's internal
// single-writer mutex, and no write can be mid-commit when Close releases
// the WAL.
//
// Once closed is set (under mu), acquire returns [ErrStoreClosed] without
// granting the hold, so a request that arrives after Close is cleanly
// rejected rather than admitted onto a WAL that is being released.
type dataStore struct {
	opened   *store.Opened[string, float64]
	txnStore *txn.Store[string, float64]
	engine   *cypher.Engine
	graph    *lpg.Graph[string, float64]

	// beforeEngine, when non-nil, is invoked while the acquire hold is held
	// but before the handler runs its engine call. It is a test-only seam
	// for forcing a write to park mid-statement so a racing Close can be
	// observed to wait for it; production code never sets it.
	beforeEngine func()

	dir string

	// metrics accumulates volatile per-process telemetry (request counts,
	// latencies, heap) reported by GET /stats. It is lock-free (sync/atomic),
	// updated on the request path without taking mu.
	metrics metrics

	// mu serialises every engine access (readers share, writers and Close
	// are exclusive) and guards closed. It is the outermost lock.
	mu     sync.RWMutex
	closed bool
}

// acquire takes the serialisation hold for one engine access: an exclusive
// (write) hold when write is true, otherwise a shared (read) hold. It
// returns a release function the caller must defer, or [ErrStoreClosed]
// (with no hold taken) when the store has been closed. The hold is held
// across the caller's entire engine call — plan-build, row drain, and the
// final Result.Close — because a writer keeps the store's single-writer
// mutex until its result is closed and a reader's plan-build must not
// observe a concurrent write.
func (s *dataStore) acquire(write bool) (release func(), err error) {
	if write {
		s.mu.Lock()
	} else {
		s.mu.RLock()
	}
	if s.closed {
		if write {
			s.mu.Unlock()
		} else {
			s.mu.RUnlock()
		}
		return nil, ErrStoreClosed
	}
	if s.beforeEngine != nil {
		s.beforeEngine()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if write {
				s.mu.Unlock()
			} else {
				s.mu.RUnlock()
			}
		})
	}, nil
}

// openStore opens the data directory dir for read+write traffic and
// returns a live dataStore, creating the directory and an empty paged store
// if it does not yet exist. On an existing store it recovers the WAL tail
// after the last checkpoint; it never loads the graph into memory. The
// returned dataStore must be closed exactly once via Close.
func openStore(ctx context.Context, dir string) (*dataStore, error) {
	if dir == "" {
		return nil, errors.New("open: empty data dir")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("open: mkdir %q: %w", dir, err)
	}
	// store.OpenPagedCtx opens the paged store in dir, creating it when dir
	// is empty. On an existing store it recovers the WAL tail after the last
	// checkpoint (redo, then the undo of every transaction that never
	// committed) and refuses a WAL that does not end cleanly — a CRC
	// mismatch or an undecodable frame inside the durable log — before it
	// writes anything: appending there would permanently embed the damage,
	// so the API refuses to serve from such a directory. A benign torn tail
	// (the normal crash case) is clean. A directory in the retired snapshot
	// format is refused with a pointer to cmd/gograph-migrate.
	opened, err := store.OpenPagedCtx(ctx, dir, dataDirOptions(), nil)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	// NewEngineWithOpened builds the engine over the store-backed graph: the
	// schema (UNIQUE constraints and secondary indexes, durable in the store's
	// schema records), the counts and the statistics are read from the store,
	// so a constraint declared before a crash is enforced again and an index
	// seek serves live rows immediately on restart.
	ds := &dataStore{
		dir:      dir,
		opened:   opened,
		txnStore: opened.Store(),
		engine:   cypher.NewEngineWithOpened(opened),
		graph:    opened.Graph(),
	}
	// A recovered store that already holds data gets its schema (re-)declared
	// now, at open, before any request is served. When the schema was persisted
	// it is a no-op (the constructor above already re-registered it, and a no-op
	// IF NOT EXISTS writes no WAL frame); when the store predates the schema (an
	// older data directory) the DDL creates it and backfills from the recovered
	// graph. A fresh, empty store declares its schema after the first seed
	// instead (see dataStore.seed), so the index backfill covers the seeded
	// nodes rather than an empty graph.
	nodes, err := ds.nodeCount(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open: node count: %w", err), ds.Close())
	}
	if nodes > 0 {
		if err := ds.ensureSchema(ctx); err != nil {
			return nil, errors.Join(fmt.Errorf("open: ensure schema: %w", err), ds.Close())
		}
	}
	return ds, nil
}

// ensureSchema declares the example's schema (see schemaDDL) through the engine,
// idempotently. It is called at store initialisation and after the first seed;
// each statement uses IF NOT EXISTS, so a second call is a no-op that writes no
// WAL frame. Creating an index or a UNIQUE constraint backfills its backing
// index from the live graph, so ensureSchema must run only once data is present
// (a fresh store defers it to just after the seed).
//
// ensureSchema issues engine writes (DDL). The caller must hold the store's
// exclusive serialisation hold, or run before the server starts accepting
// requests (openStore and the startup seed both satisfy this); ensureSchema
// does not take the hold itself.
func (s *dataStore) ensureSchema(ctx context.Context) error {
	for _, q := range schemaDDL {
		res, err := s.engine.RunAny(ctx, q, nil)
		if err != nil {
			return fmt.Errorf("schema %q: %w", q, err)
		}
		for res.Next() { // drain the (empty) DDL result stream
		}
		if err := res.Err(); err != nil {
			_ = res.Close()
			return fmt.Errorf("schema %q: %w", q, err)
		}
		if err := res.Close(); err != nil {
			return fmt.Errorf("schema %q: close: %w", q, err)
		}
	}
	return nil
}

// seed loads the fixture (optionally at a synthetic scale) through the
// txn.Store and, when it actually wrote data, declares the schema so its
// backing indexes are backfilled from the just-seeded graph. It returns
// whether data was written. It is idempotent: a store that already holds the
// seed writes nothing and returns (false, nil), and the schema it declared on
// the first seed is recovered on every subsequent open.
//
// The order — fixture first, schema second — is required: the fixture is
// applied through the txn.Store directly, which bypasses the engine's index
// change fan-out, so a schema declared before the fixture would index an empty
// graph. Declaring it afterwards backfills the backing indexes from the seeded
// nodes; every later write goes through the engine (POST /query) and maintains
// them incrementally.
//
// The caller must hold the store's exclusive serialisation hold (or run before
// the server starts); seed does not take the hold itself.
func (s *dataStore) seed(ctx context.Context, scale synthScale) (bool, error) {
	seeded, err := seedFixtureScaled(s.txnStore, scale)
	if err != nil {
		return false, err
	}
	if seeded {
		if err := s.ensureSchema(ctx); err != nil {
			return true, err
		}
	}
	return seeded, nil
}

// nodeCount returns the store's node count at one snapshot.
func (s *dataStore) nodeCount(ctx context.Context) (uint64, error) {
	v, err := s.graph.View(ctx)
	if err != nil {
		return 0, err
	}
	defer v.Close()
	return v.Order(ctx)
}

// checkpointResult is what one forced checkpoint reports: the redo position
// of the checkpoint record and the pages it wrote back.
type checkpointResult struct {
	lsn          uint64
	pagesFlushed uint64
}

// checkpointNow forces a checkpoint of the paged store: the fuzzy
// checkpointer writes every dirty page back to the data files and logs a
// checkpoint record whose redo position bounds the WAL a later reopen must
// redo. It shortens recovery on the next open; it is not required for
// durability, because every committed write is already durable in the WAL
// before its commit is acknowledged. It does not stop writers.
func (s *dataStore) checkpointNow(ctx context.Context) (checkpointResult, error) {
	cp := s.opened.Paged().Components().Checkpoint
	if err := cp.TriggerCtx(ctx); err != nil {
		return checkpointResult{}, fmt.Errorf("checkpoint: %w", err)
	}
	st := cp.Stats()
	if st.LastError != "" {
		return checkpointResult{}, fmt.Errorf("checkpoint: %s", st.LastError)
	}
	return checkpointResult{lsn: st.RedoLSN, pagesFlushed: st.LastPagesFlushed}, nil
}

// Close quiesces in-flight engine writes, then runs the store's shutdown:
// the final checkpoint, then the WAL; every engine goroutine stops.
// Idempotent: subsequent calls return nil.
//
// Close takes the store's exclusive serialisation hold before touching the
// WAL, so it cannot run while a handler is mid-statement — in particular it
// cannot close the WAL underneath an in-flight write that is about to fsync
// its commit, which would leave that write applied in memory but lost from
// the WAL (an in-memory/durable divergence at shutdown). Once the hold is
// taken, Close marks the store closed under the same lock, so every later
// acquire returns [ErrStoreClosed] and the corresponding request is cleanly
// rejected rather than admitted onto the closing WAL.
//
// Callers do not need to drain or lock around Close; it enforces the
// quiesce contract itself. The example's Server still drains in-flight HTTP
// requests first (so clients see their responses), but correctness no
// longer depends on that ordering.
func (s *dataStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.opened == nil {
		s.closed = true
		return nil
	}
	s.closed = true
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	err := s.opened.CloseCtx(ctx)
	s.opened = nil
	return err
}
