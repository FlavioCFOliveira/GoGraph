package jsonl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Store-backed entry points (sprint 382 task 3459, D16a): a paged store is
// exported from one read snapshot through store/kernel cursors, and a JSON
// Lines stream is imported into an open store in one transaction or into
// a new store through the bulk builder. The adjlist and lpg entry points are
// unchanged.

var (
	// ErrUnkeyedNode reports a node without a user key at the export's
	// snapshot; JSON Lines cannot name it, so the store writers fail closed.
	ErrUnkeyedNode = storeio.ErrUnkeyedNode
	// ErrUnsupportedWeight reports a store whose weights cannot be decoded
	// with the graph's weight codec (a weight encoding without a codec).
	ErrUnsupportedWeight = storeio.ErrUnsupportedWeight
	// ErrGeneratedKey reports a node key that Cypher generated and that already names another
	// node, of the store or, except in CSV, of the same input. Nothing was imported.
	ErrGeneratedKey = storeio.ErrGeneratedKey
	// ErrLossy reports an export that would leave out a part of the graph; its text names
	// the part. Nothing was written.
	ErrLossy = storeio.ErrLossy
)

// WriteStore streams the node keys, relationships and weights of the paged store g to w
// as JSON Lines, in the record encoding of [Write]: every "node" record
// first, then every "edge" record. It returns the number of records written.
//
// It is for graphs that hold nothing else. When g has a label, a property or a
// relationship type, it writes nothing and fails with [ErrLossy], which names them;
// [WriteStoreWithProps] carries them.
//
// The records are read at one snapshot, pinned for the whole export, so the
// output is a transactionally consistent image of the store whatever writers
// run concurrently. Node records come in node-id order; edge records in
// node-id order of the source and, within a source, in the store's traversal
// order (relationship type, then the relationships to other nodes before the
// self-loops, then target id, then relationship id). Every node
// must carry a user key; otherwise the export stops with [ErrUnkeyedNode].
// Memory is independent of the graph's size.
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
func WriteStore(w io.Writer, g *paged.Graph[string, int64]) (int, error) {
	n, err := WriteStoreCtx(context.Background(), w, g)
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.WriteStore.errors", 1)
	}
	return n, err
}

// WriteStoreCtx is the context-aware variant of [WriteStore]. ctx is checked
// every 4096 records read; on cancellation the records already encoded are
// flushed and ctx's error is returned with the number of records written.
func WriteStoreCtx(ctx context.Context, w io.Writer, g *paged.Graph[string, int64]) (int, error) {
	defer metrics.Time("graph.io.jsonl.WriteStore").Stop()
	n, err := writeStore(ctx, w, g, false)
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.WriteStoreCtx.errors", 1)
	}
	return n, err
}

// WriteStoreWithProps streams the paged store g to w as JSON Lines, in the
// record encoding of [WriteWithProps]: every "node" record with its labels
// (sorted), then every "edge" record with its relationship type, each followed by its
// "edgeproperty" records, then every "property" record (per node). Properties come in
// ascending key order. It returns the number of records written. See [WriteWithProps] for
// what the format does not hold.
//
// Ordering, consistency, memory and the [ErrUnkeyedNode] rule are those of
// [WriteStore]; the three phases read the same snapshot.
//
// Concurrency: WriteStoreWithProps is safe to call concurrently with any
// reader or writer of g.
func WriteStoreWithProps(w io.Writer, g *paged.Graph[string, int64]) (int, error) {
	n, err := WriteStoreWithPropsCtx(context.Background(), w, g)
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.WriteStoreWithProps.errors", 1)
	}
	return n, err
}

// WriteStoreWithPropsCtx is the context-aware variant of
// [WriteStoreWithProps]. ctx is checked every 4096 records read.
func WriteStoreWithPropsCtx(ctx context.Context, w io.Writer, g *paged.Graph[string, int64]) (int, error) {
	defer metrics.Time("graph.io.jsonl.WriteStoreWithProps").Stop()
	n, err := writeStore(ctx, w, g, true)
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.WriteStoreWithPropsCtx.errors", 1)
	}
	return n, err
}

// storeWriter carries one export's encoder and record count.
type storeWriter struct {
	bw      *bufio.Writer
	enc     *json.Encoder
	src     *storeio.Source
	written int
	// rec, key and dst are reused by every record, so the pointer fields of
	// Record point into this heap-resident writer and no record allocates
	// its own key copies.
	rec      Record
	key, dst string
}

func writeStore(ctx context.Context, w io.Writer, g *paged.Graph[string, int64], withProps bool) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	src, err := storeio.Open(ctx, g)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	bw := bufio.NewWriterSize(w, 64*1024)
	enc := newLineEncoder(bw)
	sw := &storeWriter{bw: bw, enc: enc, src: src}
	if !withProps {
		if err := src.CheckLoss(ctx, true); err != nil {
			return 0, fmt.Errorf("jsonl: %w (WriteStoreWithProps carries them)", err)
		}
	}
	if err := sw.nodes(ctx, withProps); err != nil {
		return sw.written, sw.abort(err)
	}
	if err := sw.edges(ctx); err != nil {
		return sw.written, sw.abort(err)
	}
	if withProps {
		if err := sw.props(ctx); err != nil {
			return sw.written, sw.abort(err)
		}
	}
	return sw.written, bw.Flush()
}

// abort flushes the records already encoded and returns err.
func (sw *storeWriter) abort(err error) error {
	_ = sw.bw.Flush() // best effort: err is the result
	return err
}

// nodes emits the node records; with labels when withLabels is set.
func (sw *storeWriter) nodes(ctx context.Context, withLabels bool) error {
	var (
		labels []string
		err    error
	)
	nodes := sw.src.Nodes(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		sw.key = nodes.Key()
		// Every edge endpoint is a keyed node of the same snapshot, written
		// here first, so this check covers the edge records' src and dst too.
		// Labels and property keys need none: the token store refuses a name
		// that is not valid UTF-8.
		if err := checkUTF8("node key", sw.key); err != nil {
			return err
		}
		sw.rec = Record{Type: "node", ID: &sw.key}
		if withLabels {
			if labels, err = nodes.Labels(ctx, labels); err != nil {
				return err
			}
			if len(labels) > 0 {
				sw.rec.Labels = labels
			}
		}
		if err := sw.enc.Encode(&sw.rec); err != nil {
			return fmt.Errorf("jsonl: node %s: %w", storeio.Brief(sw.key), err)
		}
		sw.written++
	}
	return nodes.Err()
}

// edges emits the edge records, each followed by the records of its properties.
func (sw *storeWriter) edges(ctx context.Context) error {
	var props []storeio.Prop
	nodes := sw.src.Nodes(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		sw.key = nodes.Key()
		err := sw.src.OutRels(ctx, nodes.ID(), func(r *storeio.Rel) error {
			sw.dst = r.Dst
			sw.rec = Record{Type: "edge", Src: &sw.key, Dst: &sw.dst, Weight: r.Weight, RelType: r.Type}
			if err := sw.enc.Encode(&sw.rec); err != nil {
				return fmt.Errorf("jsonl: edge from %s to %s: %w", storeio.Brief(sw.key), storeio.Brief(sw.dst), err)
			}
			sw.written++
			var err error
			if props, err = r.Props(ctx, props); err != nil {
				return err
			}
			for i := range props {
				if err := sw.property("edgeproperty", nil, &props[i]); err != nil {
					return fmt.Errorf("jsonl: property %s on the edge from %s to %s: %w", storeio.Brief(props[i].Key), storeio.Brief(sw.key), storeio.Brief(sw.dst), err)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nodes.Err()
}

// property emits one property record of type typ.
func (sw *storeWriter) property(typ string, id *string, p *storeio.Prop) error {
	kind, text, err := encodePropertyValue(p.Value)
	if err != nil {
		return err
	}
	sw.rec = Record{Type: typ, ID: id, Key: &p.Key, Value: text, Kind: kind}
	if err := sw.enc.Encode(&sw.rec); err != nil {
		return err
	}
	sw.written++
	return nil
}

// props emits the property records.
func (sw *storeWriter) props(ctx context.Context) error {
	var (
		props []storeio.Prop
		err   error
	)
	nodes := sw.src.Nodes(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		sw.key = nodes.Key()
		if props, err = nodes.Props(ctx, props); err != nil {
			return err
		}
		for i := range props {
			if err := sw.property("property", &sw.key, &props[i]); err != nil {
				return fmt.Errorf("jsonl: property %s on node %s: %w", storeio.Brief(props[i].Key), storeio.Brief(sw.key), err)
			}
		}
	}
	return nodes.Err()
}

// ImportStore reads a JSON Lines stream from r — the record shapes and every
// guard of [ReadWithPropsCappedCtx]: the maxBytes cap (zero or less disables
// it), the [MaxLineBytes] line cap, the list-nesting guard and the ctx check every
// 4096 rows — and imports it into the open paged store g: "node" records with
// their labels, "edge" records as one relationship each with its type, or without one
// when the record names none (missing endpoints created), the "edgeproperty" records after
// it as its properties, "property" records as
// node properties.
//
// A node of the input whose key the store has is merged with it: the labels are added, and
// a property replaces the one of its name. A key that Cypher generated (`__cx_...`) is not
// merged, because it names another node in every graph: the import fails with
// [ErrGeneratedKey]. Import such a file into an empty store.
//
// The import runs in one write transaction and is atomic: on success every
// record is committed at once; on any error — a reader guard, a write
// conflict with a concurrent writer (*mvcc.Conflict; the input is not
// replayed, so the import fails instead of waiting), or the store's undo
// limits being reached (an error wrapping undo.ErrTxUndoLimit for the
// per-transaction bound, paged.Options.MaxTxUndoBytes, or undo.ErrUndoSpace
// for the live undo space; the transaction's size is bounded by disk, not
// RAM) — nothing is committed and
// the returned count is 0. RAM is independent of the input's size. It
// returns the number of rows imported.
//
// A file that lost its end at the end of a line cannot be told from a whole one: it
// is imported without an error. Compare the returned number with the one that
// [WriteStoreWithProps] returned for the export. The rows are committed by then, so
// for a store that holds other data count the lines of the file before the import: an
// export has one for each record.
//
// Concurrency: ImportStore is safe to call concurrently with any reader or
// writer of g; the import is serialisable against them.
func ImportStore(ctx context.Context, r io.Reader, g *paged.Graph[string, int64], maxBytes int64) (int, error) {
	defer metrics.Time("graph.io.jsonl.ImportStore").Stop()
	im, err := storeio.NewImporter(g)
	if err != nil {
		return 0, err
	}
	rows, err := readRecords(ctx, r, maxBytes, im)
	if err == nil {
		err = im.Commit(ctx)
	} else {
		err = errors.Join(err, im.Rollback(ctx))
	}
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.ImportStore.errors", 1)
		return 0, err
	}
	return rows, nil
}

// BuildStore reads a JSON Lines stream from r — the record shapes and every
// guard of [ReadWithPropsCappedCtx] — and writes it as a new paged store at
// dir through the bulk builder (store/bulk.Build). dir must be absent or an
// empty directory whose parent exists. The store is published atomically: on
// any error nothing remains at dir. It returns the number of rows read; compare it
// with the number of records of the export, as for [ImportStore].
//
// Node keys are encoded with txn.NewStringCodec and weights with
// txn.NewInt64WeightCodec; open the store with those codecs. Nodes with their
// labels and properties are held in RAM until the build, bounded by maxBytes;
// the edges are spooled to a temporary file (mode 0600) in dir's parent.
//
// Concurrency: BuildStore is safe to call concurrently with other calls that
// use a different dir.
func BuildStore(ctx context.Context, r io.Reader, dir string, maxBytes int64) (int, error) {
	defer metrics.Time("graph.io.jsonl.BuildStore").Stop()
	b, err := storeio.NewBuilder(dir)
	if err != nil {
		return 0, err
	}
	rows, err := readRecords(ctx, r, maxBytes, b)
	if err == nil {
		_, err = b.Finish(ctx)
	}
	err = errors.Join(err, b.Close())
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.BuildStore.errors", 1)
	}
	return rows, err
}

// readRecords is the row loop of [ReadWithPropsCappedCtx] feeding sink.
func readRecords(ctx context.Context, r io.Reader, maxBytes int64, sink storeio.Sink) (int, error) {
	if maxBytes > 0 {
		r = newLimitReader(r, maxBytes)
	}
	sc := newLineScanner(r)
	rows := 0
	onEdge := false // the record before was an edge or a property of one
	for sc.Scan() {
		if rows&0xFFF == 0 {
			if err := ctx.Err(); err != nil {
				return rows, err
			}
		}
		rows++
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var rec lineRecord
		if err := decodeLine(sc, line, rows, &rec); err != nil {
			return rows, err
		}
		if err := applyRecord(ctx, &rec, rows, onEdge, sink); err != nil {
			return rows, err
		}
		onEdge = rec.Type == "edge" || rec.Type == "edgeproperty"
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return rows, translateScanErr(err)
	}
	return rows, nil
}

// applyRecord dispatches one decoded record to sink, with the validation of
// [ReadWithPropsCappedCtx]. onEdge tells that the record before belongs to an edge.
func applyRecord(ctx context.Context, rec *lineRecord, row int, onEdge bool, sink storeio.Sink) error {
	switch rec.Type {
	case "node":
		if rec.ID == nil {
			return fmt.Errorf("jsonl row %d: node missing id", row)
		}
		if err := sink.AddNode(ctx, *rec.ID); err != nil {
			return fmt.Errorf("jsonl row %d: AddNode: %w", row, err)
		}
		err := rec.eachLabel(func(lbl string) error {
			if err := sink.AddLabel(ctx, *rec.ID, lbl); err != nil {
				return fmt.Errorf("SetNodeLabel(%s): %w", storeio.Brief(lbl), err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("jsonl row %d: %w", row, err)
		}
	case "edge":
		if rec.Src == nil || rec.Dst == nil {
			return fmt.Errorf("jsonl row %d: edge missing src/dst", row)
		}
		if err := sink.AddEdge(ctx, *rec.Src, *rec.Dst, rec.RelType, rec.Weight); err != nil {
			return fmt.Errorf("jsonl row %d: AddEdge: %w", row, err)
		}
	case "property":
		if rec.ID == nil || rec.Key == nil {
			return fmt.Errorf("jsonl row %d: property missing id/key", row)
		}
		pv, err := decodePropertyValue(rec.Kind, rec.Value)
		if err != nil {
			return fmt.Errorf("jsonl row %d: property %q: %w", row, *rec.Key, err)
		}
		if err := sink.SetProperty(ctx, *rec.ID, *rec.Key, pv); err != nil {
			return fmt.Errorf("jsonl row %d: SetNodeProperty: %w", row, err)
		}
	case "edgeproperty":
		// The record has no name for its edge: parallel ones have none. So its place is
		// all there is, and a file whose lines were moved must not pass.
		if !onEdge || rec.ID != nil || rec.Src != nil || rec.Dst != nil {
			return fmt.Errorf("jsonl row %d: %w", row, ErrStrayEdgeProperty)
		}
		if rec.Key == nil {
			return fmt.Errorf("jsonl row %d: edgeproperty missing key", row)
		}
		pv, err := decodePropertyValue(rec.Kind, rec.Value)
		if err != nil {
			return fmt.Errorf("jsonl row %d: property %s of an edge: %w", row, storeio.Brief(*rec.Key), err)
		}
		if err := sink.SetEdgeProperty(ctx, *rec.Key, pv); err != nil {
			return fmt.Errorf("jsonl row %d: SetEdgeProperty: %w", row, err)
		}
	default:
		return fmt.Errorf("jsonl row %d: %w %q", row, ErrUnknownType, rec.Type)
	}
	return nil
}
