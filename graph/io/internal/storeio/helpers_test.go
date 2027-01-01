package storeio_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// fixedCodec is a fixed-width int64 weight codec (record.FixedWidther): width
// 8 stores the full word, width 4 an int32 (sign-extended on decode). It
// gives the tests the fixed weight encodings no built-in int64 codec has.
type fixedCodec struct{ width int }

func (c fixedCodec) FixedWidth() int { return c.width }

func (c fixedCodec) Encode(buf []byte, w int64) ([]byte, error) {
	if c.width == 4 && (w < math.MinInt32 || w > math.MaxInt32) {
		return buf, fmt.Errorf("fixedCodec: %d does not fit 4 bytes", w)
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], uint64(w))
	return append(buf, b[:c.width]...), nil
}

func (c fixedCodec) Decode(buf []byte) (int64, []byte, error) {
	if len(buf) < c.width {
		return 0, buf, errors.New("fixedCodec: short buffer")
	}
	if c.width == 4 {
		return int64(int32(binary.LittleEndian.Uint32(buf))), buf[4:], nil
	}
	return int64(binary.LittleEndian.Uint64(buf)), buf[8:], nil
}

// weightMode is one weight configuration of a store.
type weightMode struct {
	name     string
	codec    txn.WeightCodec[int64] // nil: weightless store
	copyMode record.WeightCopy
	min, max int64 // the weights the codec holds
}

var weightModes = []weightMode{
	{name: "varint", codec: txn.NewInt64WeightCodec(), min: math.MinInt64, max: math.MaxInt64},
	{name: "fixed8-copy", codec: fixedCodec{8}, copyMode: record.WeightCopyDefault, min: math.MinInt64, max: math.MaxInt64},
	{name: "fixed8-nocopy", codec: fixedCodec{8}, copyMode: record.WeightCopyOff, min: math.MinInt64, max: math.MaxInt64},
	{name: "fixed4-copy", codec: fixedCodec{4}, copyMode: record.WeightCopyOn, min: math.MinInt32, max: math.MaxInt32},
	{name: "weightless"},
}

// varintMode is the weight mode of the stores the bulk builder creates.
var varintMode = weightModes[0]

// clamp maps w into the mode's weight range; a weightless store holds 0.
func (m weightMode) clamp(w int64) int64 {
	if m.codec == nil {
		return 0
	}
	return min(max(w, m.min), m.max)
}

// openMem opens an in-memory paged store (D3a) with string keys and the
// mode's weights, closed with t. opts may be nil.
func openMem(t testing.TB, m weightMode, opts *paged.Options) *storeio.Graph {
	t.Helper()
	cfg := paged.Config[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: m.codec, Weightless: m.codec == nil}
	if opts == nil {
		opts = &paged.Options{}
	}
	o := *opts
	o.WeightCopy = m.copyMode
	if o.PageCacheBytes == 0 {
		o.PageCacheBytes = 4 << 20
	}
	g, err := paged.OpenInMemory(context.Background(), cfg, &o)
	if err != nil {
		t.Fatalf("OpenInMemory(%s): %v", m.name, err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// node and edge describe a fixture graph.
type node struct {
	key    string
	labels []string
	props  []storeio.Prop
}

type edge struct {
	src, dst string
	w        int64
}

type fixture struct {
	nodes []node
	edges []edge
}

// rel is one relationship as the store recorded it.
type rel struct {
	src, dst, id uint64
	w            int64
}

// loaded is a fixture written into a store, with the export order the
// writers document: nodes by id, relationships in the order of sortRels —
// one relationship type, so the type key is constant.
type loaded struct {
	keyOf map[uint64]string
	ids   map[string]uint64
	order []uint64 // node ids ascending
	rels  []rel    // in documented export order
}

// load writes f into g in one transaction — nodes, labels and properties in
// slice order, then the edges in slice order — and returns what the store
// recorded.
func load(t testing.TB, g *storeio.Graph, m weightMode, f fixture) loaded {
	t.Helper()
	ctx := context.Background()
	l := loaded{keyOf: map[uint64]string{}, ids: map[string]uint64{}}
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		clear(l.keyOf)
		clear(l.ids)
		l.rels = l.rels[:0]
		id := func(key string) (uint64, error) {
			got, _, err := tx.MergeNode(ctx, key)
			if err == nil {
				l.keyOf[got], l.ids[key] = key, got
			}
			return got, err
		}
		for _, n := range f.nodes {
			nid, err := id(n.key)
			if err != nil {
				return err
			}
			for _, lb := range n.labels {
				if _, err := tx.AddLabel(ctx, nid, lb); err != nil {
					return err
				}
			}
			for _, p := range n.props {
				if err := tx.SetNodeProperty(ctx, nid, p.Key, p.Value); err != nil {
					return err
				}
			}
		}
		for _, e := range f.edges {
			s, err := id(e.src)
			if err != nil {
				return err
			}
			d, err := id(e.dst)
			if err != nil {
				return err
			}
			w := m.clamp(e.w)
			rid, err := tx.CreateRel(ctx, s, d, paged.DefaultRelType, w, nil)
			if err != nil {
				return err
			}
			l.rels = append(l.rels, rel{src: s, dst: d, id: rid, w: w})
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for id := range l.keyOf {
		l.order = append(l.order, id)
	}
	slices.Sort(l.order)
	sortRels(l.rels)
	return l
}

// sortRels sorts rels in the documented export order: source id, then the
// kernel's outgoing traversal order for one relationship type — the OUT
// segment before the LOOP segment (self-loops last), then target id, then
// relationship id.
func sortRels(rels []rel) {
	loop := func(r rel) int {
		if r.src == r.dst {
			return 1
		}
		return 0
	}
	slices.SortFunc(rels, func(a, b rel) int {
		return cmp.Or(cmp.Compare(a.src, b.src), cmp.Compare(loop(a), loop(b)), cmp.Compare(a.dst, b.dst), cmp.Compare(a.id, b.id))
	})
}

// merge folds the node specs of f that share a key into one, as the store
// does: labels united in first-seen order, a later property value replacing
// an earlier one.
func merge(f fixture) fixture {
	out := fixture{edges: f.edges}
	at := map[string]int{}
	for _, n := range f.nodes {
		i, ok := at[n.key]
		if !ok {
			at[n.key] = len(out.nodes)
			out.nodes = append(out.nodes, node{key: n.key})
			i = len(out.nodes) - 1
		}
		m := &out.nodes[i]
		for _, lb := range n.labels {
			if !slices.Contains(m.labels, lb) {
				m.labels = append(m.labels, lb)
			}
		}
		for _, p := range n.props {
			j := slices.IndexFunc(m.props, func(q storeio.Prop) bool { return q.Key == p.Key })
			if j < 0 {
				m.props = append(m.props, p)
			} else {
				m.props[j] = p
			}
		}
	}
	return out
}

// memAdj builds the adjacency list whose insertion order is the store's
// export order, so the adjacency-list writers emit the records in the same
// order as the store writers (keys share one Mapper shard, see sameShard).
func (l loaded) memAdj(t testing.TB, _ fixture) *adjlist.AdjList[string, int64] {
	t.Helper()
	a := adjlist.New[string, int64](adjlist.Config{})
	for _, id := range l.order {
		if err := a.AddNode(l.keyOf[id]); err != nil {
			t.Fatalf("AddNode(%q): %v", l.keyOf[id], err)
		}
	}
	for _, r := range l.rels {
		if err := a.AddEdge(l.keyOf[r.src], l.keyOf[r.dst], r.w); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
	}
	return a
}

// standardFixture exercises every encoding rule the writers own: keys that
// need CSV quoting (comma, quote, comment rune), formula cells, DOT and XML
// escaping, non-ASCII keys, an isolated node, a self-loop, parallel
// relationships, extreme and negative weights, several labels inserted out of
// order, and one property key with two value kinds (GraphML multi-kind keys).
func standardFixture() fixture {
	p := func(k string, v lpg.PropertyValue) storeio.Prop { return storeio.Prop{Key: k, Value: v} }
	return fixture{
		nodes: []node{
			{key: "b", labels: []string{"Person", "Admin"}, props: []storeio.Prop{
				p("name", lpg.StringValue("Bob")), p("age", lpg.Int64Value(42)), p("score", lpg.Float64Value(1.5)), p("v", lpg.Int64Value(1)),
			}},
			{key: "a", labels: []string{"Person"}, props: []storeio.Prop{p("name", lpg.StringValue(`Al,"ice"`)), p("v", lpg.StringValue("x"))}},
			{key: "#hash", props: []storeio.Prop{p("flag", lpg.BoolValue(true))}},
			{key: `q"t`},
			{key: "=1+2", labels: []string{"Formula"}},
			{key: "ñandú"},
			{key: "iso", labels: []string{"Lonely"}, props: []storeio.Prop{p("note", lpg.StringValue("<tag>&amp"))}},
			{key: "sp ace"},
		},
		edges: []edge{
			{"b", "a", 7},
			{"a", "b", 2},
			{"a", "b", 3},
			{"a", "a", 4},
			{"#hash", `q"t`, 5},
			{`q"t`, "=1+2", 0},
			{"=1+2", "ñandú", -3},
			{"ñandú", "sp ace", math.MaxInt64},
			{"sp ace", "b", math.MinInt64},
			{"b", "#hash", 1 << 40},
			{"a", "b", 2},
		},
	}
}

// plain returns f without labels and properties, as the writers that carry neither need it.
func plain(f fixture) fixture {
	out := fixture{edges: f.edges, nodes: make([]node, len(f.nodes))}
	for i, n := range f.nodes {
		out.nodes[i].key = n.key
	}
	return out
}

// lossyCSV is the default options of CSV with the leave to drop what a row cannot hold.
func lossyCSV() csv.Options {
	o := csv.DefaultOptions()
	o.AllowLoss = true
	return o
}

// sameShard renames the keys of f so that every key falls in the in-memory
// Mapper shard of the first node's key: an in-memory writer emits nodes in
// NodeID order, which within one shard is insertion order, so for the
// renamed graph the in-memory order coincides with the store's node-id order
// and the two exports can be compared byte for byte. A key keeps its
// encoding-relevant prefix; a "~n" suffix moves it between shards.
func sameShard(t testing.TB, f fixture) fixture {
	t.Helper()
	probe := adjlist.New[string, int64](adjlist.Config{})
	shard := func(key string) uint64 {
		if err := probe.AddNode(key); err != nil {
			t.Fatalf("probe AddNode: %v", err)
		}
		id, ok := probe.Mapper().Lookup(key)
		if !ok {
			t.Fatalf("probe Lookup(%q) failed", key)
		}
		return uint64(id) & 0xFF
	}
	rename := map[string]string{}
	var target uint64
	for i, n := range f.nodes {
		if _, done := rename[n.key]; done {
			continue
		}
		if i == 0 {
			target = shard(n.key)
			rename[n.key] = n.key
			continue
		}
		key := n.key
		for k := 1; shard(key) != target; k++ {
			key = fmt.Sprintf("%s~%d", n.key, k)
		}
		rename[n.key] = key
	}
	out := fixture{}
	for _, n := range f.nodes {
		n.key = rename[n.key]
		out.nodes = append(out.nodes, n)
	}
	for _, e := range f.edges {
		e.src, e.dst = rename[e.src], rename[e.dst]
		out.edges = append(out.edges, e)
	}
	return out
}

// canonical returns the lines of g's JSON Lines export with properties,
// sorted: a description of the graph independent of node ids and record
// order.
func canonical(t testing.TB, g *storeio.Graph) []string {
	t.Helper()
	var b bytes.Buffer
	if _, err := jsonl.WriteStoreWithProps(&b, g); err != nil {
		t.Fatalf("canonical export: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	slices.Sort(lines)
	return lines
}

// order returns the node count of g.
func order(t testing.TB, g *storeio.Graph) uint64 {
	t.Helper()
	n, err := g.Order(context.Background())
	if err != nil {
		t.Fatalf("Order: %v", err)
	}
	return n
}
