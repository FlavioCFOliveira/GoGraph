package storeio

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// ImportBatchOps is the number of element operations — node, label,
// property or relationship — an [Importer] commits per write transaction.
// It is far below txn.DefaultMaxTxnOps, so a batch never meets the
// transaction cap, and it bounds both the importer's buffer and the undo a
// batch holds.
const ImportBatchOps = 4096

// Sink receives the elements a reader decodes, in input order. [Importer]
// and [Builder] implement it. A Sink is owned by the reader's goroutine.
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

type opKind uint8

const (
	opNode opKind = iota
	opLabel
	opProp
	opEdge
)

// op is one buffered element operation.
type op struct {
	a, b string // key; label / property name / edge target
	v    lpg.PropertyValue
	w    int64
	kind opKind
}

// Importer imports elements into an open paged store in bounded write
// transactions: operations are buffered and committed [ImportBatchOps] at a
// time through paged.Graph.Update, which re-runs a batch refused by a
// concurrent writer it may wait out. Atomicity is per batch: when an import
// fails, the batches committed before the failure stay committed and
// [Importer.Committed] reports how many operations they held.
//
// An Importer is owned by one goroutine and is not safe for concurrent use.
// Its memory is the buffer of at most ImportBatchOps operations and the
// per-batch key → node-id cache.
type Importer struct {
	g         *Graph
	ops       []op
	ids       map[string]uint64
	committed int
}

// NewImporter returns an Importer writing into g.
func NewImporter(g *Graph) (*Importer, error) {
	if g == nil {
		return nil, ErrNilGraph
	}
	return &Importer{
		g:   g,
		ops: make([]op, 0, ImportBatchOps),
		ids: make(map[string]uint64, ImportBatchOps),
	}, nil
}

// Committed returns the number of operations committed so far.
func (im *Importer) Committed() int { return im.committed }

// AddNode implements [Sink].
func (im *Importer) AddNode(ctx context.Context, key string) error {
	return im.push(ctx, op{kind: opNode, a: key})
}

// AddLabel implements [Sink].
func (im *Importer) AddLabel(ctx context.Context, key, label string) error {
	return im.push(ctx, op{kind: opLabel, a: key, b: label})
}

// SetProperty implements [Sink].
func (im *Importer) SetProperty(ctx context.Context, key, name string, v lpg.PropertyValue) error {
	return im.push(ctx, op{kind: opProp, a: key, b: name, v: v})
}

// AddEdge implements [Sink].
func (im *Importer) AddEdge(ctx context.Context, src, dst string, w int64) error {
	return im.push(ctx, op{kind: opEdge, a: src, b: dst, w: w})
}

func (im *Importer) push(ctx context.Context, o op) error {
	im.ops = append(im.ops, o)
	if len(im.ops) >= ImportBatchOps {
		return im.Flush(ctx)
	}
	return nil
}

// Flush commits the buffered operations as one write transaction. A failed
// batch is rolled back whole and its operations are discarded.
func (im *Importer) Flush(ctx context.Context) error {
	if len(im.ops) == 0 {
		return nil
	}
	err := im.g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return im.apply(ctx, tx) })
	n := len(im.ops)
	clear(im.ops)
	im.ops = im.ops[:0]
	if err != nil {
		return err
	}
	im.committed += n
	return nil
}

// apply writes the buffered operations in tx. It is safe to run more than
// once: the key cache is rebuilt by every attempt.
func (im *Importer) apply(ctx context.Context, tx *paged.Tx[string, int64]) error {
	clear(im.ids)
	for i := range im.ops {
		o := &im.ops[i]
		id, err := im.node(ctx, tx, o.a)
		if err != nil {
			return err
		}
		switch o.kind {
		case opNode:
		case opLabel:
			if _, err := tx.AddLabel(ctx, id, o.b); err != nil {
				return err
			}
		case opProp:
			if err := tx.SetNodeProperty(ctx, id, o.b, o.v); err != nil {
				return err
			}
		case opEdge:
			dst, err := im.node(ctx, tx, o.b)
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, id, dst, paged.DefaultRelType, o.w, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// node returns the id of the node keyed key in tx, creating it when missing.
func (im *Importer) node(ctx context.Context, tx *paged.Tx[string, int64], key string) (uint64, error) {
	if id, ok := im.ids[key]; ok {
		return id, nil
	}
	id, _, err := tx.MergeNode(ctx, key)
	if err != nil {
		return 0, err
	}
	im.ids[key] = id
	return id, nil
}
