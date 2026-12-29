package jsonl

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

const (
	// maxEncodedPropertyBytes caps the serialised size of a single property
	// value. The JSONL list encoding embeds each nested level as a re-escaped
	// JSON string, so serialised size grows ~4x per nesting level (#1792);
	// without a cap a list nested a few dozen deep OOMs/hangs the writer from a
	// trivially small in-memory value. The cap trips at the innermost level that
	// first exceeds it — before the outer levels multiply it further — so writer
	// memory stays bounded. Realistic property values are orders below this.
	maxEncodedPropertyBytes = 64 << 20 // 64 MiB
)

// ErrPropertyValueTooLarge is returned when a single property value serialises
// to more than [maxEncodedPropertyBytes]; it is the fail-stop guard against the
// nested-list re-escaping blowup (#1792).
var ErrPropertyValueTooLarge = errors.New("jsonl: encoded property value exceeds size limit")

// ErrPropertyNestingTooDeep is returned when a list property nests deeper than the
// readers accept, 64 levels.
var ErrPropertyNestingTooDeep = errors.New("jsonl: property value nesting too deep")

// ErrInvalidUTF8 is returned by every writer when a node key or a string
// property value (a list element included) is not valid UTF-8. Labels and
// property keys never are: the store refuses such a name. Every reader
// returns it, wrapped with the row number, for an input line that is not
// valid UTF-8.
//
// JSON text is UTF-8 and [encoding/json] silently replaces each invalid byte
// with U+FFFD, which destroys the original bytes irreversibly. The writer
// fails with this typed error instead, as the GraphML writer does with its
// ErrInvalidXMLChar (rmp #3763), and so does the reader (rmp #3766); a
// payload of arbitrary bytes belongs in a [lpg.BytesValue], which is written
// as base64.
var ErrInvalidUTF8 = errors.New("jsonl: string is not valid UTF-8")

// checkUTF8 returns an error wrapping [ErrInvalidUTF8] when s, the field named
// what, is not valid UTF-8.
func checkUTF8(what, s string) error {
	if utf8.ValidString(s) {
		return nil
	}
	return fmt.Errorf("%w: %s %q", ErrInvalidUTF8, what, s)
}

// newLineEncoder returns an encoder of records to w that fails with [ErrLineTooLong]
// for one that the readers would refuse, and writes nothing of it.
func newLineEncoder(w io.Writer) *json.Encoder {
	enc := json.NewEncoder(lineWriter{w})
	enc.SetEscapeHTML(false)
	return enc
}

// lineWriter passes on lines, one with each Write, as [json.Encoder] writes them.
type lineWriter struct{ w io.Writer }

// Write implements [io.Writer].
func (l lineWriter) Write(p []byte) (int, error) {
	if n := len(p) - 1; n > MaxLineBytes { // without its line feed
		return 0, fmt.Errorf("%w: %d bytes, at most %d", ErrLineTooLong, n, MaxLineBytes)
	}
	return l.w.Write(p)
}

// Write streams every node and edge of a to w as JSON Lines. Nodes
// come first, then edges, so that on-read every endpoint is known
// before its referencing edge.
//
// Concurrency: Write and [WriteCtx] are safe to call while other goroutines
// add nodes and edges to a. The node set is bounded by the [adjlist.AdjList.MaxNodeID]
// read before the name table is built: a node created after that read is
// omitted, together with every edge incident to it, so every emitted edge
// references an emitted node.
// Each source's adjacency is read once, as an immutable snapshot, when the
// loop reaches it, so the output is not an atomic snapshot of the graph: a
// concurrent write may be reflected for some nodes and not for others. For a
// transactionally consistent export, stop the writers first.
func Write(w io.Writer, a *adjlist.AdjList[string, int64]) (int, error) {
	n, err := WriteCtx(context.Background(), w, a)
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.Write.errors", 1)
	}
	return n, err
}

// WriteCtx is the context-aware variant of [Write]. ctx.Err() is
// checked every 4096 records; on cancellation flushes the buffer
// and returns (recordsWritten, wrapped ctx.Err()).
//
// JSONL write: per-node and per-edge encode + ctx tick
func WriteCtx(ctx context.Context, w io.Writer, a *adjlist.AdjList[string, int64]) (int, error) {
	defer metrics.Time("graph.io.jsonl.Write").Stop()
	bw := bufio.NewWriterSize(w, 64*1024)
	enc := newLineEncoder(bw)
	written := 0

	maxID := uint64(a.MaxNodeID())
	// Pre-resolve every live name in one shard-batched pass so the
	// inner edge loop pays no per-node Mapper.Resolve cost.
	names := make([]string, maxID)
	live := make([]bool, maxID)
	a.Mapper().Walk(func(id graph.NodeID, v string) bool {
		// A node interned after maxID was read carries an id at or above
		// the table length; it is outside this export's node set (rmp #2902).
		if uint64(id) >= maxID {
			return true
		}
		names[uint64(id)] = v
		live[uint64(id)] = true
		return true
	})
	for id := uint64(0); id < maxID; id++ {
		if !live[id] {
			continue
		}
		// Every edge endpoint is a live node written here first, so this
		// check covers the edge records' src and dst too.
		if err := checkUTF8("node key", names[id]); err != nil {
			metrics.IncCounter("graph.io.jsonl.WriteCtx.errors", 1)
			return written, err
		}
		if err := enc.Encode(Record{Type: "node", ID: &names[id]}); err != nil {
			metrics.IncCounter("graph.io.jsonl.WriteCtx.errors", 1)
			return written, err
		}
		written++
	}
	for id := uint64(0); id < maxID; id++ {
		if !live[id] {
			continue
		}
		// srcPtr points into the names slice so the edge record carries a
		// non-nil "src" even when the id is empty (rmp #2043); no allocation.
		srcPtr := &names[id]
		nb, ws := a.LoadEntry(graph.NodeID(id))
		for i, n := range nb {
			if written&0xFFF == 0 {
				if cerr := ctx.Err(); cerr != nil {
					_ = bw.Flush()
					metrics.IncCounter("graph.io.jsonl.WriteCtx.errors", 1)
					return written, cerr
				}
			}
			if uint64(n) >= maxID || !live[uint64(n)] {
				continue
			}
			// A weightless source (Config.Weightless) carries no weights column,
			// so ws is nil; emit the zero weight, identical to a genuine 0.
			var weight int64
			if ws != nil {
				weight = ws[i]
			}
			if err := enc.Encode(Record{Type: "edge", Src: srcPtr, Dst: &names[uint64(n)], Weight: weight}); err != nil {
				metrics.IncCounter("graph.io.jsonl.WriteCtx.errors", 1)
				return written, err
			}
			written++
		}
	}
	if err := bw.Flush(); err != nil {
		metrics.IncCounter("graph.io.jsonl.WriteCtx.errors", 1)
		return written, err
	}
	return written, nil
}

// WriteWithProps streams the nodes of g with their labels and properties, and its
// relationships with their types, weights and properties, to w as
// JSON Lines. Output order is: all node records, then all edge
// records, each followed by its properties, then all node property records. [ReadWithProps]
// reads the same graph back, except what the format does not hold:
//
//   - indexes and constraints: create them again;
//   - the ids of nodes and relationships: the new graph gives its own;
//   - the time zone of a PropTime value, which the store does not keep either.
//
// The export is [WriteStoreWithProps] over the paged store behind g: every
// record is read at one snapshot, pinned for the whole export, so the output
// is a transactionally consistent image of g whatever writers run
// concurrently, and a removed node and its edges and properties are never
// exported. Node records come in node-id order with their labels sorted;
// edge records in node-id order of the source and the store's traversal
// order within a source; property records per node in ascending key order.
// Every node must carry a user key ([ErrUnkeyedNode] otherwise). A graph
// whose backend is not the paged engine returns an error wrapping
// [lpg.ErrBackendUnsupported].
//
// Concurrency: WriteWithProps and [WriteWithPropsCtx] are safe to call
// concurrently with any reader or writer of g.
func WriteWithProps(w io.Writer, g *lpg.Graph[string, int64]) (int, error) {
	n, err := WriteWithPropsCtx(context.Background(), w, g)
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.WriteWithProps.errors", 1)
	}
	return n, err
}

// WriteWithPropsCtx is the context-aware variant of [WriteWithProps]: ctx is
// checked every 4096 records read, as [WriteStoreWithPropsCtx] checks it.
func WriteWithPropsCtx(ctx context.Context, w io.Writer, g *lpg.Graph[string, int64]) (int, error) {
	defer metrics.Time("graph.io.jsonl.WriteWithProps").Stop()
	pg, ok := g.Backend().(*paged.Graph[string, int64])
	if !ok {
		metrics.IncCounter("graph.io.jsonl.WriteWithPropsCtx.errors", 1)
		return 0, fmt.Errorf("jsonl: export of a %T backend: %w", g.Backend(), lpg.ErrBackendUnsupported)
	}
	n, err := writeStore(ctx, w, pg, true)
	if err != nil {
		metrics.IncCounter("graph.io.jsonl.WriteWithPropsCtx.errors", 1)
	}
	return n, err
}

// encodePropertyValue serialises pv into a (kind, value) pair of strings
// suitable for embedding in a [Record]. The inverse operation is
// [decodePropertyValue] in reader.go.
//
// For PropList the value field is a JSON array where each element is a
// two-element JSON array [kindString, encodedValueString]. Nested lists
// are encoded recursively.
//
// PropFloat64 is written with Go's strconv 'g' format, so the non-finite
// values appear as the strings "+Inf", "-Inf", and "NaN". Because the
// value is always carried as a JSON string (never a bare JSON number),
// this sidesteps JSON's prohibition on non-finite numerics and round-trips
// losslessly within GoGraph ([decodePropertyValue] parses them back via
// strconv.ParseFloat). External consumers expecting a numeric float should
// be aware these three values are non-numeric string tokens; see
// docs/io.md.
func encodePropertyValue(pv lpg.PropertyValue) (kind, value string, err error) {
	return encodePropertyValueDepth(pv, 0)
}

// encodePropertyValueDepth is the depth-tracked recursive worker behind
// [encodePropertyValue]. It fails fast with [ErrPropertyNestingTooDeep] or
// [ErrPropertyValueTooLarge] rather than allowing the nested-list re-escaping
// blowup to exhaust memory (#1792).
func encodePropertyValueDepth(pv lpg.PropertyValue, depth int) (kind, value string, err error) {
	switch pv.Kind() {
	case lpg.PropString:
		s, _ := pv.String()
		if err := checkUTF8("string value", s); err != nil {
			return "", "", err
		}
		if lpg.IsLegacyTagged(s) {
			// Kind "string" keeps its pre-rmp-#3186 meaning on import — a string
			// starting with a temporal tag byte is the temporal it encodes — so a
			// literal string with such a first byte is written as "rawstring".
			return "rawstring", s, nil
		}
		return "string", s, nil
	case lpg.PropTemporal:
		t, _ := pv.Temporal()
		if rerr := checkTemporalRange(t); rerr != nil {
			return "", "", rerr
		}
		text, terr := t.MarshalText()
		if terr != nil {
			return "", "", terr
		}
		return "temporal", string(text), nil
	case lpg.PropPoint:
		// "<srid>;<x>;<y>[;<z>]" (rmp #2048).
		p, _ := pv.Point()
		text, perr := p.MarshalText()
		if perr != nil {
			return "", "", perr
		}
		return "point", string(text), nil
	case lpg.PropInt64:
		i, _ := pv.Int64()
		return "int64", strconv.FormatInt(i, 10), nil
	case lpg.PropFloat64:
		f, _ := pv.Float64()
		return "float64", strconv.FormatFloat(f, 'g', -1, 64), nil
	case lpg.PropBool:
		b, _ := pv.Bool()
		return "bool", strconv.FormatBool(b), nil
	case lpg.PropTime:
		t, _ := pv.Time()
		// Format in the value's own location so a non-UTC offset round-trips
		// faithfully (instant AND offset survive), instead of silently
		// normalising to UTC (#1769). RFC3339Nano renders the offset or "Z".
		return "time", t.Format(time.RFC3339Nano), nil
	case lpg.PropBytes:
		b, _ := pv.Bytes()
		return "bytes", base64.StdEncoding.EncodeToString(b), nil
	case lpg.PropList:
		if depth >= maxListNestingDepth {
			return "", "", ErrPropertyNestingTooDeep
		}
		elems, _ := pv.List()
		// Encode as a JSON array of [kindString, encodedValueString] pairs.
		pairs := make([][2]string, len(elems))
		for i, elem := range elems {
			k, v, e := encodePropertyValueDepth(elem, depth+1)
			if e != nil {
				return "", "", e
			}
			pairs[i] = [2]string{k, v}
		}
		b, e := json.Marshal(pairs)
		if e != nil {
			return "", "", e
		}
		if len(b) > maxEncodedPropertyBytes {
			return "", "", ErrPropertyValueTooLarge
		}
		return "list", string(b), nil
	default:
		// Zero or unknown kind: emit as empty string; readers will fail
		// gracefully on the unknown kind tag.
		return "unknown", "", nil
	}
}
