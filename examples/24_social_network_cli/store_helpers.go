package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// pageCacheBytes is the page-cache arena of the CLI's paged store: 64 MiB,
// the engine's default, which holds the fixture and the default scale mode
// resident.
const pageCacheBytes = 64 << 20

// closeTimeout bounds a store's close (final checkpoint, then the WAL).
const closeTimeout = 60 * time.Second

// walPathOf returns the path of the paged store's write-ahead log inside dir:
// <dir>/wal (control file <dir>/wal.control, segments under <dir>/wal.d).
func walPathOf(dir string) string {
	return filepath.Join(dir, paged.WALFileName)
}

// isInitialised reports whether dir already holds a paged store: a WAL
// control file of the paged format. Used by `init` to short-circuit
// idempotent re-invocations, and by every other subcommand to refuse a
// directory that was never initialised.
func isInitialised(dir string) bool {
	ctl, ok, err := wal.ReadControl(walPathOf(dir))
	return err == nil && ok && ctl.Version == wal.ControlVersionPaged
}

// dataDirOptions returns the canonical store.Options for the example's
// [string, float64] graph shape. Pinned at package level so every
// subcommand uses the same string / float64 codec pair.
func dataDirOptions() store.Options[string, float64] {
	return store.Options[string, float64]{
		Codec:          txn.NewStringCodec(),
		WeightCodec:    txn.NewFloat64WeightCodec(),
		PageCacheBytes: pageCacheBytes,
	}
}

// openedStore bundles the live resources held while a subcommand is
// running against the data directory: the paged store opened by
// store.OpenCtx (its WAL, page cache, background checkpointer and recovery
// outcome), its transactional store, and the Cypher engine over it. The
// close method runs the store's shutdown.
//
// One openedStore is created per subcommand invocation. It is not safe
// for concurrent use across subcommands; the CLI is one-shot by design.
type openedStore struct {
	dir    string
	opened *store.Opened[string, float64]
	store  *txn.Store[string, float64]
	engine *cypher.Engine
	graph  *lpg.Graph[string, float64]
}

// openStore prepares a data directory for read+write traffic. It requires
// the directory to have been initialised previously by [initEmpty];
// callers that want a create-if-missing semantic should call initEmpty
// first.
//
// The returned openedStore must be closed exactly once via [Close].
func openStore(ctx context.Context, dir string) (*openedStore, error) {
	if dir == "" {
		return nil, errors.New("open: empty data dir")
	}
	if !isInitialised(dir) {
		return nil, fmt.Errorf("open: data dir %q holds no store; run `init -d %s` first", dir, dir)
	}
	// store.OpenCtx's format gate opens a paged directory with the paged
	// engine: it recovers the WAL tail after the last checkpoint (redo, then
	// the undo of any transaction that never committed), refuses a WAL that
	// does not end cleanly — appending there would embed the damage — and
	// starts the engine's goroutines. It never loads the graph into memory.
	opened, err := store.OpenCtx(ctx, dir, dataDirOptions())
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	// NewEngineWithOpened builds the engine over the store-backed graph: the
	// schema, the counts and the statistics are read from the store.
	return &openedStore{
		dir:    dir,
		opened: opened,
		store:  opened.Store(),
		engine: cypher.NewEngineWithOpened(opened),
		graph:  opened.Graph(),
	}, nil
}

// Close runs the store's shutdown (final checkpoint, then the WAL; every
// engine goroutine stops) and returns any shutdown error. Calling Close more
// than once is safe; subsequent calls return nil.
func (o *openedStore) Close() error {
	if o == nil || o.opened == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	err := o.opened.CloseCtx(ctx)
	o.opened = nil
	return err
}

// initEmpty creates the data directory (if missing) and a new, empty paged
// store inside it, then closes it. If dir already holds a store, initEmpty
// is a no-op: the existing graph is left untouched so that running `init`
// twice is safe. A directory holding anything other than a store is
// refused by the store's builder.
func initEmpty(dir string) error {
	if dir == "" {
		return errors.New("init: empty data dir")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("init: mkdir %q: %w", dir, err)
	}
	if isInitialised(dir) {
		return nil // idempotent re-invocation
	}
	ctx := context.Background()
	o, err := store.OpenPagedCtx(ctx, dir, dataDirOptions(), nil)
	if err != nil {
		return fmt.Errorf("init: create store: %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	if err := o.CloseCtx(cctx); err != nil {
		return fmt.Errorf("init: close store: %w", err)
	}
	return nil
}

// writeJSONObject emits obj as a single, alphabetically-keyed JSON
// object terminated by '\n'. Used by init / checkpoint / stats for their
// one-line success replies.
func writeJSONObject(w io.Writer, obj map[string]any) error {
	b, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}
