package graphml

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/jsontext"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Store-backed entry points (sprint 382 task 3459, D16a): a paged store is
// exported from one read snapshot through store/kernel cursors, and a GraphML
// document is imported into an open store in one transaction or into a
// new store through the bulk builder. The adjlist and lpg entry points are
// unchanged.

var (
	// ErrUnkeyedNode reports a node without a user key at the export's
	// snapshot; GraphML cannot name it, so the store writers fail closed.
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

// graphMLHeader is the XML declaration every writer emits first.
const graphMLHeader = `<?xml version="1.0" encoding="UTF-8"?>` + "\n"

// WriteStore streams a GraphML document of the node keys, relationships and weights of the
// paged store g to w, in the
// element encoding of [Write]: the weight <key>, then one <node> per node,
// then one <edge> with its weight <data> per relationship.
//
// It is for graphs that hold nothing else. When g has a label, a property or a
// relationship type, it writes nothing and fails with [ErrLossy], which names them;
// [WriteStoreWithProps] carries them.
//
// The document is read at one snapshot, pinned for the whole export, so it is
// a transactionally consistent image of the store whatever writers run
// concurrently. <node> elements come in node-id order; <edge> elements in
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
func WriteStore(w io.Writer, g *paged.Graph[string, int64]) error {
	err := WriteStoreCtx(context.Background(), w, g)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.WriteStore.errors", 1)
	}
	return err
}

// WriteStoreCtx is the context-aware variant of [WriteStore]. ctx is checked
// every 4096 records read.
func WriteStoreCtx(ctx context.Context, w io.Writer, g *paged.Graph[string, int64]) error {
	defer metrics.Time("graph.io.graphml.WriteStore").Stop()
	err := writeStore(ctx, w, g, false)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.WriteStoreCtx.errors", 1)
	}
	return err
}

// WriteStoreWithProps streams a GraphML document of the paged store g to w,
// in the element encoding of [WriteWithProps]: the weight <key>, the labels
// <key> when some node is labelled, the relationship-type <key> when some relationship has
// one, one <key> per (property name, kind)
// observed on nodes and one per pair observed on relationships, then one <node> per node
// with its property and label <data>,
// then the <edge> elements with their weight, type and property <data>. See
// [WriteWithProps] for what the format does not hold.
//
// It reads the store at one snapshot twice — first to collect
// the property kinds the <key> declarations need, then to emit
// — so its memory is the set of distinct (property name, kind) pairs, not
// the graph. Ordering, consistency and the [ErrUnkeyedNode] rule are those of
// [WriteStore].
//
// Concurrency: WriteStoreWithProps is safe to call concurrently with any
// reader or writer of g.
func WriteStoreWithProps(w io.Writer, g *paged.Graph[string, int64]) error {
	err := WriteStoreWithPropsCtx(context.Background(), w, g)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.WriteStoreWithProps.errors", 1)
	}
	return err
}

// WriteStoreWithPropsCtx is the context-aware variant of
// [WriteStoreWithProps]. ctx is checked every 4096 records read.
func WriteStoreWithPropsCtx(ctx context.Context, w io.Writer, g *paged.Graph[string, int64]) error {
	defer metrics.Time("graph.io.graphml.WriteStoreWithProps").Stop()
	err := writeStore(ctx, w, g, true)
	if err != nil {
		metrics.IncCounter("graph.io.graphml.WriteStoreWithPropsCtx.errors", 1)
	}
	return err
}

// keyElem is the shape of a <key> declaration.
type keyElem struct {
	XMLName  xml.Name `xml:"key"`
	ID       string   `xml:"id,attr"`
	For      string   `xml:"for,attr"`
	AttrName string   `xml:"attr.name,attr"`
	AttrType string   `xml:"attr.type,attr"`
}

func encodeKeyElem(enc *xml.Encoder, k *keyElem) error {
	return enc.EncodeElement(k, xml.StartElement{Name: xml.Name{Local: "key"}})
}

// storeSchema is what the first scan of [WriteStoreWithProps] collects.
type storeSchema struct {
	nodes, rels propSchema
	anyLabels   bool
	anyTypes    bool
}

// propSchema is the <key> declarations of the properties of nodes, or of relationships.
type propSchema struct {
	keyKinds map[string]map[lpg.PropertyKind]struct{}
	names    []string
	ids      map[keyRef]string // the <key> id of every (name, kind) pair
}

// see notes the names and kinds of props.
func (s *propSchema) see(props []storeio.Prop) {
	for _, p := range props {
		set, ok := s.keyKinds[p.Key]
		if !ok {
			if s.keyKinds == nil {
				s.keyKinds = make(map[string]map[lpg.PropertyKind]struct{})
			}
			set = make(map[lpg.PropertyKind]struct{})
			s.keyKinds[p.Key] = set
		}
		set[p.Value.Kind()] = struct{}{}
	}
}

// assign gives every pair its id, which begins with prefix, and charges it to budget.
func (s *propSchema) assign(prefix, forElem string, budget *keyBudget) error {
	s.names = sortedNames(s.keyKinds)
	s.ids = assignKeyIDs(prefix, s.names, s.keyKinds)
	for ref, id := range s.ids {
		if err := budget.add(id, forElem, ref.name, graphMLAttrType(ref.kind)); err != nil {
			return err
		}
	}
	return nil
}

// scanStoreSchema is the first pass of an export with properties. It reads no key and no weight,
// but it finds a node without a key, so the export fails before its first byte.
func scanStoreSchema(ctx context.Context, src *storeio.Source) (*storeSchema, error) {
	sc := &storeSchema{}
	var (
		props  []storeio.Prop
		labels []string
		err    error
	)
	nodes := src.NodesWithoutKeys(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		if props, err = nodes.Props(ctx, props); err != nil {
			return nil, err
		}
		sc.nodes.see(props)
		if !sc.anyLabels {
			if labels, err = nodes.Labels(ctx, labels); err != nil {
				return nil, err
			}
			sc.anyLabels = len(labels) > 0
		}
		err = src.OutRelTypes(ctx, nodes.ID(), func(r *storeio.Rel) error {
			sc.anyTypes = sc.anyTypes || r.Type != ""
			var err error
			if props, err = r.Props(ctx, props); err == nil {
				sc.rels.see(props)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	if err := nodes.Err(); err != nil {
		return nil, err
	}
	var budget keyBudget
	// The reserved keys count too.
	if err := errors.Join(budget.add("w", "edge", "weight", "long"), budget.add(labelsKeyID, "node", "labels", "string"),
		budget.add(relTypeKeyID, "edge", relTypeKeyID, "string")); err != nil {
		return nil, err
	}
	return sc, errors.Join(sc.nodes.assign("p_", "node", &budget), sc.rels.assign("e_", "edge", &budget))
}

func writeStore(ctx context.Context, w io.Writer, g *paged.Graph[string, int64], withProps bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	src, err := storeio.Open(ctx, g)
	if err != nil {
		return err
	}
	defer src.Close()
	var schema *storeSchema
	if withProps {
		if schema, err = scanStoreSchema(ctx, src); err != nil {
			return err
		}
	} else if err := src.CheckLoss(ctx, true); err != nil {
		return fmt.Errorf("graphml: %w (WriteStoreWithProps carries them)", err)
	}
	if _, err := io.WriteString(w, graphMLHeader); err != nil {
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
	if err := encodeKeyElem(enc, &keyElem{ID: "w", For: "edge", AttrName: "weight", AttrType: "long"}); err != nil {
		return err
	}
	if schema != nil {
		if err := encodeSchemaKeys(enc, schema); err != nil {
			return err
		}
	}
	graphStart := xml.StartElement{
		Name: xml.Name{Local: "graph"},
		Attr: []xml.Attr{
			{Name: xml.Name{Local: "id"}, Value: "G"},
			{Name: xml.Name{Local: "edgedefault"}, Value: "directed"},
		},
	}
	if err := enc.EncodeToken(graphStart); err != nil {
		return err
	}
	if err := encodeStoreNodes(ctx, enc, src, schema); err != nil {
		return err
	}
	if err := encodeStoreEdges(ctx, enc, src, schema); err != nil {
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

// encodeSchemaKeys emits the labels <key>, the relationship-type <key> and the property
// <key>s.
func encodeSchemaKeys(enc *xml.Encoder, schema *storeSchema) error {
	if schema.anyLabels {
		if err := encodeKeyElem(enc, &keyElem{ID: labelsKeyID, For: "node", AttrName: "labels", AttrType: "string"}); err != nil {
			return err
		}
	}
	if schema.anyTypes {
		if err := encodeKeyElem(enc, &keyElem{ID: relTypeKeyID, For: "edge", AttrName: relTypeKeyID, AttrType: "string"}); err != nil {
			return err
		}
	}
	for _, s := range []struct {
		forElem string
		props   *propSchema
	}{{"node", &schema.nodes}, {"edge", &schema.rels}} {
		for _, kn := range s.props.names {
			if err := validateXMLText(kn); err != nil {
				return fmt.Errorf("graphml: property key %q: %w", kn, err)
			}
			for _, kind := range sortedKinds(s.props.keyKinds[kn]) {
				if err := encodeKeyElem(enc, &keyElem{ID: s.props.ids[keyRef{kn, kind}], For: s.forElem, AttrName: kn, AttrType: graphMLAttrType(kind)}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// encodeProps emits one <data> for each of props; what names their owner in an error.
func (s *propSchema) encodeProps(enc *xml.Encoder, props []storeio.Prop, what func() string) error {
	for _, p := range props {
		text, err := serialisePropertyValue(p.Value)
		if err == nil {
			err = validateXMLText(text)
		}
		if err == nil {
			err = checkText("the value", "", text)
		}
		if err != nil {
			return fmt.Errorf("graphml: property %s of %s: %w", storeio.Brief(p.Key), what(), err)
		}
		if err := encodeDataElem(enc, s.ids[keyRef{p.Key, p.Value.Kind()}], text); err != nil {
			return err
		}
	}
	return nil
}

// encodeStoreNodes emits one <node> per node; with a schema, its property
// <data> in ascending key order and its labels <data>, as [WriteWithPropsCtx]
// does.
func encodeStoreNodes(ctx context.Context, enc *xml.Encoder, src *storeio.Source, schema *storeSchema) error {
	var (
		props  []storeio.Prop
		labels []string
		err    error
	)
	nodes := src.Nodes(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		name := nodes.Key()
		if schema == nil {
			if err := encodeNode(enc, name); err != nil {
				return err
			}
			continue
		}
		if err := validateXMLText(name); err != nil {
			return fmt.Errorf("graphml: node id %q: %w", name, err)
		}
		if err := checkText("node key", name, name); err != nil {
			return err
		}
		nodeStart := xml.StartElement{Name: xml.Name{Local: "node"},
			Attr: []xml.Attr{{Name: xml.Name{Local: "id"}, Value: name}}}
		if err := enc.EncodeToken(nodeStart); err != nil {
			return err
		}
		if props, err = nodes.Props(ctx, props); err != nil {
			return err
		}
		if err := schema.nodes.encodeProps(enc, props, func() string { return "node " + storeio.Brief(name) }); err != nil {
			return err
		}
		if labels, err = nodes.Labels(ctx, labels); err != nil {
			return err
		}
		if len(labels) > 0 {
			lj, mErr := json.Marshal(labels)
			if mErr != nil {
				return fmt.Errorf("graphml: node %q labels: %w", name, mErr)
			}
			if err := validateXMLText(string(lj)); err != nil {
				return fmt.Errorf("graphml: node %q labels: %w", name, err)
			}
			if err := checkText("label list of node", name, string(lj)); err != nil {
				return err
			}
			if err := encodeDataElem(enc, labelsKeyID, string(lj)); err != nil {
				return err
			}
		}
		if err := enc.EncodeToken(nodeStart.End()); err != nil {
			return err
		}
	}
	return nodes.Err()
}

// encodeStoreEdges emits one <edge> per relationship; with a schema, also its type and its
// properties, after the weight.
func encodeStoreEdges(ctx context.Context, enc *xml.Encoder, src *storeio.Source, schema *storeSchema) error {
	var props []storeio.Prop
	nodes := src.Nodes(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		from := nodes.Key()
		err := src.OutRels(ctx, nodes.ID(), func(r *storeio.Rel) error {
			if schema != nil {
				var err error
				if props, err = r.Props(ctx, props); err != nil {
					return err
				}
			}
			if r.Type == "" && len(props) == 0 {
				return encodeEdge(enc, from, r.Dst, r.Weight)
			}
			return encodeFullEdge(enc, from, r, props, &schema.rels)
		})
		if err != nil {
			return err
		}
	}
	return nodes.Err()
}

// encodeFullEdge emits an <edge> with a type or properties.
func encodeFullEdge(enc *xml.Encoder, from string, r *storeio.Rel, props []storeio.Prop, schema *propSchema) error {
	if err := checkText("pair of keys of an edge from", from, from, r.Dst); err != nil {
		return err
	}
	what := func() string { return "the edge from " + storeio.Brief(from) + " to " + storeio.Brief(r.Dst) }
	start := xml.StartElement{Name: xml.Name{Local: "edge"},
		Attr: []xml.Attr{{Name: xml.Name{Local: "source"}, Value: from}, {Name: xml.Name{Local: "target"}, Value: r.Dst}}}
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if err := encodeDataElem(enc, "w", strconv.FormatInt(r.Weight, 10)); err != nil {
		return err
	}
	if r.Type != "" {
		if err := validateXMLText(r.Type); err != nil {
			return fmt.Errorf("graphml: type of %s: %w", what(), err)
		}
		if err := encodeDataElem(enc, relTypeKeyID, r.Type); err != nil {
			return err
		}
	}
	if err := schema.encodeProps(enc, props, what); err != nil {
		return err
	}
	return enc.EncodeToken(start.End())
}

// ImportStore parses a GraphML document from r — the streaming decoder and
// every guard of [ReadWithPropsCappedCtx]: the maxBytes cap (zero or less
// disables it), the [MaxElementBytes] cap, the <key> and <data> caps and the ctx check every 4096
// edges — and imports it into the open paged store g: each <node> with its
// labels and typed properties, each <edge> as one relationship with its weight, its type,
// or none when it names none, and its typed properties, creating missing endpoints.
//
// A node of the input whose key the store has is merged with it: the labels are added, and
// a property replaces the one of its name. A key that Cypher generated (`__cx_...`) is not
// merged, because it names another node in every graph: the import fails with
// [ErrGeneratedKey]. Import such a file into an empty store.
//
// The import runs in one write transaction and is atomic: on success every
// element is committed at once; on any error — a reader guard, a write
// conflict with a concurrent writer (*mvcc.Conflict; the input is not
// replayed, so the import fails instead of waiting), or the store's undo
// limits being reached (an error wrapping undo.ErrTxUndoLimit for the
// per-transaction bound, paged.Options.MaxTxUndoBytes, or undo.ErrUndoSpace
// for the live undo space; the transaction's size is bounded by disk, not
// RAM) — nothing is committed and
// the returned count is 0. RAM is independent of the input's size. It
// returns the number of edges imported.
//
// Concurrency: ImportStore is safe to call concurrently with any reader or
// writer of g; the import is serialisable against them.
func ImportStore(ctx context.Context, r io.Reader, g *paged.Graph[string, int64], maxBytes int64) (int, error) {
	defer metrics.Time("graph.io.graphml.ImportStore").Stop()
	im, err := storeio.NewImporter(g)
	if err != nil {
		return 0, err
	}
	edges, err := readDocument(ctx, r, maxBytes, im)
	if err == nil {
		err = im.Commit(ctx)
	} else {
		err = errors.Join(err, im.Rollback(ctx))
	}
	if err != nil {
		metrics.IncCounter("graph.io.graphml.ImportStore.errors", 1)
		return 0, err
	}
	return edges, nil
}

// BuildStore parses a GraphML document from r — the decoder and every guard
// of [ReadWithPropsCappedCtx] — and writes it as a new paged store at dir
// through the bulk builder (store/bulk.Build). dir must be absent or an empty
// directory whose parent exists. The store is published atomically: on any
// error nothing remains at dir. It returns the number of edges read.
//
// Node keys are encoded with txn.NewStringCodec and weights with
// txn.NewInt64WeightCodec; open the store with those codecs. Nodes with their
// labels and properties are held in RAM until the build, bounded by maxBytes;
// the edges are spooled to a temporary file (mode 0600) in dir's parent.
//
// Concurrency: BuildStore is safe to call concurrently with other calls that
// use a different dir.
func BuildStore(ctx context.Context, r io.Reader, dir string, maxBytes int64) (int, error) {
	defer metrics.Time("graph.io.graphml.BuildStore").Stop()
	b, err := storeio.NewBuilder(dir)
	if err != nil {
		return 0, err
	}
	edges, err := readDocument(ctx, r, maxBytes, b)
	if err == nil {
		_, err = b.Finish(ctx)
	}
	err = errors.Join(err, b.Close())
	if err != nil {
		metrics.IncCounter("graph.io.graphml.BuildStore.errors", 1)
	}
	return edges, err
}

// readDocument reads the document into sink, with every guard of
// [ReadWithPropsCappedCtx], and returns the number of edges.
func readDocument(ctx context.Context, r io.Reader, maxBytes int64, sink storeio.Sink) (int, error) {
	var (
		keyIndex  map[string]keyDecl
		weightKey string
		added     int
	)
	err := streamGraphMLFirstGraph(ctx, r, maxBytes, &handler{
		// Keys precede <graph> per the GraphML spec and this package's writer, so the
		// index is complete before any node or edge.
		onGraph: func(keys []keyDecl) error {
			keyIndex = make(map[string]keyDecl, len(keys))
			for _, k := range keys {
				keyIndex[k.ID] = k
			}
			weightKey = findWeightKey(keys)
			return nil
		},
		onNode: func(id string) error {
			if err := sink.AddNode(ctx, id); err != nil {
				return fmt.Errorf("graphml: AddNode(%s): %w", storeio.Brief(id), err)
			}
			return nil
		},
		onData: func(node string, d *dataElement) error {
			// The reserved key of the node labels (#1793), a JSON array. It is looked at
			// first, so it works also without its <key> declaration.
			if d.Key == labelsKeyID {
				err := jsontext.EachString([]byte(d.Value), func(lbl string) error {
					if err := sink.AddLabel(ctx, node, lbl); err != nil {
						return fmt.Errorf("SetNodeLabel(%s): %w", storeio.Brief(lbl), err)
					}
					return nil
				})
				if err != nil {
					return fmt.Errorf("graphml: node %s labels: %w", storeio.Brief(node), surrogateErr(err))
				}
				return nil
			}
			// The edge-weight key is a property of the node only when it is declared for
			// nodes too.
			decl, ok := keyIndex[d.Key]
			if !ok || (d.Key == weightKey && decl.For == "edge") {
				return nil
			}
			pv, err := deserialisePropertyValue(decl.AttrType, d.Value)
			if err != nil {
				return fmt.Errorf("graphml: node %s key %s: %w", storeio.Brief(node), storeio.Brief(decl.AttrName), err)
			}
			if err := sink.SetProperty(ctx, node, decl.AttrName, pv); err != nil {
				return fmt.Errorf("graphml: SetNodeProperty(%s, %s): %w", storeio.Brief(node), storeio.Brief(decl.AttrName), err)
			}
			return nil
		},
		onEdge: func(src, dst, relType string, weight int64) error {
			if err := sink.AddEdge(ctx, src, dst, relType, weight); err != nil {
				return fmt.Errorf("graphml: AddEdge(%s, %s): %w", storeio.Brief(src), storeio.Brief(dst), err)
			}
			added++
			return nil
		},
		onEdgeData: func(d *dataElement) error {
			decl, ok := keyIndex[d.Key]
			if !ok {
				return nil
			}
			pv, err := deserialisePropertyValue(decl.AttrType, d.Value)
			if err != nil {
				return fmt.Errorf("graphml: edge %d key %s: %w", added, storeio.Brief(decl.AttrName), err)
			}
			if err := sink.SetEdgeProperty(ctx, decl.AttrName, pv); err != nil {
				return fmt.Errorf("graphml: edge %d SetEdgeProperty(%s): %w", added, storeio.Brief(decl.AttrName), err)
			}
			return nil
		},
	})
	return added, err
}
