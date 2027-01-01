package dot

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

var (
	// ErrUnkeyedNode reports a node without a user key at the export's
	// snapshot; DOT cannot name it, so [WriteStore] fails closed.
	ErrUnkeyedNode = storeio.ErrUnkeyedNode
	// ErrUnsupportedWeight reports a store whose weights cannot be decoded
	// with the graph's weight codec (a weight encoding without a codec).
	ErrUnsupportedWeight = storeio.ErrUnsupportedWeight
	// ErrLossy reports an export that would leave out a part of the graph; its text names
	// the part. Nothing was written.
	ErrLossy = storeio.ErrLossy
)

// Options controls [WriteStore]. It is a plain value, safe for concurrent use.
type Options struct {
	// AllowLoss lets the export leave out what it does not write: labels, properties of
	// nodes and relationships, and relationship types. Without it an export of a store
	// that has any of them fails with [ErrLossy], which names them (rmp #4069).
	AllowLoss bool
}

// WriteStore streams a DOT 'digraph' of the paged store g to w (sprint 382
// task 3459, D16a), in the statement encoding of [Write]: one src -> dst
// statement per relationship, with label="weight" when the weight is
// non-zero, then one bare node statement per node without any relationship.
//
// The document holds keys, relationships and weights. When g has a label, a property or a
// relationship type, WriteStore writes nothing and fails with [ErrLossy], which names what
// would be lost, unless [Options.AllowLoss] is set. To know, it reads the whole graph first.
//
// The document is read at one snapshot, pinned for the whole export, so it is
// a transactionally consistent image of the store whatever writers run
// concurrently. Edge statements come in node-id order of the source and,
// within a source, in the store's traversal order (relationship type, then
// the relationships to other nodes before the self-loops, then target id,
// then relationship id); bare node statements in node-id order.
// Every node must carry a user key; otherwise the export stops with
// [ErrUnkeyedNode]. Memory is independent of the graph's size: isolated nodes
// are found by a second node scan, not a per-node table.
//
// The paged store keeps no insertion order, so this order — node id, then the
// store's relationship order — can differ from the order [Write] emits for
// the same graph built in memory; each record's bytes are identical. Weights
// are decoded with the store's own weight codec (paged.Graph.WeightCodec),
// whatever the store's weight encoding — codec bytes or fixed width; a
// weightless store exports weight 0.
//
// Concurrency: WriteStore is safe to call concurrently with any reader or
// writer of g.
func WriteStore(w io.Writer, g *paged.Graph[string, int64], opts Options) error {
	err := WriteStoreCtx(context.Background(), w, g, opts)
	if err != nil {
		metrics.IncCounter("graph.io.dot.WriteStore.errors", 1)
	}
	return err
}

// WriteStoreCtx is the context-aware variant of [WriteStore]. ctx is checked
// every 4096 records read; on cancellation the statements already encoded are
// flushed and ctx's error is returned.
func WriteStoreCtx(ctx context.Context, w io.Writer, g *paged.Graph[string, int64], opts Options) error {
	defer metrics.Time("graph.io.dot.WriteStore").Stop()
	err := writeStore(ctx, w, g, opts)
	if err != nil {
		metrics.IncCounter("graph.io.dot.WriteStoreCtx.errors", 1)
	}
	return err
}

func writeStore(ctx context.Context, w io.Writer, g *paged.Graph[string, int64], opts Options) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := storeio.Open(ctx, g)
	if err != nil {
		return err
	}
	defer src.Close()
	if !opts.AllowLoss {
		if err := src.CheckLoss(ctx, true); err != nil {
			return fmt.Errorf("dot: %w (Options.AllowLoss leaves them out)", err)
		}
	}
	bw := bufio.NewWriterSize(w, 64*1024)
	if _, err := bw.WriteString("digraph G {\n"); err != nil {
		return err
	}
	var scratch []byte
	edges := src.Nodes(ctx)
	defer edges.Close()
	for edges.Next(ctx) {
		// Every target and every isolated node is a node of this scan too.
		if err := checkKey(edges.Key()); err != nil {
			return flushOnError(bw, err)
		}
		srcName := quote(edges.Key())
		err := src.OutRels(ctx, edges.ID(), func(r *storeio.Rel) error {
			dst, weight := r.Dst, r.Weight
			scratch = scratch[:0]
			scratch = append(scratch, "  "...)
			scratch = append(scratch, srcName...)
			scratch = append(scratch, " -> "...)
			scratch = append(scratch, quote(dst)...)
			if weight != 0 {
				scratch = append(scratch, ` [label="`...)
				scratch = strconv.AppendInt(scratch, weight, 10)
				scratch = append(scratch, '"', ']')
			}
			scratch = append(scratch, ';', '\n')
			_, werr := bw.Write(scratch)
			return werr
		})
		if err != nil {
			return flushOnError(bw, err)
		}
	}
	if err := edges.Err(); err != nil {
		return flushOnError(bw, err)
	}
	// A node with no relationship appeared in no edge statement: emit it bare
	// so isolated nodes survive the export, as [Write] does.
	isolated := src.Nodes(ctx)
	defer isolated.Close()
	for isolated.Next(ctx) {
		has, err := src.HasRels(ctx, isolated.ID())
		if err != nil {
			return flushOnError(bw, err)
		}
		if has {
			continue
		}
		if _, err := fmt.Fprintf(bw, "  %s;\n", quote(isolated.Key())); err != nil {
			return err
		}
	}
	if err := isolated.Err(); err != nil {
		return flushOnError(bw, err)
	}
	if _, err := bw.WriteString("}\n"); err != nil {
		return err
	}
	return bw.Flush()
}

// flushOnError flushes the statements already encoded and returns err.
func flushOnError(bw *bufio.Writer, err error) error {
	_ = bw.Flush() // best effort: err is the result
	return err
}
