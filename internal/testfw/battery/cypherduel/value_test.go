package cypherduel_test

import (
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// The graph and the values of the reference. A value is nil, int64, bool, string, float64
// (an average), date, *node, *rel, path, []any (a list) or bag (a list whose order the
// language leaves open).

type (
	node struct {
		id     int
		labels map[string]bool
		props  map[string]any
		gone   bool
	}
	rel struct {
		id    int
		typ   string
		a, b  *node
		props map[string]any
		gone  bool
	}
	path struct {
		ns []*node
		rs []*rel
	}
	bag  []any
	date int64 // days since 2020-01-01
	row  map[string]any
)

type graph struct {
	ns   []*node
	rs   []*rel
	next int
	// wide graphs are not printed.
	wide bool
	// dup is set once two nodes held one value under the UNIQUE constraint, if only for a moment.
	dup bool
}

func (g *graph) clone() *graph {
	c := &graph{next: g.next, wide: g.wide, ns: make([]*node, len(g.ns)), rs: make([]*rel, len(g.rs))}
	at := make(map[*node]*node, len(g.ns))
	for i, n := range g.ns {
		c.ns[i] = &node{id: n.id, labels: maps.Clone(n.labels), props: maps.Clone(n.props)}
		at[n] = c.ns[i]
	}
	for i, r := range g.rs {
		c.rs[i] = &rel{id: r.id, typ: r.typ, a: at[r.a], b: at[r.b], props: maps.Clone(r.props)}
	}
	return c
}

func (g *graph) addNode(labels []string, props map[string]any) *node {
	g.next++
	n := &node{id: g.next, labels: map[string]bool{}, props: withoutNulls(props)}
	for _, l := range labels {
		n.labels[l] = true
	}
	g.ns = append(g.ns, n)
	g.checkUnique(n)
	return n
}

func (g *graph) addRel(a *node, typ string, b *node, props map[string]any) *rel {
	g.next++
	r := &rel{id: g.next, typ: typ, a: a, b: b, props: withoutNulls(props)}
	g.rs = append(g.rs, r)
	return r
}

func withoutNulls(props map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range props {
		if v != nil {
			out[k] = v
		}
	}
	return out
}

// Every graph has a UNIQUE constraint on the property u of the label A.
const (
	uniqueLabel = "A"
	uniqueKey   = "u"
)

func (g *graph) checkUnique(n *node) {
	u := n.props[uniqueKey]
	if g.wide || u == nil || !n.labels[uniqueLabel] || n.gone {
		return
	}
	for _, o := range g.ns {
		if o != n && !o.gone && o.labels[uniqueLabel] && o.props[uniqueKey] == u {
			g.dup = true
		}
	}
}

func (g *graph) violates() bool {
	seen := map[any]bool{}
	for _, n := range g.ns {
		if u := n.props[uniqueKey]; u != nil && !n.gone && n.labels[uniqueLabel] {
			if seen[u] {
				return true
			}
			seen[u] = true
		}
	}
	return false
}

// set writes a property of a node or a relationship; one that is deleted, and null, take nothing.
func (g *graph) set(v any, k string, x any) {
	var props map[string]any
	switch e := v.(type) {
	case *node:
		if e.gone {
			return
		}
		props = e.props
	case *rel:
		if e.gone {
			return
		}
		props = e.props
	default:
		return
	}
	if x == nil {
		delete(props, k)
		return
	}
	props[k] = x
	if n, ok := v.(*node); ok {
		g.checkUnique(n)
	}
}

// text returns the statement that creates g.
func (g *graph) text() string {
	if g.wide && len(g.ns) > 40 {
		return fmt.Sprintf("(a graph of %d nodes and %d relationships: run the seed again)", len(g.ns), len(g.rs))
	}
	if len(g.ns) == 0 {
		return "(an empty graph)"
	}
	parts := make([]string, 0, len(g.ns)+len(g.rs))
	for _, n := range g.ns {
		s := "(x" + strconv.Itoa(n.id)
		for _, l := range slices.Sorted(maps.Keys(n.labels)) {
			s += ":" + l
		}
		parts = append(parts, s+" "+propsText(n.props)+")")
	}
	for _, r := range g.rs {
		parts = append(parts, fmt.Sprintf("(x%d)-[:%s %s]->(x%d)", r.a.id, r.typ, propsText(r.props), r.b.id))
	}
	return "CREATE " + strings.Join(parts, ", ")
}

func propsText(props map[string]any) string {
	parts := make([]string, 0, len(props))
	for _, k := range slices.Sorted(maps.Keys(props)) {
		parts = append(parts, k+": "+literal(props[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func literal(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return "'" + x + "'"
	case date:
		return "date('" + dateText(x) + "')"
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = literal(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	return fmt.Sprint(v)
}

func dateText(d date) string {
	return time.Date(2020, 1, 1+int(d), 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
}

// key is the identity of a value, for DISTINCT, grouping and equality of lists.
func key(v any) string {
	switch x := v.(type) {
	case *node:
		return "n" + strconv.Itoa(x.id)
	case *rel:
		return "r" + strconv.Itoa(x.id)
	case path:
		s := "p"
		for _, n := range x.ns {
			s += "," + strconv.Itoa(n.id)
		}
		for _, r := range x.rs {
			s += ";" + strconv.Itoa(r.id)
		}
		return s
	case []any:
		s := "["
		for _, e := range x {
			s += key(e) + ","
		}
		return s + "]"
	case bag:
		ks := make([]string, len(x))
		for i, e := range x {
			ks[i] = key(e)
		}
		slices.Sort(ks)
		return "bag" + strings.Join(ks, ",")
	}
	if f, ok := v.(float64); ok && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
		v = int64(f) // 1 and 1.0 are one value for DISTINCT, grouping and UNION
	}
	return fmt.Sprintf("%T%v", v, v)
}

// canon is the form of a value that is compared with the engine's ([canonOf]). An entity is
// its content, as the ids are the engine's to choose; the property i tells entities apart.
func canon(v any) string {
	switch x := v.(type) {
	case *node:
		if x.gone {
			return nodeText(nil, nil)
		}
		return nodeText(slices.Collect(maps.Keys(x.labels)), canonProps(x.props))
	case *rel:
		if x.gone {
			return "R" + x.typ + "{}"
		}
		return "R" + x.typ + propsOf(canonProps(x.props))
	case path:
		s := "P"
		for _, n := range x.ns {
			s += canon(n)
		}
		for _, r := range x.rs {
			s += canon(r)
		}
		return s
	case []any:
		return listText(x, false)
	case bag:
		return listText(x, true)
	case date:
		return dateText(x)
	case float64:
		return strconv.FormatFloat(x, 'g', 9, 64)
	case string:
		return textOf(x)
	case nil:
		return "null"
	}
	return fmt.Sprint(v)
}

// textOf is the canonical form of a string: a long one is its beginning, length and hash.
func textOf(s string) string {
	if len(s) <= 40 {
		return "'" + s + "'"
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(s)) // it never fails
	return fmt.Sprintf("'%s…' of %d bytes, hash %x", s[:8], len(s), h.Sum64())
}

func listText(x []any, sorted bool) string {
	s := make([]string, len(x))
	for i, e := range x {
		s[i] = canon(e)
	}
	if sorted {
		slices.Sort(s)
	}
	return "[" + strings.Join(s, ",") + "]"
}

func canonProps(props map[string]any) map[string]string {
	out := make(map[string]string, len(props))
	for k, v := range props {
		out[k] = canon(v)
	}
	return out
}

func nodeText(labels []string, props map[string]string) string {
	slices.Sort(labels)
	return "N" + fmt.Sprint(labels) + propsOf(props)
}

func propsOf(props map[string]string) string {
	parts := make([]string, 0, len(props))
	for _, k := range slices.Sorted(maps.Keys(props)) {
		parts = append(parts, k+":"+props[k])
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// canonOf is [canon] of a value of the engine. unordered says that v is a list whose order
// the language leaves open.
func canonOf(v expr.Value, unordered bool) string {
	props := func(m expr.MapValue) map[string]string {
		out := make(map[string]string, len(m))
		for k, e := range m {
			out[k] = canonOf(e, false)
		}
		return out
	}
	switch x := v.(type) {
	case expr.NodeValue:
		return nodeText(slices.Clone(x.Labels), props(x.Properties))
	case expr.RelationshipValue:
		return "R" + x.Type + propsOf(props(x.Properties))
	case expr.PathValue:
		s := "P"
		for i := range x.Nodes {
			s += canonOf(x.Nodes[i], false)
		}
		for i := range x.Relationships {
			s += canonOf(x.Relationships[i], false)
		}
		return s
	case expr.ListValue:
		s := make([]string, len(x))
		for i, e := range x {
			s[i] = canonOf(e, false)
		}
		if unordered {
			slices.Sort(s)
		}
		return "[" + strings.Join(s, ",") + "]"
	case expr.FloatValue:
		return strconv.FormatFloat(float64(x), 'g', 9, 64)
	case expr.IntegerValue:
		return strconv.FormatInt(int64(x), 10)
	case expr.BoolValue:
		return strconv.FormatBool(bool(x))
	case expr.StringValue:
		return textOf(string(x))
	}
	if v == nil || expr.IsNull(v) {
		return "null"
	}
	return v.String()
}

// state is the content of g: its nodes, and its relationships with their ends.
func (g *graph) state() string {
	out := make([]string, 0, len(g.ns)+len(g.rs))
	for _, n := range g.ns {
		if !n.gone {
			out = append(out, canon(n))
		}
	}
	for _, r := range g.rs {
		if !r.gone {
			out = append(out, canon(r.a)+canon(r)+canon(r.b))
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}
