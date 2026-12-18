package storeio

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// importKeyCache is the bound of an [Importer]'s key → node-id cache. The
// cache is cleared when it reaches the bound; a miss costs one user-key
// lookup in the transaction.
const importKeyCache = 4096

// Sink receives the elements a reader decodes, in input order. [Importer]
// and [Builder] implement it. A Sink is owned by the reader's goroutine: it
// is never called concurrently, and implementations are not safe for
// concurrent use.
type Sink interface {
	// AddNode creates the node keyed key when none exists.
	AddNode(ctx context.Context, key string) error
	// AddLabel adds label to the node keyed key, creating the node when
	// none exists.
	AddLabel(ctx context.Context, key, label string) error
	// SetProperty sets property name of the node keyed key to v, creating
	// the node when none exists.
	SetProperty(ctx context.Context, key, name string, v lpg.PropertyValue) error
	// AddEdge creates both endpoints when missing and one relationship of
	// type paged.DefaultRelType from src to dst with weight w.
	AddEdge(ctx context.Context, src, dst string, w int64) error
}

// Importer imports elements into an open paged store in one write
// transaction: each element is written as it arrives, so the import holds no
// buffer of pending elements and its RAM is independent of the input's size;
// the transaction's size is bounded by the store's undo limits on disk (D1a),
// and an import that exceeds them fails with an error wrapping
// undo.ErrTxUndoLimit (the per-transaction bound) or undo.ErrUndoSpace (the
// live undo space). [Importer.Commit] publishes every element at once;
// [Importer.Rollback] discards them all, so an import is all-or-nothing.
//
// The transaction is explicit (paged.Graph.Begin): a concurrent writer that
// holds a version the import must write refuses it at once with an
// *mvcc.Conflict instead of parking it, since the input cannot be replayed.
//
// An Importer is owned by one goroutine and is not safe for concurrent use.
// Its memory is the transaction's own state and a key → node-id cache of at
// most importKeyCache entries.
type Importer struct {
	g   *Graph
	tx  *paged.Tx[string, int64]
	ids map[string]uint64
	ops int
}

// NewImporter returns an Importer writing into g. The transaction starts at
// the first element.
func NewImporter(g *Graph) (*Importer, error) {
	if g == nil {
		return nil, ErrNilGraph
	}
	return &Importer{g: g, ids: make(map[string]uint64, importKeyCache)}, nil
}

// Ops returns the number of element operations written so far in the
// import's transaction.
func (im *Importer) Ops() int { return im.ops }

// AddNode implements [Sink].
func (im *Importer) AddNode(ctx context.Context, key string) error {
	_, err := im.node(ctx, key)
	return im.count(err)
}

// AddLabel implements [Sink].
func (im *Importer) AddLabel(ctx context.Context, key, label string) error {
	id, err := im.node(ctx, key)
	if err == nil {
		_, err = im.tx.AddLabel(ctx, id, label)
	}
	return im.count(err)
}

// SetProperty implements [Sink].
func (im *Importer) SetProperty(ctx context.Context, key, name string, v lpg.PropertyValue) error {
	id, err := im.node(ctx, key)
	if err == nil {
		err = im.tx.SetNodeProperty(ctx, id, name, v)
	}
	return im.count(err)
}

// AddEdge implements [Sink].
func (im *Importer) AddEdge(ctx context.Context, src, dst string, w int64) error {
	s, err := im.node(ctx, src)
	if err != nil {
		return err
	}
	d, err := im.node(ctx, dst)
	if err == nil {
		_, err = im.tx.CreateRel(ctx, s, d, paged.DefaultRelType, w, nil)
	}
	return im.count(err)
}

// count records one written operation when err is nil and returns err.
func (im *Importer) count(err error) error {
	if err == nil {
		im.ops++
	}
	return err
}

// Commit commits the import's transaction: every element becomes visible at
// once, durably. An import with no element commits nothing. The Importer is
// finished whatever Commit returns; on an error nothing is committed.
func (im *Importer) Commit(ctx context.Context) error {
	if im.tx == nil {
		return nil
	}
	tx := im.tx
	im.tx = nil
	clear(im.ids)
	return tx.Commit(ctx)
}

// Rollback discards the import's transaction and every element written in
// it. It runs to completion even when ctx has ended, so the caller's
// cancellation cannot leave the rollback to the background pool. It is a
// no-op after Commit or a previous Rollback.
func (im *Importer) Rollback(ctx context.Context) error {
	if im.tx == nil {
		return nil
	}
	tx := im.tx
	im.tx = nil
	clear(im.ids)
	im.ops = 0
	return tx.Rollback(context.WithoutCancel(ctx))
}

// node returns the id of the node keyed key in the import's transaction,
// starting the transaction on first use and creating the node when missing.
func (im *Importer) node(ctx context.Context, key string) (uint64, error) {
	if im.tx == nil {
		tx, err := im.g.Begin(ctx)
		if err != nil {
			return 0, err
		}
		im.tx = tx
	}
	if id, ok := im.ids[key]; ok {
		return id, nil
	}
	id, _, err := im.tx.MergeNode(ctx, key)
	if err != nil {
		return 0, err
	}
	if len(im.ids) >= importKeyCache {
		clear(im.ids)
	}
	im.ids[key] = id
	return id, nil
}
