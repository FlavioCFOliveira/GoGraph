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
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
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
		return lpg.TemporalValue(t), nil
	case "point":
		var p lpg.Point
		if err := p.UnmarshalText([]byte(s)); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse point %q: %w", s, err)
		}
		return lpg.PointValue(p), nil
	case "list":
		// The value is a JSON array of [attrTypeString, encodedValueString] pairs.
		var pairs [][2]string
		if err := json.Unmarshal([]byte(s), &pairs); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("graphml: parse list %q: %w", s, err)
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

// WriteWithProps writes a GraphML document to w for the LPG g.
// A <key> declaration is emitted for every property key encountered
// across all nodes, with attr.type set to the GraphML equivalent
// of the first value seen for that key. Properties are serialised as
// <data> child elements of their respective <node> elements.
// Edge weights are written with the standard id="w" key.
//
// Tombstoned nodes — those removed via [lpg.Graph.RemoveNode] — are
// excluded, together with every incident edge and every <key>
// declaration only their properties would justify, so an export→import
// round trip never resurrects deleted data.
//
// Concurrency: WriteWithProps and [WriteWithPropsCtx] are safe to call while
// other goroutines write to g. <node> elements cover the nodes interned when
// the <node> walk ran; <edge> elements are bounded by the
// [adjlist.AdjList.MaxNodeID] read just before that walk, so an edge incident
// to a node created after that read is omitted and every <edge> references an
// emitted <node>. Properties, labels and
// adjacency are read per node, so the output is not an atomic snapshot of the
// graph: a concurrent write may be reflected for some nodes and not for
// others. For a transactionally consistent export, stop the writers first.
func WriteWithProps(w io.Writer, g *lpg.Graph[string, int64]) error {
	err := WriteWithPropsCtx(context.Background(), w, g)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.WriteWithProps.errors", 1)
	}
	return err
}

// WriteWithPropsCtx is the context-aware variant of [WriteWithProps].
// ctx.Err() is checked before the node and edge encoding phases.
//
// GraphML typed-property write: key scan + XML emit + node/edge loop
func WriteWithPropsCtx(ctx context.Context, w io.Writer, g *lpg.Graph[string, int64]) error {
	defer metrics.Time("graph.io.graphml.WriteWithProps").Stop()
	if err := ctx.Err(); err != nil {
		metrics.IncCounter("graph.io.graphml.WriteWithPropsCtx.errors", 1)
		return err
	}

	a := g.AdjList()

	// The Mapper retains tombstoned (logically removed) ids for NodeID
	// stability; exporting them would resurrect deleted nodes on
	// re-import. Build the removed set once so every pass below skips
	// them — and their incident edges — with an O(1) lookup.
	var dead map[graph.NodeID]struct{}
	if ids := g.TombstonedIDsStored(); len(ids) > 0 {
		dead = make(map[graph.NodeID]struct{}, len(ids))
		for _, id := range ids {
			dead[id] = struct{}{}
		}
	}

	// First pass: collect, for every property-key name, the SET of value kinds
	// observed across all live nodes. GraphML declares attr.type per <key>, so a
	// name carrying more than one kind needs one <key> per kind to round-trip
	// faithfully (#1791); a name with a single kind keeps the legacy single
	// declaration (and id) so homogeneous exports are byte-identical.
	keyKinds := make(map[string]map[lpg.PropertyKind]struct{})
	anyLabels := false
	scanKinds := func(id graph.NodeID, name string) {
		if _, gone := dead[id]; gone {
			return
		}
		props := g.NodeProperties(name)
		for k, v := range props {
			set, ok := keyKinds[k]
			if !ok {
				set = make(map[lpg.PropertyKind]struct{})
				keyKinds[k] = set
			}
			set[v.Kind()] = struct{}{}
		}
		if len(g.NodeLabels(name)) > 0 {
			anyLabels = true
		}
	}
	// One pooled pair buffer serves both walks of this export.
	refs := getNodeRefs()
	defer putNodeRefs(refs)
	walkNodeRefs(a, refs)
	for _, r := range *refs {
		scanKinds(r.id, r.name)
	}

	if _, err := io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")

	root := xml.StartElement{
		Name: xml.Name{Local: "graphml"},
		Attr: []xml.Attr{{Name: xml.Name{Local: "xmlns"}, Value: "http://graphml.graphdrawing.org/xmlns"}},
	}
	if err := enc.EncodeToken(root); err != nil {
		return err
	}

	// Emit the standard edge-weight <key>.
	if err := enc.EncodeElement(struct {
		XMLName  xml.Name `xml:"key"`
		ID       string   `xml:"id,attr"`
		For      string   `xml:"for,attr"`
		AttrName string   `xml:"attr.name,attr"`
		AttrType string   `xml:"attr.type,attr"`
	}{ID: "w", For: "edge", AttrName: "weight", AttrType: "long"}, xml.StartElement{Name: xml.Name{Local: "key"}}); err != nil {
		return err
	}

	// Emit the reserved node-label <key> only when some node is labelled, so a
	// label-less graph's output stays byte-identical and back-compatible (#1793).
	// Its id (labelsKeyID) never collides with a property key (those are
	// "p_<name>"-prefixed), mirroring the reserved "w" weight key.
	if anyLabels {
		if err := enc.EncodeElement(struct {
			XMLName  xml.Name `xml:"key"`
			ID       string   `xml:"id,attr"`
			For      string   `xml:"for,attr"`
			AttrName string   `xml:"attr.name,attr"`
			AttrType string   `xml:"attr.type,attr"`
		}{ID: labelsKeyID, For: "node", AttrName: "labels", AttrType: "string"}, xml.StartElement{Name: xml.Name{Local: "key"}}); err != nil {
			return err
		}
	}

	// Emit <key> declarations. A homogeneous name gets one declaration with the
	// legacy "p_<name>" id; a heterogeneous name gets one declaration per kind,
	// each with a per-kind id, so every value round-trips with its own type.
	// Deterministic ordering: names lexicographically, kinds by attr.type.
	propKeyNames := sortedNames(keyKinds)
	for _, kn := range propKeyNames {
		if err := validateXMLText(kn); err != nil {
			metrics.IncCounter("graph.io.graphml.WriteWithPropsCtx.errors", 1)
			return fmt.Errorf("graphml: property key %q: %w", kn, err)
		}
		kinds := sortedKinds(keyKinds[kn])
		multi := len(kinds) > 1
		for _, kind := range kinds {
			if err := enc.EncodeElement(struct {
				XMLName  xml.Name `xml:"key"`
				ID       string   `xml:"id,attr"`
				For      string   `xml:"for,attr"`
				AttrName string   `xml:"attr.name,attr"`
				AttrType string   `xml:"attr.type,attr"`
			}{ID: graphMLKeyID(kn, kind, multi), For: "node", AttrName: kn, AttrType: graphMLAttrType(kind)},
				xml.StartElement{Name: xml.Name{Local: "key"}}); err != nil {
				return err
			}
		}
	}

	const dir = "directed"
	graphStart := xml.StartElement{
		Name: xml.Name{Local: "graph"},
		Attr: []xml.Attr{
			{Name: xml.Name{Local: "id"}, Value: "G"},
			{Name: xml.Name{Local: "edgedefault"}, Value: dir},
		},
	}
	if err := enc.EncodeToken(graphStart); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		metrics.IncCounter("graph.io.graphml.WriteWithPropsCtx.errors", 1)
		return err
	}

	// Emit <node> elements with <data> children for each property.
	var encErr error
	emitNode := func(id graph.NodeID, name string) bool {
		if _, gone := dead[id]; gone {
			return true
		}
		if encErr = validateXMLText(name); encErr != nil {
			encErr = fmt.Errorf("graphml: node id %q: %w", name, encErr)
			return false
		}
		nodeStart := xml.StartElement{Name: xml.Name{Local: "node"},
			Attr: []xml.Attr{{Name: xml.Name{Local: "id"}, Value: name}}}
		if encErr = enc.EncodeToken(nodeStart); encErr != nil {
			return false
		}
		props := g.NodeProperties(name)
		for _, kn := range propKeyNames {
			v, ok := props[kn]
			if !ok {
				continue
			}
			sv, sErr := serialisePropertyValue(v)
			if sErr != nil {
				encErr = fmt.Errorf("graphml: node %q property %q: %w", name, kn, sErr)
				return false
			}
			if encErr = validateXMLText(sv); encErr != nil {
				encErr = fmt.Errorf("graphml: node %q property %q: %w", name, kn, encErr)
				return false
			}
			encErr = encodeDataElem(enc, graphMLKeyID(kn, v.Kind(), len(keyKinds[kn]) > 1), sv)
			if encErr != nil {
				return false
			}
		}
		// Emit the node's labels under the reserved label key (#1793). Labels
		// are JSON-encoded so any label text (including commas) round-trips.
		if labels := g.NodeLabels(name); len(labels) > 0 {
			// NodeLabels returns a fresh slice in unspecified order — a node
			// with more than eight labels holds them in a Go map — so sort it,
			// keeping the export a deterministic function of the graph, as the
			// property keys already are (rmp #2519).
			slices.Sort(labels)
			lj, mErr := json.Marshal(labels)
			if mErr != nil {
				encErr = fmt.Errorf("graphml: node %q labels: %w", name, mErr)
				return false
			}
			if encErr = validateXMLText(string(lj)); encErr != nil {
				encErr = fmt.Errorf("graphml: node %q labels: %w", name, encErr)
				return false
			}
			if encErr = encodeDataElem(enc, labelsKeyID, string(lj)); encErr != nil {
				return false
			}
		}
		encErr = enc.EncodeToken(nodeStart.End())
		return encErr == nil
	}
	// edgeBound is read before the <node> walk, so every edge endpoint below
	// it was interned before that walk and is emitted as a <node>: no <edge>
	// references a node a concurrent writer created mid-export (rmp #2902).
	edgeBound := uint64(a.MaxNodeID())
	walkNodeRefs(a, refs)
	for _, r := range *refs {
		if !emitNode(r.id, r.name) {
			break
		}
	}
	if encErr != nil {
		metrics.IncCounter("graph.io.graphml.WriteWithPropsCtx.errors", 1)
		return encErr
	}

	if err := ctx.Err(); err != nil {
		metrics.IncCounter("graph.io.graphml.WriteWithPropsCtx.errors", 1)
		return err
	}

	// Emit <edge> elements using the same batched-name pattern as the
	// plain writer, skipping any edge incident to a tombstoned node.
	if err := encodeEdges(enc, a, edgeBound, dead); err != nil {
		return err
	}

	if err := enc.EncodeToken(graphStart.End()); err != nil {
		return err
	}
	if err := enc.EncodeToken(root.End()); err != nil {
		return err
	}
	return enc.Flush()
}

// nodeRef is one interned (NodeID, name) pair captured by [walkNodeRefs].
type nodeRef struct {
	name string
	id   graph.NodeID
}

// walkNodeRefs returns every interned (NodeID, name) pair of a, in Walk order.
//
// The callback only appends: the per-node reads the exporter makes by name —
// NodeProperties and NodeLabels, both a Mapper Lookup on the key's own shard,
// which is the shard being walked — and the XML encoding, which writes to the
// caller's io.Writer, all run after Walk has released its last shard lock
// (rmp #2897). A nested Lookup inside the callback deadlocks against a writer
// queued on that shard's write lock, and a blocking io.Writer would otherwise
// hold the shard's read lock, and so every writer to it, for as long as it
// blocks.
//
// The pairs are collected into bp, replacing what it held; bp comes from
// [getNodeRefs] and goes back with [putNodeRefs] once the caller has finished
// with every walk it serves.
func walkNodeRefs(a *adjlist.AdjList[string, int64], bp *[]nodeRef) {
	m := a.Mapper()
	clear(*bp)
	if n := m.Len(); cap(*bp) < n {
		*bp = make([]nodeRef, 0, n)
	}
	refs := (*bp)[:0]
	m.Walk(func(id graph.NodeID, name string) bool {
		refs = append(refs, nodeRef{id: id, name: name})
		return true
	})
	*bp = refs
}

// nodeRefPoolMaxCap bounds the capacity, in pairs, of a buffer [putNodeRefs]
// returns to the pool: 1<<20 pairs is 24 MiB. A larger export's buffer is left
// to the GC, so one very large export does not stay pinned.
const nodeRefPoolMaxCap = 1 << 20

// nodeRefPool recycles [walkNodeRefs] buffers. It holds *[]nodeRef so a Put
// does not allocate.
var nodeRefPool = sync.Pool{New: func() any {
	metrics.IncCounter("graph.pool.node_ref.new", 1)
	return new([]nodeRef)
}}

// getNodeRefs returns a pooled pair buffer for [walkNodeRefs].
func getNodeRefs() *[]nodeRef {
	metrics.IncCounter("graph.pool.node_ref.get", 1)
	bp, _ := nodeRefPool.Get().(*[]nodeRef)
	if bp == nil {
		metrics.IncCounter("graph.pool.node_ref.new", 1)
		bp = new([]nodeRef)
	}
	return bp
}

// putNodeRefs returns bp to the pool unless it outgrew [nodeRefPoolMaxCap].
// The used prefix is cleared first so a pooled buffer holds no name strings.
func putNodeRefs(bp *[]nodeRef) {
	if cap(*bp) > nodeRefPoolMaxCap {
		return
	}
	clear(*bp)
	*bp = (*bp)[:0]
	metrics.IncCounter("graph.pool.node_ref.put", 1)
	nodeRefPool.Put(bp)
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
// property key (which graphMLKeyID always prefixes with "p_").
const labelsKeyID = "labels"

// graphMLKeyID returns the <key id="..."> for property (name, kind). We prefix
// with "p_" to avoid collision with the reserved "w" edge-weight key. A name
// observed with a single kind keeps the legacy "p_<name>" id so homogeneous
// exports are byte-identical; a name observed with multiple kinds gets a
// per-kind id "p_<name>_<attrType>" so each value round-trips with its own
// type (#1791). attr.type values are drawn from a fixed underscore-free
// vocabulary, so distinct (name, kind) pairs always yield distinct ids.
func graphMLKeyID(name string, kind lpg.PropertyKind, multiKind bool) string {
	if multiKind {
		return "p_" + name + "_" + graphMLAttrType(kind)
	}
	return "p_" + name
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
// commit a half-built graph. The typed error is returned unchanged; only
// the graph value is discarded.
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
	if maxBytes > 0 {
		r = newLimitReader(r, maxBytes)
	}
	dec := xml.NewDecoder(r)

	var (
		g         *lpg.Graph[string, int64]
		keyIndex  map[string]keyDecl
		weightKey string
		added     int
	)
	err := streamGraphMLFirstGraph(ctx, dec,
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
			g = lpg.New[string, int64](adjlist.Config{})
			return nil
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
					if err := json.Unmarshal([]byte(d.Value), &labels); err != nil {
						return fmt.Errorf("graphml: node %q labels: %w", n.ID, err)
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
				// Skip the edge-weight key if it appears on a node.
				if d.Key == weightKey {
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
			if err := g.AdjList().AddEdge(e.Source, e.Target, w); err != nil {
				return fmt.Errorf("graphml: AddEdge(%q, %q): %w", e.Source, e.Target, err)
			}
			added++
			return nil
		},
	)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.ReadWithPropsCtx.errors", 1)
		return nil, added, err
	}
	// No <graph> element: an empty directed graph (matches the prior
	// len(doc.Graphs) == 0 behaviour).
	if g == nil {
		return lpg.New[string, int64](adjlist.Config{}), 0, nil
	}
	return g, added, nil
}
