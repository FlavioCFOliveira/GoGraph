package cyphergen

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// canon.go — the comparison side of the differential batteries: engine values
// converted to the evaluator's domain, rows compared as bags or in tie-group
// order, and the identities of created entities matched by structure.

// Other is an engine value outside the evaluator's domain (a temporal, a
// point, a duration): its kind and its engine rendering.
type Other struct {
	Kind string
	Text string
}

// PathRef is a path value: its node and relationship identities in order.
type PathRef struct {
	Nodes []uint64
	Rels  []uint64
}

// FromEngine converts an engine value to the evaluator's domain: entities by
// identity, lists and maps element-wise, every value outside the domain as an
// Other.
func FromEngine(v expr.Value) any {
	v = expr.ResolveLazyNodes(v)
	if v == nil || expr.IsNull(v) {
		return nil
	}
	switch x := v.(type) {
	case expr.BoolValue:
		return bool(x)
	case expr.IntegerValue:
		return int64(x)
	case expr.FloatValue:
		return float64(x)
	case expr.StringValue:
		return string(x)
	case expr.ListValue:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = FromEngine(e)
		}
		return out
	case expr.MapValue:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = FromEngine(e)
		}
		return out
	case expr.NodeValue:
		return NodeRef{ID: x.ID}
	case *expr.LazyNodeValue:
		return NodeRef{ID: x.ID()}
	case expr.RelationshipValue:
		return RelRef{ID: x.ID}
	case *expr.LazyRelationshipValue:
		return RelRef{ID: x.ID()}
	case expr.PathValue:
		p := PathRef{}
		for _, n := range x.Nodes {
			p.Nodes = append(p.Nodes, n.ID)
		}
		for _, r := range x.Relationships {
			p.Rels = append(p.Rels, r.ID)
		}
		return p
	}
	return Other{Kind: v.Kind().String(), Text: v.String()}
}

// cellMatch reports whether an engine cell got satisfies an expected cell
// want, which may be an Approx or an Alt.
func cellMatch(want, got any) bool {
	switch w := want.(type) {
	case Approx:
		g, ok := got.(float64)
		if !ok {
			return false
		}
		if math.IsNaN(w.V) || math.IsInf(w.V, 0) {
			return Render(w.V) == Render(g)
		}
		return math.Abs(g-w.V) <= w.Tol
	case Alt:
		return slices.ContainsFunc(w, func(a any) bool { return cellMatch(a, got) })
	}
	return Render(want) == Render(got)
}

// fuzzy reports whether a cell needs cellMatch rather than render equality.
func fuzzy(v any) bool {
	switch v.(type) {
	case Approx, Alt:
		return true
	}
	return false
}

// normalise sorts, in both rows, the elements of every unordered-list column.
func normalise(row []any, unordered []bool) []any {
	if !slices.Contains(unordered, true) {
		return row
	}
	out := slices.Clone(row)
	for j, u := range unordered {
		if !u || j >= len(out) {
			continue
		}
		if l, ok := out[j].([]any); ok {
			l = slices.Clone(l)
			slices.SortFunc(l, func(a, b any) int { return strings.Compare(Render(a), Render(b)) })
			out[j] = l
		}
	}
	return out
}

func rowMatch(want, got []any) bool {
	if len(want) != len(got) {
		return false
	}
	for j := range want {
		if !cellMatch(want[j], got[j]) {
			return false
		}
	}
	return true
}

func renderRow(r []any) string {
	parts := make([]string, len(r))
	for i, c := range r {
		parts[i] = Render(c)
	}
	return strings.Join(parts, " | ")
}

// rowClass is a set of equal rows: one of them and, while a matching is built, how many
// are not matched yet.
type rowClass struct {
	row  []any
	left int
}

// classesOf groups rows by their rendering, in order of appearance.
func classesOf(rows [][]any) []*rowClass {
	at := map[string]*rowClass{}
	var out []*rowClass
	for _, r := range rows {
		k := renderRow(r)
		c := at[k]
		if c == nil {
			c = &rowClass{row: r}
			at[k] = c
			out = append(out, c)
		}
		c.left++
	}
	return out
}

// bagMatch reports whether got can be matched one-to-one into want (every got
// row to a distinct want row it satisfies); with exact, every want row must
// be matched too. Only the columns where a want row has a tolerance or
// alternatives need a search: rows that differ in another column never match, so
// each group of rows equal there is matched on its own.
func bagMatch(want, got [][]any, exact bool) bool {
	if len(got) > len(want) || (exact && len(got) != len(want)) {
		return false
	}
	loose := map[int]bool{} // the columns that need a search
	for _, w := range want {
		for j, c := range w {
			if fuzzy(c) {
				loose[j] = true
			}
		}
	}
	groupBy := func(rows [][]any) map[string][][]any {
		out := map[string][][]any{}
		for _, r := range rows {
			var k strings.Builder
			fmt.Fprint(&k, len(r))
			for j, c := range r {
				if !loose[j] {
					k.WriteString(" | ")
					k.WriteString(Render(c))
				}
			}
			out[k.String()] = append(out[k.String()], r)
		}
		return out
	}
	wantBy := groupBy(want)
	for k, g := range groupBy(got) {
		w := wantBy[k]
		if len(g) > len(w) || len(loose) > 0 && !classMatch(classesOf(w), classesOf(g)) {
			return false
		}
	}
	return true
}

// classMatch reports whether every row of the classes got can be matched to a row of its
// own in the classes want. Equal rows are interchangeable, so it is a flow between the
// classes, found by augmenting paths; each pair of classes is compared once.
func classMatch(want, got []*rowClass) bool {
	edges := make([][]int, len(got)) // the want classes that each got class satisfies
	for g, gc := range got {
		for w, wc := range want {
			if rowMatch(wc.row, gc.row) {
				edges[g] = append(edges[g], w)
			}
		}
	}
	flow := make([]map[int]int, len(want)) // want class -> got class -> rows matched
	for w := range flow {
		flow[w] = map[int]int{}
	}
	// push matches up to n rows of the class g and returns how many it did.
	var push func(g, n int, seen []bool) int
	push = func(g, n int, seen []bool) int {
		for _, w := range edges[g] {
			if m := min(n, want[w].left); m > 0 {
				want[w].left -= m
				flow[w][g] += m
				return m
			}
		}
		for _, w := range edges[g] {
			if seen[w] {
				continue
			}
			seen[w] = true
			for _, other := range slices.Sorted(maps.Keys(flow[w])) {
				if other == g || flow[w][other] == 0 {
					continue
				}
				if m := push(other, min(n, flow[w][other]), seen); m > 0 {
					flow[w][other] -= m
					flow[w][g] += m
					return m
				}
			}
		}
		return 0
	}
	for g, gc := range got {
		for gc.left > 0 {
			m := push(g, gc.left, make([]bool, len(want)))
			if m == 0 {
				return false
			}
			gc.left -= m
		}
	}
	return true
}

// CompareRows compares an engine result (its columns and rows, converted by
// FromEngine) with the evaluator's expected rows: same columns; rows equal as
// a bag, or, for an ordered result, tie group by tie group, with a group cut
// by SKIP or LIMIT matched against every row of that group, and the engine's
// rows in order by the engine's own values of want.Keys. It returns nil on
// a match and a description of the first difference otherwise.
func CompareRows(want *Rows, gotCols []string, got [][]any) error {
	if !slices.Equal(want.Columns, gotCols) {
		return fmt.Errorf("columns: engine %q, evaluator %q", gotCols, want.Columns)
	}
	norm := func(rows [][]any) [][]any {
		if rows == nil {
			return nil // a nil Head or Tail means "not cut"
		}
		out := make([][]any, len(rows))
		for i, r := range rows {
			out[i] = normalise(r, want.UnorderedList)
		}
		return out
	}
	gotN, wantN := norm(got), norm(want.Data)
	if len(gotN) != len(wantN) {
		return fmt.Errorf("row count: engine %d, evaluator %d%s", len(gotN), len(wantN), diffHint(wantN, gotN))
	}
	if !want.Ordered {
		if !bagMatch(wantN, gotN, true) {
			return fmt.Errorf("rows differ as a bag%s", diffHint(wantN, gotN))
		}
		return nil
	}
	if i := outOfOrder(got, want.Keys); i > 0 {
		return fmt.Errorf("engine rows %d and %d are not in the order of their own sort keys%s", i-1, i, diffHint(wantN, gotN))
	}
	head, tail := norm(want.Head), norm(want.Tail)
	for start := 0; start < len(wantN); {
		end := start
		for end < len(wantN) && want.Ties[end] == want.Ties[start] {
			end++
		}
		pool, exact := wantN[start:end], true
		switch {
		case start == 0 && head != nil:
			pool, exact = head, false
		case end == len(wantN) && tail != nil:
			pool, exact = tail, false
		}
		if !bagMatch(pool, gotN[start:end], exact) {
			return fmt.Errorf("ordered rows %d..%d differ%s", start, end-1, diffHint(wantN[start:end], gotN[start:end]))
		}
		start = end
	}
	return nil
}

// outOfOrder returns the first row that keys put before the row preceding it,
// or 0 when the rows are in order.
func outOfOrder(rows [][]any, keys []SortKey) int {
	for i := 1; i < len(rows); i++ {
		for _, k := range keys {
			c := order(rows[i-1][k.Col], rows[i][k.Col])
			if k.Desc {
				c = -c
			}
			if c > 0 {
				return i
			}
			if c < 0 {
				break
			}
		}
	}
	return 0
}

// diffHint renders a few rows of each side for a failure message.
func diffHint(want, got [][]any) string {
	const show = 8
	var b strings.Builder
	b.WriteString("\n  evaluator:")
	for i, r := range want {
		if i == show {
			fmt.Fprintf(&b, "\n    … %d more", len(want)-show)
			break
		}
		b.WriteString("\n    ")
		b.WriteString(renderRow(r))
	}
	b.WriteString("\n  engine:")
	for i, r := range got {
		if i == show {
			fmt.Fprintf(&b, "\n    … %d more", len(got)-show)
			break
		}
		b.WriteString("\n    ")
		b.WriteString(renderRow(r))
	}
	return b.String()
}

// EntitySig renders an entity's token (its labels, ascending, or its
// relationship type) and properties canonically: two entities have the same
// signature exactly when their tokens are equal and their properties are the
// same stored values. It is the Sig of a CreatedNode or CreatedRel.
func EntitySig(tokens []string, props map[string]value.PropertyValue) string {
	var b strings.Builder
	sorted := slices.Sorted(slices.Values(tokens))
	b.WriteString(strings.Join(sorted, ":"))
	b.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(props)) {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%q:%v=%s", k, props[k].Kind(), Render(fromProp(props[k])))
	}
	b.WriteByte('}')
	return b.String()
}

// CreatedNode is a node a statement created, for MatchCreated: its identity
// and content signature (EntitySig).
type CreatedNode struct {
	ID  uint64
	Sig string
}

// CreatedRel is a relationship a statement created, for MatchCreated: its
// identity, endpoints and content signature (EntitySig).
type CreatedRel struct {
	ID       uint64
	Src, Dst uint64
	Sig      string
}

// MatchCreated finds a bijection from the entities one side created (a) to
// those the other side created (b) that preserves signatures and maps every
// relationship endpoint: an endpoint that is not a created node must be the
// same identity on both sides. It returns the node and relationship maps
// (a identity to b identity) and false when no bijection exists.
//
// Node signatures are refined with each node's incident created
// relationships (direction, signature, and the other end when it is an
// existing node), and every placement of a node is checked against the
// relationships to nodes already placed, so a node with any distinguishing
// connection is placed without search; only nodes that are interchangeable
// so far are tried in turn. Relationships with the same signature and mapped
// endpoints are interchangeable, so they are assigned greedily.
func MatchCreated(aNodes, bNodes []CreatedNode, aRels, bRels []CreatedRel) (map[uint64]uint64, map[uint64]uint64, bool) {
	if len(aNodes) != len(bNodes) || len(aRels) != len(bRels) {
		return nil, nil, false
	}
	a, b := newMatchSide(aNodes, aRels), newMatchSide(bNodes, bRels)
	byRefined := map[string][]uint64{}
	for _, n := range bNodes {
		byRefined[b.refined[n.ID]] = append(byRefined[b.refined[n.ID]], n.ID)
	}
	nodeMap := make(map[uint64]uint64, len(aNodes))
	usedB := map[uint64]bool{}
	// consistent reports whether placing x (a side) on y (b side) agrees, for
	// every relationship of x whose other end is existing or already placed,
	// with the relationships of y.
	consistent := func(x, y uint64) bool {
		for k, c := range a.counts[x] {
			other := k.other
			if a.created[other] {
				mapped, placed := nodeMap[other]
				if !placed {
					continue
				}
				other = mapped
			}
			if b.counts[y][adjKey{out: k.out, sig: k.sig, other: other}] != c {
				return false
			}
		}
		return true
	}
	var assign func(i int) bool
	assign = func(i int) bool {
		if i == len(aNodes) {
			return true
		}
		x := aNodes[i].ID
		for _, y := range byRefined[a.refined[x]] {
			if usedB[y] || !consistent(x, y) {
				continue
			}
			usedB[y], nodeMap[x] = true, y
			if assign(i + 1) {
				return true
			}
			delete(usedB, y)
			delete(nodeMap, x)
		}
		return false
	}
	if !assign(0) {
		return nil, nil, false
	}
	mapEnd := func(id uint64) uint64 {
		if m, ok := nodeMap[id]; ok {
			return m
		}
		return id
	}
	pool := map[string][]uint64{}
	relKey := func(sig string, src, dst uint64) string {
		return fmt.Sprintf("%d>%d:%s", src, dst, sig)
	}
	for _, r := range bRels {
		k := relKey(r.Sig, r.Src, r.Dst)
		pool[k] = append(pool[k], r.ID)
	}
	relMap := make(map[uint64]uint64, len(aRels))
	for _, r := range aRels {
		k := relKey(r.Sig, mapEnd(r.Src), mapEnd(r.Dst))
		if len(pool[k]) == 0 {
			return nil, nil, false
		}
		relMap[r.ID] = pool[k][0]
		pool[k] = pool[k][1:]
	}
	return nodeMap, relMap, true
}

// adjKey is one kind of relationship of a created node: its direction, its
// signature, and its other end.
type adjKey struct {
	sig   string
	other uint64
	out   bool
}

// matchSide indexes one side's created entities for MatchCreated.
type matchSide struct {
	created map[uint64]bool
	counts  map[uint64]map[adjKey]int // per created node
	refined map[uint64]string
}

func newMatchSide(nodes []CreatedNode, rels []CreatedRel) *matchSide {
	m := &matchSide{created: map[uint64]bool{}, counts: map[uint64]map[adjKey]int{}, refined: map[uint64]string{}}
	for _, n := range nodes {
		m.created[n.ID] = true
		m.counts[n.ID] = map[adjKey]int{}
	}
	for _, r := range rels {
		if m.created[r.Src] {
			m.counts[r.Src][adjKey{out: true, sig: r.Sig, other: r.Dst}]++
		}
		if m.created[r.Dst] {
			m.counts[r.Dst][adjKey{out: false, sig: r.Sig, other: r.Src}]++
		}
	}
	for _, n := range nodes {
		parts := make([]string, 0, len(m.counts[n.ID]))
		for k, c := range m.counts[n.ID] {
			end := "new"
			if !m.created[k.other] {
				end = fmt.Sprintf("old%d", k.other)
			}
			parts = append(parts, fmt.Sprintf("%v|%s|%s|%d", k.out, k.sig, end, c))
		}
		slices.Sort(parts)
		m.refined[n.ID] = n.Sig + "\x00" + strings.Join(parts, "\x00")
	}
	return m
}
