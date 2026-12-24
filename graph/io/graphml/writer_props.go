package graphml

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/jsontext"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrInvalidXMLChar is returned by [WriteWithProps] and [WriteWithPropsCtx]
// when a node id, property key, or string property value contains a
// character that XML 1.0 cannot represent — the C0 control characters
// other than tab, newline, and carriage return (U+0000–U+0008, U+000B,
// U+000C, U+000E–U+001F), or an invalid UTF-8 byte.
//
// Go's [encoding/xml] silently substitutes such characters with the
// Unicode replacement character (U+FFFD), which destroys the original
// bytes irreversibly. To preserve integrity the writer fails fast with
// this typed error rather than emitting corrupted output; callers needing
// to carry arbitrary bytes through a property should use the JSONL
// encoder, which escapes control characters losslessly, or store the
// payload as a [lpg.BytesValue].
var ErrInvalidXMLChar = errors.New("graphml: value contains a character not representable in XML 1.0")

// xmlValidChar reports whether r is in the XML 1.0 Char production, the
// exact set [encoding/xml] would emit verbatim. Characters outside it are
// replaced with U+FFFD by the encoder, so the writer rejects them.
func xmlValidChar(r rune) bool {
	return r == 0x09 || r == 0x0A || r == 0x0D ||
		(r >= 0x20 && r <= 0xD7FF) ||
		(r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

// validateXMLText returns [ErrInvalidXMLChar] if s contains any rune that
// XML 1.0 cannot represent, or an invalid UTF-8 byte (which the encoder
// would also coerce to U+FFFD). A literal, well-formed U+FFFD already
// present in s is permitted — it is valid XML and round-trips faithfully.
func validateXMLText(s string) error {
	for i, r := range s {
		if r == utf8.RuneError {
			// Ranging yields RuneError both for a genuine U+FFFD (3 bytes)
			// and for an invalid UTF-8 byte (1 byte). Only the latter is
			// lossy, so distinguish them by the decoded width.
			if _, size := utf8.DecodeRuneInString(s[i:]); size == 1 {
				return fmt.Errorf("%w: invalid UTF-8 at byte offset %d", ErrInvalidXMLChar, i)
			}
			continue
		}
		if !xmlValidChar(r) {
			return fmt.Errorf("%w: U+%04X at byte offset %d", ErrInvalidXMLChar, r, i)
		}
	}
	return nil
}

// graphMLAttrType maps a [lpg.PropertyKind] to the GraphML attr.type
// string used in a <key> declaration. The standard GraphML types are
// used for Int64, Float64, Bool, and String. For Time, Bytes, List and
// Temporal we use non-standard but self-describing type tags ("time",
// "bytes", "list", "temporal", "point") so that the round-trip restores the original
// PropertyKind rather than silently degrading to PropString.
func graphMLAttrType(k lpg.PropertyKind) string {
	switch k {
	case lpg.PropInt64:
		return "long"
	case lpg.PropFloat64:
		return "double"
	case lpg.PropBool:
		return "boolean"
	case lpg.PropString:
		return "string"
	case lpg.PropTime:
		return "time"
	case lpg.PropBytes:
		return "bytes"
	case lpg.PropList:
		return "list"
	case lpg.PropTemporal:
		return "temporal"
	case lpg.PropPoint:
		return "point"
	default:
		return "string"
	}
}

// serialisePropertyValue serialises v to its GraphML text representation.
// For PropTime: RFC3339Nano. For PropBytes: base64 standard encoding.
// For PropFloat64: 'g' format, with the non-finite values rendered as the
// XML-Schema xs:double lexical forms "INF", "-INF", and "NaN" so that
// conformant GraphML parsers (NetworkX, the Java stack) accept them — Go's
// native "+Inf"/"-Inf" text is rejected by xs:double. Other kinds fall
// back to fmt.Sprintf.
func serialisePropertyValue(v lpg.PropertyValue) (string, error) {
	return serialisePropertyValueDepth(v, 0)
}

const (
	// maxEncodedListDepth bounds list-property nesting during serialisation,
	// guarding the recursive encoder's stack (matches packstream's maxValueDepth).
	maxEncodedListDepth = 128
	// maxEncodedPropertyBytes caps the serialised size of a single property
	// value. The list encoding embeds each nested level as a re-escaped JSON
	// string, so serialised size grows ~4x per nesting level (#1792); without a
	// cap a list nested a few dozen deep OOMs/hangs the writer from a trivially
	// small in-memory value. The cap trips at the innermost level that first
	// exceeds it, bounding writer memory. Realistic values are orders below this.
	maxEncodedPropertyBytes = 64 << 20 // 64 MiB
)

// ErrPropertyValueTooLarge is the fail-stop guard against the nested-list
// re-escaping blowup (#1792); ErrPropertyNestingTooDeep guards recursion depth.
var (
	ErrPropertyValueTooLarge  = errors.New("graphml: encoded property value exceeds size limit")
	ErrPropertyNestingTooDeep = errors.New("graphml: property value nesting too deep")
)

func serialisePropertyValueDepth(v lpg.PropertyValue, depth int) (string, error) {
	if depth > maxEncodedListDepth {
		return "", ErrPropertyNestingTooDeep
	}
	switch v.Kind() {
	case lpg.PropString:
		s, _ := v.String()
		return s, nil
	case lpg.PropInt64:
		i, _ := v.Int64()
		return strconv.FormatInt(i, 10), nil
	case lpg.PropFloat64:
		f, _ := v.Float64()
		switch {
		case math.IsNaN(f):
			return "NaN", nil
		case math.IsInf(f, 1):
			return "INF", nil
		case math.IsInf(f, -1):
			return "-INF", nil
		}
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	case lpg.PropBool:
		b, _ := v.Bool()
		if b {
			return "true", nil
		}
		return "false", nil
	case lpg.PropTime:
		t, _ := v.Time()
		// Format in the value's own location so a non-UTC offset round-trips
		// faithfully (instant AND offset survive), instead of silently
		// normalising to UTC (#1769). RFC3339Nano renders the offset or "Z".
		return t.Format(time.RFC3339Nano), nil
	case lpg.PropBytes:
		b, _ := v.Bytes()
		return base64.StdEncoding.EncodeToString(b), nil
	case lpg.PropTemporal:
		// "<kind>:<canonical text>", e.g. "date:2024-02-29" (rmp #3186).
		t, _ := v.Temporal()
		if err := checkTemporalRange(t); err != nil {
			return "", err
		}
		text, err := t.MarshalText()
		if err != nil {
			return "", err
		}
		return string(text), nil
	case lpg.PropPoint:
		// "<srid>;<x>;<y>[;<z>]" (rmp #2048).
		p, _ := v.Point()
		text, err := p.MarshalText()
		if err != nil {
			return "", err
		}
		return string(text), nil
	case lpg.PropList:
		elems, _ := v.List()
		// Encode as a JSON array of [kindString, encodedValueString] pairs.
		// This mirrors the JSONL wire format so the two encoders stay in sync.
		pairs := make([][2]string, len(elems))
		for i, elem := range elems {
			ev, err := serialisePropertyValueDepth(elem, depth+1)
			if err != nil {
				return "", err
			}
			pairs[i] = [2]string{graphMLAttrType(elem.Kind()), ev}
		}
		b, err := json.Marshal(pairs)
		if err != nil {
			return "", err
		}
		if len(b) > maxEncodedPropertyBytes {
			return "", ErrPropertyValueTooLarge
		}
		return string(b), nil
	default:
		return fmt.Sprintf("%v", v), nil
	}
}

// deserialisePropertyValue converts the text s to a [lpg.PropertyValue]
// according to the GraphML attr.type in attrType.
//
// Standard types ("long", "int", "double", "float", "boolean", "string") are
// handled as per the GraphML specification. Non-standard type tags written by
// [graphMLAttrType] ("time", "bytes", "list") are decoded back to their
// original PropertyKind so that round-trips are lossless.
func deserialisePropertyValue(attrType, s string) (lpg.PropertyValue, error) {
	switch attrType {
	case "long", "int":
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse long %q: %w", s, err)
		}
		return lpg.Int64Value(i), nil
	case "double", "float":
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse double %q: %w", s, err)
		}
		return lpg.Float64Value(f), nil
	case "boolean":
		switch s {
		case "true", "1":
			return lpg.BoolValue(true), nil
		case "false", "0":
			return lpg.BoolValue(false), nil
		default:
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse boolean %q: unrecognised value", s)
		}
	case "time":
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse time %q: %w", s, err)
		}
		return lpg.TimeValue(t), nil
	case "bytes":
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse bytes %q: %w", s, err)
		}
		return lpg.BytesValue(b), nil
	case "temporal":
		var t lpg.Temporal
		if err := t.UnmarshalText([]byte(s)); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse temporal %q: %w", s, err)
		}
		if err := checkTemporalRange(t); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse temporal %q: %w", s, err)
		}
		return lpg.TemporalValue(t), nil
	case "point":
		var p lpg.Point
		if err := p.UnmarshalText([]byte(s)); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse point %q: %w", s, err)
		}
		return lpg.PointValue(p), nil
	case "list":
		// The value is a JSON array of [attrTypeString, encodedValueString] pairs.
		pairs, err := jsontext.UnmarshalPairs([]byte(s))
		if err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse list %q: %w", s, surrogateErr(err))
		}
		elems := make([]lpg.PropertyValue, len(pairs))
		for i, p := range pairs {
			elem, err := deserialisePropertyValue(p[0], p[1])
			if err != nil {
				return lpg.PropertyValue{}, fmt.Errorf("graphml: list[%d]: %w", i, err)
			}
			elems[i] = elem
		}
		return lpg.ListValue(elems), nil
	default:
		// "string" or any unknown type — treat as plain string.
		return lpg.StringValue(s), nil
	}
}

// surrogateErr makes an error for a lone surrogate escape in the JSON text of a
// list or of the labels match [ErrInvalidXMLChar]: a surrogate is no XML character.
func surrogateErr(err error) error {
	if errors.Is(err, jsontext.ErrLoneSurrogate) {
		return fmt.Errorf("%w: %w", ErrInvalidXMLChar, err)
	}
	return err
}

// WriteWithProps writes a GraphML document to w for the LPG g.
// A <key> declaration is emitted for every (property name, kind) pair
// encountered across all nodes, with attr.type set to the GraphML
// equivalent of the kind. Properties are serialised as <data> child
// elements of their respective <node> elements. Edge weights are written
// with the standard id="w" key.
//
// The export is [WriteStoreWithProps] over the paged store behind g: it reads
// one snapshot, pinned for the whole export, so the document is a
// transactionally consistent image of g whatever writers run concurrently,
// and a removed node, its incident edges and every <key> declaration only its
// properties would justify are never exported. Every node must carry a user
// key ([ErrUnkeyedNode] otherwise). A graph whose backend is not the paged
// engine returns an error wrapping [lpg.ErrBackendUnsupported].
//
// Concurrency: WriteWithProps and [WriteWithPropsCtx] are safe to call
// concurrently with any reader or writer of g.
func WriteWithProps(w io.Writer, g *lpg.Graph[string, int64]) error {
	err := WriteWithPropsCtx(context.Background(), w, g)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.WriteWithProps.errors", 1)
	}
	return err
}

// WriteWithPropsCtx is the context-aware variant of [WriteWithProps]: ctx is
// checked every 4096 records read, as [WriteStoreWithPropsCtx] checks it.
func WriteWithPropsCtx(ctx context.Context, w io.Writer, g *lpg.Graph[string, int64]) error {
	defer metrics.Time("graph.io.graphml.WriteWithProps").Stop()
	pg, ok := g.Backend().(*paged.Graph[string, int64])
	if !ok {
		metrics.IncCounter("graph.io.graphml.WriteWithPropsCtx.errors", 1)
		return fmt.Errorf("graphml: export of a %T backend: %w", g.Backend(), lpg.ErrBackendUnsupported)
	}
	err := writeStore(ctx, w, pg, true)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.WriteWithPropsCtx.errors", 1)
	}
	return err
}

// encodeDataElem emits a single <data key="k">value</data> token sequence.
func encodeDataElem(enc *xml.Encoder, key, value string) error {
	type dataElem struct {
		XMLName xml.Name `xml:"data"`
		Key     string   `xml:"key,attr"`
		Value   string   `xml:",chardata"`
	}
	return enc.EncodeElement(dataElem{Key: key, Value: value},
		xml.StartElement{Name: xml.Name{Local: "data"}})
}

// labelsKeyID is the reserved <key id> carrying a node's labels (#1793). Like
// the "w" weight key it has no "p_" prefix, so it never collides with a
// property key (which assignKeyIDs always prefixes with "p_").
const labelsKeyID = "labels"

// keyRef names one <key> declaration of the writer: a property name with a kind.
type keyRef struct {
	name string
	kind lpg.PropertyKind
}

// assignKeyIDs returns the <key id="..."> of every (property name, kind) pair. The
// "p_" prefix keeps them apart from the reserved "w" and "labels" keys. A name with a
// single kind keeps the legacy id "p_<name>", so homogeneous exports are
// byte-identical; a name with several kinds gets one id per kind,
// "p_<name>_<attrType>", so each value round-trips with its own type (#1791).
//
// The second form can spell the first one of another name: a property "a" of kinds
// long and string, and a property "a_long". A "_" is then appended until the id is
// free; with one id for both, a reader took the values of one property for the other
// (rmp #4000).
func assignKeyIDs(names []string, kinds map[string]map[lpg.PropertyKind]struct{}) map[keyRef]string {
	ids := make(map[keyRef]string, len(names))
	used := make(map[string]struct{}, len(names))
	for _, name := range names {
		if len(kinds[name]) == 1 {
			for kind := range kinds[name] {
				ids[keyRef{name, kind}] = "p_" + name
			}
			used["p_"+name] = struct{}{}
		}
	}
	for _, name := range names {
		if len(kinds[name]) == 1 {
			continue
		}
		for _, kind := range sortedKinds(kinds[name]) {
			id := "p_" + name + "_" + graphMLAttrType(kind)
			for _, taken := used[id]; taken; _, taken = used[id] {
				id += "_"
			}
			used[id] = struct{}{}
			ids[keyRef{name, kind}] = id
		}
	}
	return ids
}

// sortedNames returns the map keys in a stable lexicographic order so the
// GraphML output is deterministic regardless of map-iteration order.
func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	// Insertion-sort: key count is typically small (< 64 properties).
	for i := 1; i < len(out); i++ {
		j := i
		for j > 0 && out[j-1] > out[j] {
			out[j-1], out[j] = out[j], out[j-1]
			j--
		}
	}
	return out
}

// sortedKinds returns the kinds in a set ordered by their GraphML attr.type
// string, so the per-kind <key> declarations for a heterogeneous name are
// emitted deterministically.
func sortedKinds(set map[lpg.PropertyKind]struct{}) []lpg.PropertyKind {
	out := make([]lpg.PropertyKind, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		j := i
		for j > 0 && graphMLAttrType(out[j-1]) > graphMLAttrType(out[j]) {
			out[j-1], out[j] = out[j], out[j-1]
			j--
		}
	}
	return out
}

// ReadWithProps parses a GraphML document from r and returns an
// [lpg.Graph] with typed node properties derived from <key>
// declarations and <data> elements. Edge weights are read via the
// standard "weight" key. The second return value is the number of
// edges added.
func ReadWithProps(r io.Reader) (*lpg.Graph[string, int64], int, error) {
	g, n, err := ReadWithPropsCtx(context.Background(), r)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.ReadWithProps.errors", 1)
	}
	return g, n, err
}

// ReadWithPropsCtx is the context-aware variant of [ReadWithProps]. The
// input is capped at [DefaultMaxBytes]; use [ReadWithPropsCappedCtx] for
// an explicit ceiling.
//
// On any error — a parse error, context cancellation, or the
// [ErrInputTooLarge] cap — the returned graph is nil; the import is
// all-or-nothing at the in-memory level, so a caller cannot accidentally
// commit a half-built graph. The half-built graph is closed; the typed error
// is returned unchanged (joined with the close error only when the close
// fails). On success the caller owns the returned graph and must close it
// ([lpg.Graph.Close]).
func ReadWithPropsCtx(ctx context.Context, r io.Reader) (*lpg.Graph[string, int64], int, error) {
	return ReadWithPropsCappedCtx(ctx, r, DefaultMaxBytes)
}

// ReadWithPropsCappedCtx is [ReadWithPropsCtx] with an explicit
// input-size ceiling. When maxBytes > 0 the decoder fails with
// [ErrInputTooLarge] the moment consumption exceeds the limit, before
// the whole document is buffered; a value of zero or less disables the
// cap.
//
// On any error the returned graph is nil (see [ReadWithPropsCtx]); the
// import is all-or-nothing at the in-memory level.
//
// GraphML typed-property read: key index + node props + edge decode + ctx tick
func ReadWithPropsCappedCtx(ctx context.Context, r io.Reader, maxBytes int64) (*lpg.Graph[string, int64], int, error) {
	defer metrics.Time("graph.io.graphml.ReadWithProps").Stop()
	g, added, err := readWithProps(ctx, r, maxBytes)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.ReadWithPropsCtx.errors", 1)
		if g != nil {
			if cerr := g.Close(); cerr != nil {
				err = errors.Join(err, cerr)
			}
		}
		return nil, added, err
	}
	if g == nil {
		// No <graph> element: an empty directed graph (matches the prior
		// len(doc.Graphs) == 0 behaviour).
		if g, err = newPropsGraph(ctx); err != nil {
			metrics.IncCounter("graph.io.graphml.ReadWithPropsCtx.errors", 1)
			return nil, 0, err
		}
	}
	return g, added, nil
}

// readWithProps is the body of [ReadWithPropsCappedCtx]: it returns the graph
// it built (nil when the document has no <graph> element) even on error, so
// the caller closes it.
func readWithProps(ctx context.Context, r io.Reader, maxBytes int64) (*lpg.Graph[string, int64], int, error) {
	var (
		g         *lpg.Graph[string, int64]
		keyIndex  map[string]keyDecl
		weightKey string
		added     int
	)
	err := streamGraphMLFirstGraph(ctx, r, maxBytes,
		func(keys []keyDecl) error {
			// Index <key> declarations by id so data elements resolve in O(1);
			// track the weight key separately. Keys precede <graph> per the
			// GraphML spec and this package's writer, so the index is complete
			// before any node/edge is folded.
			keyIndex = make(map[string]keyDecl, len(keys))
			for _, k := range keys {
				keyIndex[k.ID] = k
			}
			weightKey = findWeightKey(keys)
			var err error
			g, err = newPropsGraph(ctx)
			return err
		},
		func(n *nodeElement) error {
			if err := g.AddNode(n.ID); err != nil {
				return fmt.Errorf("graphml: AddNode(%q): %w", n.ID, err)
			}
			for _, d := range n.Data {
				// Reserved node-label key (#1793): the value is a JSON array of
				// label strings; restore them via SetNodeLabel rather than
				// decoding a property. Handled before the keyIndex lookup so it
				// works even if a writer ever omits the <key> declaration.
				if d.Key == labelsKeyID {
					var labels []string
					if err := jsontext.Unmarshal([]byte(d.Value), &labels); err != nil {
						return fmt.Errorf("graphml: node %q labels: %w", n.ID, surrogateErr(err))
					}
					for _, lbl := range labels {
						if err := g.SetNodeLabel(n.ID, lbl); err != nil {
							return fmt.Errorf("graphml: node %q SetNodeLabel(%q): %w", n.ID, lbl, err)
						}
					}
					continue
				}
				decl, ok := keyIndex[d.Key]
				if !ok {
					continue
				}
				// Skip the edge-weight key if it appears on a node, unless it is
				// declared for nodes too: it is then a property of the node.
				if d.Key == weightKey && decl.For == "edge" {
					continue
				}
				pv, err := deserialisePropertyValue(decl.AttrType, d.Value)
				if err != nil {
					return fmt.Errorf("graphml: node %q key %q: %w", n.ID, decl.AttrName, err)
				}
				if err := g.SetNodeProperty(n.ID, decl.AttrName, pv); err != nil {
					return fmt.Errorf("graphml: SetNodeProperty(%q, %q): %w", n.ID, decl.AttrName, err)
				}
			}
			return nil
		},
		func(e *edgeElement) error {
			var w int64
			for _, d := range e.Data {
				if d.Key == weightKey && weightKey != "" {
					v, err := strconv.ParseInt(d.Value, 10, 64)
					if err != nil {
						return fmt.Errorf("graphml: edge (%q,%q) weight %q: %w", e.Source, e.Target, d.Value, err)
					}
					w = v
				}
			}
			if err := g.AddEdge(e.Source, e.Target, w); err != nil {
				return fmt.Errorf("graphml: AddEdge(%q, %q): %w", e.Source, e.Target, err)
			}
			added++
			return nil
		},
	)
	return g, added, err
}

// newPropsGraph returns the empty graph [ReadWithPropsCappedCtx] fills:
// string keys, int64 weights.
func newPropsGraph(ctx context.Context) (*lpg.Graph[string, int64], error) {
	return lpg.NewCtx[string, int64](ctx, lpg.Config{}, codec.String(), codec.Int64Weight())
}
