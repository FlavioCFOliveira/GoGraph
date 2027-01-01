// Package graphml reads and writes graphs in the GraphML XML
// dialect (http://graphml.graphdrawing.org/). v1 supports the
// commonly-encountered shape: <node id="...">, <edge source="..."
// target="..."> with an optional <data key="..."> carrying an int64
// weight under a <key id="..." attr.name="weight" .../>
// declaration.
package graphml

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// DefaultMaxBytes is the default ceiling, in bytes, on the amount of
// input that [ReadInto] and [ReadIntoCtx] consume before failing with
// [ErrInputTooLarge]. They build the whole graph in memory, so its size bounds
// theirs. [ReadWithProps] builds a graph on disk and has no such ceiling. The
// capped variants ([ReadIntoCappedCtx], [ReadWithPropsCappedCtx]) accept
// an explicit ceiling; a value of zero or less disables the cap.
//
// # Peak memory
//
// The reader streams the document element by element: it folds each
// <node>/<edge> into the graph as that element is decoded rather than
// materialising the whole document as a struct-per-element DOM first. Peak
// transient memory therefore tracks the resulting graph — itself bounded by
// the input, and the input by this cap — plus a single element's working set,
// not a multiple of the input inflated by a retained DOM. (An earlier revision
// decoded the whole document with dec.Decode; a 128 MiB file of millions of
// tiny <edge/>/<node/>/<key/> tags then forced 2.2–3.4 GiB of transient heap.
// See ReadIntoCappedCtx.) [encoding/xml] still does not bound the size of a
// single token, so a pathological oversized token (an unterminated attribute
// value or chardata run) is buffered up to [MaxElementBytes], or maxBytes when that is
// lower, with the decoder's usual ~3–4× working-set factor; that single-token
// transient — not a whole-document DOM — is the worst case.
//
// DefaultMaxBytes is set to 128 MiB. Callers importing larger trusted
// documents pass an explicit ceiling to the capped variants; callers parsing
// untrusted input should keep the default or lower it further.
const DefaultMaxBytes int64 = 128 << 20 // 128 MiB

// ErrInputTooLarge is returned by the read functions when the input
// stream exceeds the configured byte ceiling. The decoder stops drawing
// bytes from the input as soon as the limit is crossed; note, however,
// that a single oversized token may already have been buffered by
// [encoding/xml] up to the cap before the limit trips, so the decoder's
// peak working set is a multiple of the cap (see [DefaultMaxBytes]).
var ErrInputTooLarge = errors.New("graphml: input exceeds maximum size")

// keyDecl mirrors a <key> declaration in a GraphML document.
type keyDecl struct {
	ID       string `xml:"id,attr"`
	For      string `xml:"for,attr"`
	AttrName string `xml:"attr.name,attr"`
	AttrType string `xml:"attr.type,attr"`
}

// dataElement mirrors a <data key="..."> with text content.
type dataElement struct {
	Key   string `xml:"key,attr"`
	Value string `xml:",chardata"`
}

// The reader streams the document one <key>, <data> or tag at a time (see
// streamGraphMLFirstGraph); it never holds a whole <node>, less so a
// whole-document DOM, so there is no aggregate document struct.
// The <graphml> root and <graph> container are handled positionally by the
// token loop. The <graph> edgedefault attribute is not consulted: every edge is
// read as one directed relationship from source to target, whatever the
// document declares.

// handler receives the parts of a document's first <graph> in document order.
type handler struct {
	onGraph func(keys []keyDecl) error              // before every other, once
	onNode  func(id string) error                   // for the start of a <node>
	onData  func(node string, d *dataElement) error // for each <data> of that <node>; may be nil
	// onEdge is called for an <edge>, onEdgeData then for each <data> of it other than the
	// weight and the type; onEdgeData may be nil.
	onEdge     func(src, dst, relType string, weight int64) error
	onEdgeData func(d *dataElement) error
}

// streamGraphMLFirstGraph reads r, of which it accepts at most maxBytes bytes when
// maxBytes is positive, and drives the callbacks as [streamTokens] does. The decoder
// takes a document cut inside a character for invalid UTF-8 and drops the cause of the
// cut. So once the cap is crossed the error is [ErrInputTooLarge], and a syntax error
// after a failure of r wraps that failure too (rmp #3974).
func streamGraphMLFirstGraph(
	ctx context.Context,
	r io.Reader,
	maxBytes int64,
	h *handler,
) error {
	src := &sourceReader{r: r}
	var in io.Reader = src
	var capped *limitReader
	if maxBytes > 0 {
		capped = newLimitReader(src, maxBytes)
		in = capped
	}
	elem := &elementReader{r: in, max: MaxElementBytes + elementSlack}
	err := streamTokens(ctx, &tokenReader{Decoder: xml.NewDecoder(elem), in: elem}, h)
	if err == nil {
		return nil
	}
	if capped != nil && capped.exceeded && !errors.Is(err, ErrInputTooLarge) {
		return fmt.Errorf("graphml: parse: %w", ErrInputTooLarge)
	}
	if elem.exceeded && !errors.Is(err, ErrElementTooLarge) {
		return fmt.Errorf("graphml: parse: %w", ErrElementTooLarge)
	}
	var syntax *xml.SyntaxError
	if src.err != nil && errors.As(err, &syntax) {
		return fmt.Errorf("graphml: read: %w (%w)", src.err, err)
	}
	return err
}

// sourceReader keeps the first error of r other than [io.EOF].
type sourceReader struct {
	r   io.Reader
	err error
}

// Read implements [io.Reader].
func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && s.err == nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

// streamTokens tokenises dec and drives the callbacks as each
// part is decoded, retaining at most one <data> at a time
// plus the (capped) <key> declarations — never the whole document. Per the
// GraphML content model graphml ::= (desc?, key*, (data|graph)*) (and this
// package's own writer) every <key> precedes <graph>, so onGraph fires with the
// fully-collected keys before any onNode/onEdge. A <key> that appears after
// <graph> violates the content model; its typed <data> is then treated as an
// unknown key and skipped (the prior whole-document decode collected keys
// regardless of position and would have resolved it — a deliberate, spec-safe
// strictening for malformed input). Only the first <graph> is
// processed, matching the prior reader's doc.Graphs[0] behaviour. onGraph is
// not called when the document contains no <graph>. Decode/token (parse) errors
// are wrapped as "graphml: parse: %w"; callback errors are returned verbatim so
// callers can attach their own context. ctx is checked every 4096 edges.
func streamTokens(
	ctx context.Context,
	dec *tokenReader,
	h *handler,
) error {
	// The document root must be <graphml> (the prior DOM reader pinned this via
	// its root struct tag); position the decoder just inside it so a non-graphml
	// or deeply-nested foreign root is rejected rather than mined for <node>s.
	if err := expectGraphMLRoot(dec); err != nil {
		return err
	}
	var (
		keys   []keyDecl
		budget keyBudget
	)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil // clean end, no <graph>
		}
		if err != nil {
			return fmt.Errorf("graphml: parse: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "key":
				var k keyDecl
				if err := dec.DecodeElement(&k, &t); err != nil {
					return fmt.Errorf("graphml: parse: %w", err)
				}
				if err := budget.add(k.ID, k.For, k.AttrName, k.AttrType); err != nil {
					return err
				}
				keys = append(keys, k)
			case "graph":
				if err := h.onGraph(keys); err != nil {
					return err
				}
				// Stream this graph's children (only the first graph is
				// processed, matching the prior reader's doc.Graphs[0])...
				if err := streamGraphChildren(ctx, dec, h, findWeightKey(keys), findTypeKey(keys), max(minDataPerElement, len(keys)+1)); err != nil {
					return err
				}
				// ...then consume the remaining <graphml> children up to
				// </graphml>, discarding them, so the input byte cap
				// (limitReader) is still enforced over the WHOLE document exactly
				// as the prior whole-document decode was. Tokens are discarded, so
				// this stays O(1) memory even for a large trailing <graph>.
				return drainToGraphMLEnd(dec)
			default:
				// A <graphml> child that is neither <key> nor <graph> (e.g.
				// <desc>): skip its whole subtree so a nested <node>/<edge> is
				// not misread as graph content.
				if err := dec.Skip(); err != nil {
					return fmt.Errorf("graphml: parse: %w", err)
				}
			}
		case xml.EndElement:
			if t.Name.Local == "graphml" {
				return nil // end of document with no <graph>
			}
		}
	}
}

// drainToGraphMLEnd consumes the remaining children of the open <graphml>
// element up to and including its </graphml> end tag, discarding every token.
// It is called after the first <graph> has been folded so the input byte cap is
// enforced over the whole root element (a document that overflows the cap in its
// trailing bytes is still rejected), while a large trailing <graph> is skipped
// in O(1) memory rather than materialised. A single oversized trailing token is
// still bounded by the byte cap on the underlying reader. A truncated document
// (input ending before the root </graphml>) is rejected (fail-stop): in
// practice encoding/xml reports an unclosed-element syntax error at the err
// branch below before a clean EOF is seen, and the io.EOF branch is the
// belt-and-braces backstop that keeps the all-or-nothing contract even if the
// tokenizer ever returned a clean EOF with the root still open — a partial
// parse must never silently succeed.
func drainToGraphMLEnd(dec *tokenReader) error {
	depth := 0 // nesting below the (already-open) <graphml> root
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("graphml: parse: %w", io.ErrUnexpectedEOF)
		}
		if err != nil {
			return fmt.Errorf("graphml: parse: %w", err)
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			if depth == 0 {
				return nil // </graphml>: the root is closed
			}
			depth--
		}
	}
}

// expectGraphMLRoot advances dec to the first StartElement and requires it to
// be <graphml>, matching the prior DOM reader whose root struct tag pinned the
// root. Leading ProcInst / Comment / CharData (the <?xml?> declaration,
// comments, whitespace) are skipped. A foreign or deeply-nested non-graphml
// root fails with a parse error before any content is folded.
func expectGraphMLRoot(dec *tokenReader) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("graphml: parse: %w", err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			if se.Name.Local != "graphml" {
				return fmt.Errorf("graphml: parse: unexpected root element <%s>, want <graphml>", se.Name.Local)
			}
			return nil
		}
	}
}

// streamGraphChildren consumes the children of the current <graph> element and
// hands them to h, until the matching </graph> end tag. weightKey is the id of the key of
// the edge weights and typeKey that of the relationship types, "" for none, and maxData the most <data> of one element. See
// [streamTokens].
func streamGraphChildren(ctx context.Context, dec *tokenReader, h *handler, weightKey, typeKey string, maxData int) error {
	edgeCount := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			// EOF here means an unterminated <graph>; report it as a parse error
			// rather than a silent success.
			return fmt.Errorf("graphml: parse: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "node":
				id := attr(&t, "id")
				if err := h.onNode(id); err != nil {
					return err
				}
				err := streamData(dec, maxData, func(d *dataElement) error {
					if h.onData == nil {
						return nil
					}
					return h.onData(id, d)
				})
				if err != nil {
					return err
				}
			case "edge":
				if edgeCount&0xFFF == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				edgeCount++
				if err := streamEdge(dec, &t, h, weightKey, typeKey, maxData); err != nil {
					return err
				}
			default:
				if err := dec.Skip(); err != nil {
					return fmt.Errorf("graphml: parse: %w", err)
				}
			}
		case xml.EndElement:
			if t.Name.Local == "graph" {
				return nil
			}
		}
	}
}

// edgeHoldBytes is the text of the <data> of one <edge> that a reader holds while the weight
// and the type may still follow.
const edgeHoldBytes = 16 << 20

// ErrLateEdgeData is returned for an <edge> whose weight or relationship type comes after
// more than 16 MiB of other <data>. The writers put both first.
var ErrLateEdgeData = errors.New("graphml: weight or type of an edge after its properties")

// streamEdge reads the rest of the <edge> that start opens and hands it to h.
func streamEdge(dec *tokenReader, start *xml.StartElement, h *handler, weightKey, typeKey string, maxData int) error {
	src, dst := attr(start, "source"), attr(start, "target")
	var (
		weight  int64
		relType string
		held    []dataElement
		bytes   int
		opened  bool
	)
	open := func() error {
		opened = true
		if err := h.onEdge(src, dst, relType, weight); err != nil {
			return err
		}
		for i := range held {
			if err := h.onEdgeData(&held[i]); err != nil {
				return err
			}
		}
		held = nil
		return nil
	}
	err := streamData(dec, maxData, func(d *dataElement) error {
		isWeight, isType := weightKey != "" && d.Key == weightKey, typeKey != "" && d.Key == typeKey
		switch {
		case (isWeight || isType) && opened:
			return fmt.Errorf("%w: from %s to %s", ErrLateEdgeData, storeio.Brief(src), storeio.Brief(dst))
		case isWeight:
			v, err := strconv.ParseInt(d.Value, 10, 64)
			if err != nil {
				return fmt.Errorf("graphml: edge (%s,%s) weight %s: %w", storeio.Brief(src), storeio.Brief(dst), storeio.Brief(d.Value), err)
			}
			weight = v
		case isType:
			relType = d.Value
		case h.onEdgeData == nil:
		case opened:
			return h.onEdgeData(d)
		default:
			held = append(held, *d)
			if bytes += len(d.Key) + len(d.Value) + 32; bytes > edgeHoldBytes {
				return open()
			}
		}
		return nil
	})
	if err != nil || opened {
		return err
	}
	return open()
}

// findTypeKey returns the id of the key of the relationship types: [relTypeKeyID], unless
// the document declares that id for something of its own.
func findTypeKey(keys []keyDecl) string {
	for _, k := range keys {
		if k.ID == relTypeKeyID && (k.AttrName != relTypeKeyID || k.For == "node") {
			return ""
		}
	}
	return relTypeKeyID
}

// streamData reads the children of the open element to its end tag and calls fn with each
// <data>, of which it accepts maxData.
func streamData(dec *tokenReader, maxData int, fn func(d *dataElement) error) error {
	for n := 0; ; {
		tok, err := dec.Token()
		if err != nil {
			return fmt.Errorf("graphml: parse: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local != "data" {
				if err := dec.Skip(); err != nil {
					return fmt.Errorf("graphml: parse: %w", err)
				}
				continue
			}
			n++
			if n > maxData {
				return ErrTooManyData
			}
			var d dataElement
			if err := dec.DecodeElement(&d, &t); err != nil {
				return fmt.Errorf("graphml: parse: %w", err)
			}
			if err := fn(&d); err != nil {
				return err
			}
		case xml.EndElement:
			return nil
		}
	}
}

// attr returns the attribute name of start, "" when it has none.
func attr(start *xml.StartElement, name string) string {
	v := ""
	for _, a := range start.Attr {
		if a.Name.Local == name {
			v = a.Value
		}
	}
	return v
}

// ReadInto parses a GraphML document from r into an adjacency list.
// Returns the loaded list, the number of edges added, and an error
// on parse failure. Each <edge> becomes one directed relationship from
// source to target, including in a document whose <graph> declares
// edgedefault="undirected". An adjacency list holds nodes, edges and weights:
// labels, properties and relationship types are left out. [ReadWithProps] reads
// them.
func ReadInto(r io.Reader) (*adjlist.AdjList[string, int64], int, error) {
	a, n, err := ReadIntoCtx(context.Background(), r)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.ReadInto.errors", 1)
	}
	return a, n, err
}

// ReadIntoCtx is the context-aware variant of [ReadInto]. ctx.Err()
// is checked every 4096 edges. The input is capped at [DefaultMaxBytes];
// use [ReadIntoCappedCtx] for an explicit ceiling.
//
// On any error — a parse error, context cancellation, or the
// [ErrInputTooLarge] cap — the returned graph is nil; the import is
// all-or-nothing at the in-memory level, so a caller cannot accidentally
// commit a half-built graph. The typed error is returned unchanged; only
// the graph value is discarded.
func ReadIntoCtx(ctx context.Context, r io.Reader) (*adjlist.AdjList[string, int64], int, error) {
	return ReadIntoCappedCtx(ctx, r, DefaultMaxBytes)
}

// ReadIntoCappedCtx is [ReadIntoCtx] with an explicit input-size
// ceiling. When maxBytes > 0 the decoder fails with [ErrInputTooLarge]
// the moment consumption exceeds the limit, before the whole document
// is buffered; a value of zero or less disables the cap.
//
// On any error the returned graph is nil (see [ReadIntoCtx]); the import
// is all-or-nothing at the in-memory level.
//
// GraphML decode + key lookup + per-edge parse + ctx tick
func ReadIntoCappedCtx(ctx context.Context, r io.Reader, maxBytes int64) (*adjlist.AdjList[string, int64], int, error) {
	defer metrics.Time("graph.io.graphml.ReadInto").Stop()
	var (
		a        *adjlist.AdjList[string, int64]
		added    int
		declared storeio.Declared
	)
	err := streamGraphMLFirstGraph(ctx, r, maxBytes, &handler{
		onGraph: func([]keyDecl) error {
			a = adjlist.New[string, int64](adjlist.Config{})
			return nil
		},
		onNode: func(id string) error {
			if err := declared.Add(id); err != nil {
				return fmt.Errorf("graphml: %w", err)
			}
			if err := a.AddNode(id); err != nil {
				return fmt.Errorf("graphml: AddNode(%s): %w", storeio.Brief(id), err)
			}
			return nil
		},
		onEdge: func(src, dst, _ string, weight int64) error {
			if err := a.AddEdge(src, dst, weight); err != nil {
				return fmt.Errorf("graphml: AddEdge(%s, %s): %w", storeio.Brief(src), storeio.Brief(dst), err)
			}
			added++
			return nil
		},
	})
	if err != nil {
		metrics.IncCounter("graph.io.graphml.ReadIntoCtx.errors", 1)
		return nil, added, err
	}
	// No <graph> element: an empty directed graph (matches the prior
	// len(doc.Graphs) == 0 behaviour).
	if a == nil {
		return adjlist.New[string, int64](adjlist.Config{}), 0, nil
	}
	return a, added, nil
}

func findWeightKey(keys []keyDecl) string {
	for _, k := range keys {
		if k.AttrName == "weight" && (k.For == "edge" || k.For == "all" || k.For == "") {
			return k.ID
		}
	}
	return ""
}
