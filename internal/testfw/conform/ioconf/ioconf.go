// Package ioconf is the writer → reader identity suite of the graph/io
// interchange formats, the Go form of the Apache Lucene test framework's base
// test cases: each format package (graph/io/csv, graph/io/graphml,
// graph/io/jsonl) proves its writers and readers are inverse by calling [Run]
// from its own conform_test.go.
//
// # Responsibility and boundaries
//
// Run draws random graphs — adversarial keys (delimiters, quotes, newlines,
// carriage returns, the comment character, XML special characters, Unicode,
// the empty key, invalid UTF-8), labels, every property kind
// (internal/testfw/randgen), self-loops, parallel edges and the full int64
// weight range — and checks, as canonical forms:
//
//   - edges: Format.WriteEdges then Format.ReadEdges over an adjacency list
//     gives the same nodes (those with an edge when the format carries no
//     isolated node) and the same edge multiset;
//   - props (Format.WriteProps set): WriteProps then ReadProps over an
//     lpg graph gives the same keys, labels and property values (kind and
//     value; floats bit for bit, NaN as one class; times by instant), and the same
//     relationships with their types, weights and properties, parallel ones and loops
//     each for itself. The graph read back is compared through the engine ([CanonStore]),
//     not through another export;
//   - store (Format.WriteStore set): a storetest store loaded with the
//     graph exports it identically (the generated graph is the model, F21);
//     ImportStore of that export into a second store and BuildStore into a
//     new directory both hold it, read through the engine, and export it identically
//     again;
//   - known-defects/<name> (Format.Defects): a defect the format is known to
//     have is reproduced in a row gated by testfw.AwaitsFix, while the other
//     rows draw no string or value it alters;
//   - rejected-strings (Format.StringOK set): a string the format declares it
//     cannot carry, as a key through the edge writer and the store writer
//     and, with a property writer, as a label or a relationship type (when valid UTF-8,
//     which the store requires of a name) and a string value of a node and of a
//     relationship, makes the
//     writer fail with Format.InvalidErr, or, when the writer accepts it,
//     round-trips exactly;
//   - rejected-values (Format.ValueOK set): a property value the format
//     declares it cannot carry makes the property writer and the store
//     writer fail with Format.InvalidValueErr, or round-trips exactly. A
//     temporal outside the openCypher year range, which the store refuses
//     with value.ErrInvalidTemporal since rmp #3767, is built directly: the
//     store API must refuse it, and a store that holds it from before that
//     boundary (loaded under temporalbound.KeepStored, as a migration copies
//     one) must still make the store writer refuse it or round-trip it.
//
// A string accepted by Format.StringOK and a value accepted by Format.ValueOK
// must round-trip exactly; a format never alters one silently.
//
// ioconf does not know any wire format: the caller's Format adapts its
// package's functions.
//
// # Concurrency contract
//
// Run must be called on the test goroutine; its rows run serially as
// subtests.
package ioconf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalbound"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Store is the store type of the interchange formats.
type Store = paged.Graph[string, int64]

// Format adapts one interchange format's functions to the suite.
type Format struct {
	// Name names the format in failure messages.
	Name string
	// WriteEdges and ReadEdges are the adjacency-list writer and reader.
	// Required.
	WriteEdges func(ctx context.Context, w io.Writer, a *adjlist.AdjList[string, int64]) error
	ReadEdges  func(ctx context.Context, r io.Reader) (*adjlist.AdjList[string, int64], error)
	// WriteProps and ReadProps are the property-aware writer and reader;
	// nil for a format that carries no property or label.
	WriteProps func(ctx context.Context, w io.Writer, g *lpg.Graph[string, int64]) error
	ReadProps  func(ctx context.Context, r io.Reader) (*lpg.Graph[string, int64], error)
	// WriteStore, ImportStore and BuildStore are the store paths; nil
	// WriteStore skips the store row.
	WriteStore  func(ctx context.Context, w io.Writer, g *Store) error
	ImportStore func(ctx context.Context, r io.Reader, g *Store) error
	BuildStore  func(ctx context.Context, r io.Reader, dir string) error
	// Isolated reports that the edge writer carries nodes without edges.
	Isolated bool
	// StringOK, when set, reports whether the format can carry s as a key,
	// label or string value; the random graphs draw only such strings, and
	// the rejected-strings row checks the others. nil accepts every string.
	StringOK func(s string) bool
	// InvalidErr is the error, matched with errors.Is, a writer returns for a
	// string StringOK rejects.
	InvalidErr error
	// ValueOK, when set, reports whether the format can carry the property
	// value v (never a list: lists are checked element by element); the
	// random graphs draw only such values, and the rejected-values row checks
	// the others. nil accepts every value. It needs WriteProps.
	ValueOK func(v value.PropertyValue) bool
	// InvalidValueErr is the error, matched with errors.Is, a writer returns
	// for a value ValueOK rejects.
	InvalidValueErr error
	// Defects are the format's known round-trip defects: the random graphs
	// avoid the strings and values they name, and each gets a
	// known-defects/<Name> row, gated by testfw.AwaitsFix, that reproduces it.
	Defects []Defect
}

// Defect is a known round-trip defect of a format, tracked by a task.
type Defect struct {
	// Name names the defect's row.
	Name string
	// Awaits is the testfw.AwaitsFix reference of the tracking task.
	Awaits string
	// String, when set, reports a key, label or string value the defect
	// alters.
	String func(s string) bool
	// Value, when set, reports a property value (never a list: lists are
	// searched element by element) the defect alters.
	Value func(v value.PropertyValue) bool
}

// filter is what a graph generator draws: strings accepted by ok and hit by
// no defect, values accepted by valueOK and hit by no defect.
type filter struct {
	ok      func(string) bool
	valueOK func(value.PropertyValue) bool
	defects []Defect
}

func (f filter) str(s string) bool {
	if f.ok != nil && !f.ok(s) {
		return false
	}
	for _, d := range f.defects {
		if d.String != nil && d.String(s) {
			return false
		}
	}
	return true
}

func (f filter) val(v value.PropertyValue) bool {
	if l, ok := v.List(); ok {
		for _, e := range l {
			if !f.val(e) {
				return false
			}
		}
		return true
	}
	if s, ok := v.String(); ok && !f.str(s) {
		return false
	}
	if f.valueOK != nil && !f.valueOK(v) {
		return false
	}
	for _, d := range f.defects {
		if d.Value != nil && d.Value(v) {
			return false
		}
	}
	return true
}

// hits reports whether data holds a string or value defect d names.
func (d Defect) hits(data *Data) bool {
	one := filter{defects: []Defect{d}}
	for _, n := range data.Nodes {
		if !one.str(n.Key) {
			return true
		}
		for _, l := range n.Labels {
			if !one.str(l) {
				return true
			}
		}
		for k, v := range n.Props {
			if !one.str(k) || !one.val(v) {
				return true
			}
		}
	}
	for _, e := range data.Edges {
		if !one.str(e.Type) {
			return true
		}
		for k, v := range e.Props {
			if !one.str(k) || !one.val(v) {
				return true
			}
		}
	}
	return false
}

// Sizes of the random graphs (scaled by testfw.AtLeast): the smallest that
// still mix isolated nodes, self-loops, parallel edges and every key class.
const (
	baseNodes = 10
	baseEdges = 16
	maxBytes  = 48
	timeout   = 2 * time.Minute
)

// Run runs the identity suite against f, one subtest per row (the package
// documentation lists them). Run must be called on the test goroutine.
func Run(t *testing.T, f *Format) {
	t.Helper()
	t.Run("edges", func(t *testing.T) {
		env := testfw.Begin(t)
		d := newData(env.Rand(), f.filter(), false)
		var b bytes.Buffer
		if err := f.WriteEdges(ctx(t), &b, d.AdjList()); err != nil {
			t.Fatalf("ioconf %s: WriteEdges: %v", f.Name, err)
		}
		a, err := f.ReadEdges(ctx(t), bytes.NewReader(b.Bytes()))
		if err != nil {
			t.Fatalf("ioconf %s: ReadEdges of the writer's output: %v\n%s", f.Name, err, clip(b.Bytes()))
		}
		Compare(t, f.Name+" edges", CanonAdjList(a), d.Canon(f.Isolated, false), b.Bytes())
	})
	if f.WriteProps != nil {
		t.Run("props", func(t *testing.T) {
			env := testfw.Begin(t)
			d := newData(env.Rand(), f.filter(), true)
			g := d.LPG(t)
			var b bytes.Buffer
			if err := f.WriteProps(ctx(t), &b, g); err != nil {
				t.Fatalf("ioconf %s: WriteProps: %v", f.Name, err)
			}
			back, err := f.ReadProps(ctx(t), bytes.NewReader(b.Bytes()))
			if err != nil {
				t.Fatalf("ioconf %s: ReadProps of the writer's output: %v\n%s", f.Name, err, clip(b.Bytes()))
			}
			defer closeLPG(t, back)
			Compare(t, f.Name+" props", CanonLPG(t, back), d.Canon(true, true), b.Bytes())
		})
	}
	if f.WriteStore != nil {
		t.Run("store", func(t *testing.T) {
			env := testfw.Begin(t)
			runStore(t, env, f)
		})
	}
	for _, d := range f.Defects {
		t.Run("known-defects/"+d.Name, func(t *testing.T) {
			env := testfw.Begin(t)
			testfw.AwaitsFix(t, d.Awaits)
			runDefect(t, env, f, d)
		})
	}
	if f.StringOK != nil {
		t.Run("rejected-strings", func(t *testing.T) {
			env := testfw.Begin(t)
			runRejected(t, env, f)
		})
	}
	if f.ValueOK != nil {
		t.Run("rejected-values", func(t *testing.T) {
			env := testfw.Begin(t)
			runRejectedValues(t, env, f)
		})
	}
}

// filter returns the generator filter of f.
func (f *Format) filter() filter {
	return filter{ok: f.StringOK, valueOK: f.ValueOK, defects: f.Defects}
}

// runDefect reproduces defect d: a random graph holding at least one string
// or value d names must round-trip exactly through the edge writer and, when
// the format has one, the property writer.
func runDefect(t *testing.T, env *testfw.Env, f *Format, d Defect) {
	r := env.Rand()
	others := filter{ok: f.StringOK, valueOK: f.ValueOK}
	for _, o := range f.Defects {
		if o.Name != d.Name {
			others.defects = append(others.defects, o)
		}
	}
	props := f.WriteProps != nil
	var data *Data
	for range 64 {
		if data = newData(r, others, props); d.hits(data) {
			break
		}
	}
	if !d.hits(data) {
		t.Fatalf("ioconf %s: 64 random graphs never hold a string or value of defect %q", f.Name, d.Name)
	}
	var b bytes.Buffer
	if err := f.WriteEdges(ctx(t), &b, data.AdjList()); err != nil {
		t.Fatalf("ioconf %s: WriteEdges: %v", f.Name, err)
	}
	a, err := f.ReadEdges(ctx(t), bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatalf("ioconf %s: ReadEdges of the writer's output: %v\n%s", f.Name, err, clip(b.Bytes()))
	}
	Compare(t, f.Name+" edges", CanonAdjList(a), data.Canon(f.Isolated, false), b.Bytes())
	if !props {
		return
	}
	b.Reset()
	g := data.LPG(t)
	if err := f.WriteProps(ctx(t), &b, g); err != nil {
		t.Fatalf("ioconf %s: WriteProps: %v", f.Name, err)
	}
	back, err := f.ReadProps(ctx(t), bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatalf("ioconf %s: ReadProps of the writer's output: %v\n%s", f.Name, err, clip(b.Bytes()))
	}
	defer closeLPG(t, back)
	Compare(t, f.Name+" props", CanonLPG(t, back), data.Canon(true, true), b.Bytes())
}

// ctx returns the row's bounded context.
func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(t.Context(), timeout)
	t.Cleanup(cancel)
	return c
}

// clip bounds a payload for a failure message.
func clip(b []byte) string {
	const n = 2048
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}

// Node is one node of a generated graph.
type Node struct {
	Key    string
	Labels []string
	Props  map[string]value.PropertyValue
}

// Edge is one edge of a generated graph, between node keys.
type Edge struct {
	Src, Dst string
	W        int64
	Type     string // empty for none
	Props    map[string]value.PropertyValue
}

// Data is a generated graph: the model every row compares with.
type Data struct {
	Nodes []Node
	Edges []Edge
}

// adversarialKeys are the key classes every graph draws from first.
var adversarialKeys = []string{
	"", ",", "a,b", "\"", "q\"uote", "line\nbreak", "cr\rlf\r\n", "#comment", " lead", "trail ",
	"<tag>", "a&b", "'apos'", "]]>", "tab\tsep", "ünï©ødé", "日本語", "🙂", "\x00nul", "\xff\xfe",
	"weight", "id", "{\"type\":\"node\"}",
}

// newData draws a random graph of the strings and values flt accepts; with
// props, nodes carry labels and properties of every kind, and edges types and properties.
func newData(r *rand.Rand, flt filter, props bool) *Data {
	accept := flt.str
	d := &Data{}
	seen := map[string]bool{}
	n := testfw.AtLeast(r, baseNodes)
	for _, k := range adversarialKeys {
		if len(d.Nodes) >= n/2 {
			break
		}
		if r.IntN(2) == 0 && accept(k) && !seen[k] {
			seen[k] = true
			d.Nodes = append(d.Nodes, Node{Key: k})
		}
	}
	kinds := []randgen.StringKind{randgen.ASCII, randgen.UTF8, randgen.InvalidUTF8, randgen.RealisticBlock}
	for len(d.Nodes) < n {
		k := randgen.String(r, testfw.Pick(r, kinds), maxBytes)
		if accept(k) && !seen[k] {
			seen[k] = true
			d.Nodes = append(d.Nodes, Node{Key: k})
		}
	}
	var types, relKeys []string
	drawProps := func(keys []string) map[string]value.PropertyValue {
		ps := map[string]value.PropertyValue{}
		for _, k := range keys {
			if r.IntN(2) == 0 {
				continue
			}
			for {
				v := randgen.PropertyValue(r, nil, maxBytes)
				if flt.val(v) {
					ps[k] = v
					break
				}
			}
		}
		return ps
	}
	if props {
		labels := tokens(r, 3, accept)
		keys := tokens(r, 4, accept)
		types = append(tokens(r, 2, accept), "")
		// Names of node properties too, and those the formats use themselves.
		relKeys = slices.Compact(slices.Sorted(slices.Values(append(tokens(r, 2, accept), keys[0], "weight", "reltype"))))
		for i := range d.Nodes {
			nd := &d.Nodes[i]
			for _, l := range labels {
				if r.IntN(3) == 0 {
					nd.Labels = append(nd.Labels, l)
				}
			}
			nd.Props = drawProps(keys)
		}
	}
	m := testfw.AtLeast(r, baseEdges)
	for range m {
		e := Edge{Src: testfw.Pick(r, d.Nodes).Key, Dst: testfw.Pick(r, d.Nodes).Key, W: randgen.Int64(r, math.MinInt64, math.MaxInt64)}
		switch r.IntN(8) {
		case 0:
			e.Dst = e.Src // self-loop
		case 1:
			if len(d.Edges) > 0 {
				p := d.Edges[len(d.Edges)-1] // parallel edge
				e.Src, e.Dst = p.Src, p.Dst
			}
		}
		if props {
			e.Type = testfw.Pick(r, types)
			e.Props = drawProps(relKeys)
		}
		d.Edges = append(d.Edges, e)
	}
	return d
}

// tokens draws n distinct label or property-key names accepted by accept.
func tokens(r *rand.Rand, n int, accept func(string) bool) []string {
	var out []string
	for len(out) < n {
		s := randgen.String(r, randgen.Token, 16)
		if s != "" && accept(s) && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// AdjList returns the graph's nodes and edges as an adjacency list.
func (d *Data) AdjList() *adjlist.AdjList[string, int64] {
	a := adjlist.New[string, int64](adjlist.Config{})
	for _, n := range d.Nodes {
		_ = a.AddNode(n.Key) // an unbounded adjacency list refuses no node
	}
	for _, e := range d.Edges {
		_ = a.AddEdge(e.Src, e.Dst, e.W) // an unbounded adjacency list refuses no edge
	}
	return a
}

// LPG returns the graph as an lpg graph over the paged engine's in-memory
// mode, closed with t.
func (d *Data) LPG(t *testing.T) *lpg.Graph[string, int64] {
	t.Helper()
	g := lpgtest.StringInt64(t)
	for _, n := range d.Nodes {
		if err := g.AddNode(n.Key); err != nil {
			t.Fatalf("ioconf: AddNode(%q): %v", n.Key, err)
		}
		for _, l := range n.Labels {
			if err := g.SetNodeLabel(n.Key, l); err != nil {
				t.Fatalf("ioconf: SetNodeLabel(%q, %q): %v", n.Key, l, err)
			}
		}
		for _, k := range slices.Sorted(maps.Keys(n.Props)) {
			if err := g.SetNodeProperty(n.Key, k, n.Props[k]); err != nil {
				t.Fatalf("ioconf: SetNodeProperty(%q, %q): %v", n.Key, k, err)
			}
		}
	}
	c := ctx(t)
	err := storeOf(t, g).Update(c, func(tx *paged.Tx[string, int64]) error {
		for i := range d.Edges {
			e := &d.Edges[i]
			tx.NextStatement()
			src, _, err := tx.MergeNode(c, e.Src)
			if err != nil {
				return err
			}
			dst, _, err := tx.MergeNode(c, e.Dst)
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(c, src, dst, e.Type, e.W, pagedProps(e.Props)); err != nil {
				return fmt.Errorf("edge %q -> %q: %w", e.Src, e.Dst, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ioconf: edges: %v", err)
	}
	return g
}

// pagedProps returns props in the order of their keys.
func pagedProps(props map[string]value.PropertyValue) []paged.Property {
	out := make([]paged.Property, 0, len(props))
	for _, k := range slices.Sorted(maps.Keys(props)) {
		out = append(out, paged.Property{Key: k, Value: props[k]})
	}
	return out
}

// Load writes the graph into the open store g in one transaction: keyed
// nodes with their labels and properties, then one relationship per edge.
func (d *Data) Load(ctx context.Context, g *Store) error {
	return g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		ids := map[string]uint64{}
		for _, n := range d.Nodes {
			tx.NextStatement()
			id, _, err := tx.CreateKeyedNode(ctx, n.Key, n.Labels, pagedProps(n.Props))
			if err != nil {
				return fmt.Errorf("node %q: %w", n.Key, err)
			}
			ids[n.Key] = id
		}
		for _, e := range d.Edges {
			tx.NextStatement()
			if _, err := tx.CreateRel(ctx, ids[e.Src], ids[e.Dst], e.Type, e.W, pagedProps(e.Props)); err != nil {
				return fmt.Errorf("edge %q -> %q: %w", e.Src, e.Dst, err)
			}
		}
		return nil
	})
}

// Canon returns the canonical form of the graph as a format carries it:
// isolated nodes when isolated, labels, types and properties when props.
func (d *Data) Canon(isolated, props bool) []string {
	var out []string
	linked := map[string]bool{}
	for _, e := range d.Edges {
		linked[e.Src], linked[e.Dst] = true, true
		if props {
			out = append(out, edgeLine(e.Src, e.Dst, e.W, e.Type, e.Props))
		} else {
			out = append(out, edgeLine(e.Src, e.Dst, e.W, "", nil))
		}
	}
	for _, n := range d.Nodes {
		if !isolated && !linked[n.Key] {
			continue
		}
		if props {
			out = append(out, nodeLine(n.Key, n.Labels, n.Props))
		} else {
			out = append(out, nodeLine(n.Key, nil, nil))
		}
	}
	slices.Sort(out)
	return out
}

func edgeLine(src, dst string, w int64, relType string, props map[string]value.PropertyValue) string {
	return "edge " + strconv.Quote(src) + " -> " + strconv.Quote(dst) + " type=" + strconv.Quote(relType) +
		" w=" + strconv.FormatInt(w, 10) + propsText(props)
}

func propsText(props map[string]value.PropertyValue) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(props)) {
		b.WriteString(" " + strconv.Quote(k) + "=" + CanonValue(props[k]))
	}
	return b.String()
}

func nodeLine(key string, labels []string, props map[string]value.PropertyValue) string {
	var b strings.Builder
	b.WriteString("node " + strconv.Quote(key))
	ls := slices.Sorted(slices.Values(labels))
	if len(ls) > 0 {
		b.WriteString(" labels=")
		for _, l := range ls {
			b.WriteString(strconv.Quote(l))
		}
	}
	return b.String() + propsText(props)
}

// CanonValue renders v exactly: kind and value, floats by bit pattern with NaN
// as one class, times by instant, strings quoted (invalid UTF-8 visible).
func CanonValue(v value.PropertyValue) string {
	switch v.Kind() {
	case value.PropString:
		s, _ := v.String()
		return "s:" + strconv.Quote(s)
	case value.PropInt64:
		i, _ := v.Int64()
		return "i:" + strconv.FormatInt(i, 10)
	case value.PropFloat64:
		f, _ := v.Float64()
		if math.IsNaN(f) {
			return "f:NaN"
		}
		return "f:" + strconv.FormatUint(math.Float64bits(f), 16)
	case value.PropBool:
		b, _ := v.Bool()
		return "b:" + strconv.FormatBool(b)
	case value.PropTime:
		tm, _ := v.Time()
		return "t:" + strconv.FormatInt(tm.UnixNano(), 10)
	case value.PropBytes:
		b, _ := v.Bytes()
		return fmt.Sprintf("y:%x", b)
	case value.PropList:
		l, _ := v.List()
		parts := make([]string, len(l))
		for i, e := range l {
			parts[i] = CanonValue(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case value.PropTemporal:
		tm, _ := v.Temporal()
		b, err := tm.MarshalText()
		if err != nil {
			return "T:!" + err.Error()
		}
		return "T:" + string(b)
	case value.PropPoint:
		p, _ := v.Point()
		return fmt.Sprintf("p:%v", p)
	}
	return fmt.Sprintf("?%d:%#v", v.Kind(), v)
}

// CanonAdjList returns the canonical form of an adjacency list (no labels,
// no properties).
func CanonAdjList(a *adjlist.AdjList[string, int64]) []string {
	var out []string
	a.Mapper().Walk(func(_ graph.NodeID, k string) bool {
		out = append(out, nodeLine(k, nil, nil))
		for dst, w := range a.Neighbours(k) {
			out = append(out, edgeLine(k, dst, w, "", nil))
		}
		return true
	})
	slices.Sort(out)
	return out
}

// CanonLPG returns the canonical form of an lpg graph over the paged engine: [CanonStore]
// of its store.
func CanonLPG(t *testing.T, g *lpg.Graph[string, int64]) []string {
	t.Helper()
	return CanonStore(t, storeOf(t, g))
}

// storeOf returns the paged store behind g.
func storeOf(t *testing.T, g *lpg.Graph[string, int64]) *Store {
	t.Helper()
	s, ok := g.Backend().(*Store)
	if !ok {
		t.Fatalf("ioconf: the graph has a %T backend, want the paged engine", g.Backend())
	}
	return s
}

// CanonStore returns the canonical form of all that g holds, nodes with labels and
// properties and relationships with type, weight and properties, read with the engine's
// cursors at one snapshot. It shares no code with the exports.
func CanonStore(t *testing.T, g *Store) []string {
	t.Helper()
	c := ctx(t)
	view, err := g.View(c)
	if err != nil {
		t.Fatalf("ioconf: View: %v", err)
	}
	defer view.Close()
	rv, ok := view.(*paged.ReadView[string, int64])
	if !ok {
		t.Fatalf("ioconf: unexpected view %T", view)
	}
	snap := rv.Snapshot()
	name := func(kind record.TokenKind, tok uint32) string {
		s, ok, err := g.Tokens().Resolve(c, kind, tok)
		if err != nil || !ok {
			t.Fatalf("ioconf: name of token %d: %t, %v", tok, ok, err)
		}
		return s
	}
	key := func(id uint64) string {
		k, ok, err := g.UserKeys().KeyOf(c, id)
		if err != nil || !ok {
			t.Fatalf("ioconf: key of node %d: %t, %v", id, ok, err)
		}
		return k
	}
	pc := g.Kernel().PropertyCursor()
	defer pc.Close()
	props := func(err error) map[string]value.PropertyValue {
		out := map[string]value.PropertyValue{}
		for err == nil && pc.Next() {
			var v value.PropertyValue
			if v, err = pc.Value(); err == nil {
				out[name(record.TokenPropKey, pc.Key())] = v
			}
		}
		if err = errors.Join(err, pc.Err()); err != nil {
			t.Fatalf("ioconf: read properties: %v", err)
		}
		return out
	}
	var out []string
	nodes := g.Kernel().NodeCursor()
	defer nodes.Close()
	for nodes.Scan(c, snap, 0, 0); nodes.Next(); {
		ids, err := nodes.Labels(nil)
		if err != nil {
			t.Fatalf("ioconf: read labels: %v", err)
		}
		labels := make([]string, len(ids))
		for i, id := range ids {
			labels[i] = name(record.TokenLabel, id)
		}
		out = append(out, nodeLine(key(nodes.ID()), labels, props(nodes.Properties(pc))))
	}
	rels := g.Kernel().RelCursor()
	defer rels.Close()
	for rels.Scan(c, snap, 0, 0); rels.Next(); {
		var w int64
		if codec := g.WeightCodec(); codec != nil {
			if w, _, err = codec.Decode(rels.Weight()); err != nil {
				t.Fatalf("ioconf: weight of relationship %d: %v", rels.ID(), err)
			}
		}
		out = append(out, edgeLine(key(rels.Source()), key(rels.Target()), w, name(record.TokenRelType, rels.Type()), props(rels.Properties(pc))))
	}
	if err := errors.Join(nodes.Err(), rels.Err()); err != nil {
		t.Fatalf("ioconf: read the store: %v", err)
	}
	slices.Sort(out)
	return out
}

func closeLPG(t *testing.T, g *lpg.Graph[string, int64]) {
	t.Helper()
	if err := g.Close(); err != nil {
		t.Errorf("ioconf: close graph: %v", err)
	}
}

// Compare fails t with the first differences between got and want, both
// canonical forms; payload is the serialised form they came through.
func Compare(t *testing.T, what string, got, want []string, payload []byte) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	g, w := map[string]int{}, map[string]int{}
	for _, l := range got {
		g[l]++
	}
	for _, l := range want {
		w[l]++
	}
	var diff []string
	for _, l := range slices.Sorted(maps.Keys(w)) {
		if g[l] < w[l] {
			diff = append(diff, fmt.Sprintf("  missing %d × %s", w[l]-g[l], l))
		}
	}
	for _, l := range slices.Sorted(maps.Keys(g)) {
		if g[l] > w[l] {
			diff = append(diff, fmt.Sprintf("  extra   %d × %s", g[l]-w[l], l))
		}
	}
	if len(diff) > 12 {
		diff = append(diff[:12], fmt.Sprintf("  … %d more", len(diff)-12))
	}
	t.Fatalf("ioconf %s: the round trip is not the identity:\n%s\nserialised form:\n%s", what, strings.Join(diff, "\n"), clip(payload))
}

// runStore is the store row.
func runStore(t *testing.T, env *testfw.Env, f *Format) {
	c := ctx(t)
	props := f.WriteProps != nil
	d := newData(env.Rand(), f.filter(), props)
	want := d.Canon(props || f.Isolated, props)
	readBack := func(what string, b []byte) []string {
		if props {
			g, err := f.ReadProps(c, bytes.NewReader(b))
			if err != nil {
				t.Fatalf("ioconf %s %s: ReadProps: %v\n%s", f.Name, what, err, clip(b))
			}
			defer closeLPG(t, g)
			return CanonLPG(t, g)
		}
		a, err := f.ReadEdges(c, bytes.NewReader(b))
		if err != nil {
			t.Fatalf("ioconf %s %s: ReadEdges: %v\n%s", f.Name, what, err, clip(b))
		}
		return CanonAdjList(a)
	}
	export := func(what string, g *Store) []byte {
		var b bytes.Buffer
		if err := f.WriteStore(c, &b, g); err != nil {
			t.Fatalf("ioconf %s %s: WriteStore: %v", f.Name, what, err)
		}
		return b.Bytes()
	}

	src := storetest.Open[string, int64](t, env)
	defer closeStore(t, src)
	if err := d.Load(c, src.Graph()); err != nil {
		t.Fatalf("ioconf %s: load: %v", f.Name, err)
	}
	out := export("source store", src.Graph())
	Compare(t, f.Name+" WriteStore", readBack("source store", out), want, out)

	dst := storetest.Open[string, int64](t, env)
	defer closeStore(t, dst)
	if err := f.ImportStore(c, bytes.NewReader(out), dst.Graph()); err != nil {
		t.Fatalf("ioconf %s: ImportStore: %v", f.Name, err)
	}
	Compare(t, f.Name+" ImportStore, read through the engine", CanonStore(t, dst.Graph()), want, out)
	again := export("imported store", dst.Graph())
	Compare(t, f.Name+" ImportStore", readBack("imported store", again), want, again)

	dir := env.TempDir() + "/built"
	if err := f.BuildStore(c, bytes.NewReader(out), dir); err != nil {
		t.Fatalf("ioconf %s: BuildStore: %v", f.Name, err)
	}
	o, err := store.OpenPagedCtx(c, dir, store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatalf("ioconf %s: open the built store: %v", f.Name, err)
	}
	held := CanonStore(t, o.Paged())
	built := export("built store", o.Paged())
	if err := o.CloseCtx(c); err != nil {
		t.Fatalf("ioconf %s: close the built store: %v", f.Name, err)
	}
	Compare(t, f.Name+" BuildStore, read through the engine", held, want, out)
	Compare(t, f.Name+" BuildStore", readBack("built store", built), want, built)
}

func closeStore(t *testing.T, s *storetest.Store[string, int64]) {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.Close(c); err != nil {
		t.Errorf("ioconf: close store: %v", err)
	}
}

// runRejected is the rejected-strings row: for every adversarial key and a
// few random strings StringOK rejects, writing a graph that holds it fails
// with Format.InvalidErr or round-trips exactly — as a key through the edge
// writer; as a label and as a string value through the property writer, when
// there is one; and, for the first such string, as a key through the store
// writer, when there is one.
func runRejected(t *testing.T, env *testfw.Env, f *Format) {
	r := env.Rand()
	var rejected []string
	for _, k := range adversarialKeys {
		if !f.StringOK(k) {
			rejected = append(rejected, k)
		}
	}
	for range 8 {
		if s := randgen.String(r, randgen.InvalidUTF8, maxBytes); !f.StringOK(s) {
			rejected = append(rejected, s)
		}
	}
	if len(rejected) == 0 {
		t.Fatalf("ioconf %s: StringOK accepts every adversarial key and random string: the row checks nothing", f.Name)
	}
	for _, s := range rejected {
		d := &Data{Nodes: []Node{{Key: "a"}, {Key: s}}, Edges: []Edge{{Src: "a", Dst: s, W: 1}}}
		var b bytes.Buffer
		err := f.WriteEdges(ctx(t), &b, d.AdjList())
		if err != nil {
			if f.InvalidErr == nil || !errors.Is(err, f.InvalidErr) {
				t.Errorf("ioconf %s: WriteEdges of key %q: error %v, want one wrapping %v", f.Name, s, err, f.InvalidErr)
			}
		} else {
			a, err := f.ReadEdges(ctx(t), bytes.NewReader(b.Bytes()))
			switch {
			case err != nil:
				t.Errorf("ioconf %s: key %q was written but its output does not read back: %v\n%s", f.Name, s, err, clip(b.Bytes()))
			default:
				if got, want := CanonAdjList(a), d.Canon(f.Isolated, false); !slices.Equal(got, want) {
					t.Errorf("ioconf %s: key %q was written and silently altered: got %q, want %q", f.Name, s, got, want)
				}
			}
		}
		if f.WriteProps != nil {
			// The token store refuses a label that is not valid UTF-8, so
			// only a valid one can reach the writer.
			if utf8.ValidString(s) {
				label := &Data{Nodes: []Node{{Key: "a", Labels: []string{s}}}}
				checkRejectedProps(t, f, fmt.Sprintf("label %q", s), label, f.InvalidErr)
				typed := &Data{Nodes: []Node{{Key: "a"}}, Edges: []Edge{{Src: "a", Dst: "a", Type: s}}}
				checkRejectedProps(t, f, fmt.Sprintf("relationship type %q", s), typed, f.InvalidErr)
			}
			str := &Data{Nodes: []Node{{Key: "a", Props: map[string]value.PropertyValue{"p": value.StringValue(s)}}}}
			checkRejectedProps(t, f, fmt.Sprintf("string value %q", s), str, f.InvalidErr)
			onEdge := &Data{Nodes: []Node{{Key: "a"}}, Edges: []Edge{{Src: "a", Dst: "a", Props: map[string]value.PropertyValue{"p": value.StringValue(s)}}}}
			checkRejectedProps(t, f, fmt.Sprintf("string value %q of a relationship", s), onEdge, f.InvalidErr)
		}
	}
	if f.WriteStore != nil {
		s := rejected[0]
		d := &Data{Nodes: []Node{{Key: "a"}, {Key: s}}, Edges: []Edge{{Src: "a", Dst: s, W: 1}}}
		checkRejectedStore(t, env, f, fmt.Sprintf("key %q", s), d, f.InvalidErr, false)
	}
}

// runRejectedValues is the rejected-values row. Each temporal of
// OutOfRangeTemporals that ValueOK rejects is refused by the store API with
// value.ErrInvalidTemporal (checkStoreRefuses); with a store writer, a store
// holding it from before that boundary makes the writer fail with
// Format.InvalidValueErr or round-trips it. Then up to four random property
// values ValueOK rejects (each holding only strings StringOK accepts), each
// as the one property of a node, make the property writer fail with
// Format.InvalidValueErr or round-trip exactly; the first does the same
// through the store writer, when there is one. The row fails when it finds
// nothing to check.
func runRejectedValues(t *testing.T, env *testfw.Env, f *Format) {
	if f.WriteProps == nil {
		t.Fatalf("ioconf %s: ValueOK is set but the format has no property writer", f.Name)
	}
	r := env.Rand()
	bad := filter{valueOK: f.ValueOK}
	carried := filter{ok: f.StringOK, defects: f.Defects}
	one := func(v value.PropertyValue) *Data {
		return &Data{Nodes: []Node{{Key: "a", Props: map[string]value.PropertyValue{"p": v}}}}
	}
	checked := 0
	for _, v := range OutOfRangeTemporals() {
		if bad.val(v) {
			continue
		}
		checked++
		checkStoreRefuses(t, env, f, v)
		if f.WriteStore != nil {
			checkRejectedStore(t, env, f, "stored value "+CanonValue(v), one(v), f.InvalidValueErr, true)
		}
	}
	var rejected []value.PropertyValue
	for i := 0; i < 4096 && len(rejected) < 4; i++ {
		if v := randgen.PropertyValue(r, nil, maxBytes); !bad.val(v) && carried.val(v) {
			rejected = append(rejected, v)
		}
	}
	if checked+len(rejected) == 0 {
		t.Fatalf("ioconf %s: no out-of-range temporal and none of 4096 random values hold a value ValueOK rejects: the row checks nothing", f.Name)
	}
	for _, v := range rejected {
		checkRejectedProps(t, f, "value "+CanonValue(v), one(v), f.InvalidValueErr)
		onEdge := &Data{Nodes: []Node{{Key: "a"}}, Edges: []Edge{{Src: "a", Dst: "a", Props: map[string]value.PropertyValue{"p": v}}}}
		checkRejectedProps(t, f, "value "+CanonValue(v)+" of a relationship", onEdge, f.InvalidValueErr)
	}
	if f.WriteStore != nil && len(rejected) > 0 {
		checkRejectedStore(t, env, f, "value "+CanonValue(rejected[0]), one(rejected[0]), f.InvalidValueErr, false)
	}
}

// OutOfRangeTemporals returns a Date, a LocalDateTime and a DateTime one step
// beyond each end of the openCypher year range -999999999..+999999999 (the
// DateTime judged on its wall clock at a non-zero offset), and a list holding
// one of them. Every one is a valid value the store refuses since rmp #3767.
// The bounds are derived from time.Date, independently of the value package.
func OutOfRangeTemporals() []value.PropertyValue {
	minDay := time.Date(-999_999_999, 1, 1, 0, 0, 0, 0, time.UTC).Unix() / 86400
	maxDay := time.Date(999_999_999, 12, 31, 0, 0, 0, 0, time.UTC).Unix() / 86400
	minSec, maxSec := minDay*86400, maxDay*86400+86399
	const off = 5 * 3600
	tv := value.TemporalValue
	out := make([]value.PropertyValue, 0, 7)
	out = append(out,
		tv(value.Temporal{Kind: value.TemporalDate, Days: minDay - 1}),
		tv(value.Temporal{Kind: value.TemporalDate, Days: maxDay + 1}),
		tv(value.Temporal{Kind: value.TemporalLocalDateTime, Seconds: minSec - 1}),
		tv(value.Temporal{Kind: value.TemporalLocalDateTime, Seconds: maxSec + 1, Nanos: 1}),
		tv(value.Temporal{Kind: value.TemporalDateTime, Seconds: minSec - off - 1, Offset: off}),
		tv(value.Temporal{Kind: value.TemporalDateTime, Seconds: maxSec + off + 1, Offset: -off, Zone: "Etc/GMT+5"}),
	)
	return append(out, value.ListValue([]value.PropertyValue{value.Int64Value(1), out[1]}))
}

// checkStoreRefuses requires both store write APIs — an lpg.Graph property
// setter and a paged transaction — to refuse v, a temporal outside the
// openCypher year range, with an error wrapping value.ErrInvalidTemporal.
func checkStoreRefuses(t *testing.T, env *testfw.Env, f *Format, v value.PropertyValue) {
	t.Helper()
	g := lpgtest.StringInt64(t)
	defer closeLPG(t, g)
	if err := g.SetNodeProperty("a", "p", v); !errors.Is(err, value.ErrInvalidTemporal) {
		t.Errorf("ioconf %s: lpg SetNodeProperty of %s: error %v, want one wrapping value.ErrInvalidTemporal", f.Name, CanonValue(v), err)
	}
	s := storetest.Open[string, int64](t, env)
	defer closeStore(t, s)
	d := &Data{Nodes: []Node{{Key: "a", Props: map[string]value.PropertyValue{"p": v}}}}
	if err := d.Load(ctx(t), s.Graph()); !errors.Is(err, value.ErrInvalidTemporal) {
		t.Errorf("ioconf %s: store load of %s: error %v, want one wrapping value.ErrInvalidTemporal", f.Name, CanonValue(v), err)
	}
}

// checkRejectedProps writes d, which holds what, through the property writer:
// the writer must fail with an error wrapping want, or the output must read
// back identical.
func checkRejectedProps(t *testing.T, f *Format, what string, d *Data, want error) {
	t.Helper()
	var b bytes.Buffer
	if err := f.WriteProps(ctx(t), &b, d.LPG(t)); err != nil {
		if want == nil || !errors.Is(err, want) {
			t.Errorf("ioconf %s: WriteProps of %s: error %v, want one wrapping %v", f.Name, what, err, want)
		}
		return
	}
	back, err := f.ReadProps(ctx(t), bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Errorf("ioconf %s: %s was written but its output does not read back: %v\n%s", f.Name, what, err, clip(b.Bytes()))
		return
	}
	defer closeLPG(t, back)
	if got, wantC := CanonLPG(t, back), d.Canon(true, true); !slices.Equal(got, wantC) {
		t.Errorf("ioconf %s: %s was written and silently altered: got %q, want %q", f.Name, what, got, wantC)
	}
}

// checkRejectedStore loads d, which holds what, into a fresh store and exports
// it through the store writer: the writer must fail with an error wrapping
// want, or the output must read back identical. With kept, d is loaded under
// temporalbound.KeepStored, so the store holds a value its write boundary
// refuses from new input, as a store written before that boundary does.
func checkRejectedStore(t *testing.T, env *testfw.Env, f *Format, what string, d *Data, want error, kept bool) {
	t.Helper()
	c := ctx(t)
	s := storetest.Open[string, int64](t, env)
	defer closeStore(t, s)
	load := c
	if kept {
		load = temporalbound.KeepStored(c)
	}
	if err := d.Load(load, s.Graph()); err != nil {
		t.Fatalf("ioconf %s: load %s: %v", f.Name, what, err)
	}
	var b bytes.Buffer
	if err := f.WriteStore(c, &b, s.Graph()); err != nil {
		if want == nil || !errors.Is(err, want) {
			t.Errorf("ioconf %s: WriteStore of %s: error %v, want one wrapping %v", f.Name, what, err, want)
		}
		return
	}
	props := f.WriteProps != nil
	var got []string
	if props {
		g, err := f.ReadProps(c, bytes.NewReader(b.Bytes()))
		if err != nil {
			t.Errorf("ioconf %s: %s was exported but does not read back: %v\n%s", f.Name, what, err, clip(b.Bytes()))
			return
		}
		defer closeLPG(t, g)
		got = CanonLPG(t, g)
	} else {
		a, err := f.ReadEdges(c, bytes.NewReader(b.Bytes()))
		if err != nil {
			t.Errorf("ioconf %s: %s was exported but does not read back: %v\n%s", f.Name, what, err, clip(b.Bytes()))
			return
		}
		got = CanonAdjList(a)
	}
	if wantC := d.Canon(props || f.Isolated, props); !slices.Equal(got, wantC) {
		t.Errorf("ioconf %s: %s was exported and silently altered: got %q, want %q", f.Name, what, got, wantC)
	}
}

// TemporalInRange reports whether v is not a temporal, or is one whose
// rendered year lies within the openCypher range -999999999..+999999999 (the
// span the TCK's Temporal10.feature uses), a Format.ValueOK predicate: the
// GraphML and JSONL writers refuse a Date, LocalDateTime or DateTime outside
// it. The bounds are derived here from time.Date and the DateTime wall clock
// is summed in big-integer arithmetic, independently of the format packages.
func TemporalInRange(v value.PropertyValue) bool {
	tm, ok := v.Temporal()
	if !ok {
		return true
	}
	minDay := time.Date(-999_999_999, 1, 1, 0, 0, 0, 0, time.UTC).Unix() / 86400
	maxDay := time.Date(999_999_999, 12, 31, 0, 0, 0, 0, time.UTC).Unix() / 86400
	minSec, maxSec := minDay*86400, maxDay*86400+86399
	switch tm.Kind {
	case value.TemporalDate:
		return tm.Days >= minDay && tm.Days <= maxDay
	case value.TemporalLocalDateTime:
		return tm.Seconds >= minSec && tm.Seconds <= maxSec
	case value.TemporalDateTime:
		wall := new(big.Int).Add(big.NewInt(tm.Seconds), big.NewInt(int64(tm.Offset)))
		return wall.Cmp(big.NewInt(minSec)) >= 0 && wall.Cmp(big.NewInt(maxSec)) <= 0
	}
	return true
}

// NewData draws a random graph as Run draws it for f: strings f.StringOK
// accepts, no string or value of f.Defects; with props, nodes carry labels and
// properties of every kind, and edges types and properties.
func NewData(r *rand.Rand, f *Format, props bool) *Data { return newData(r, f.filter(), props) }
