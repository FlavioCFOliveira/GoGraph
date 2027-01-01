package model

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// maxReported bounds the differences AssertEqual lists.
const maxReported = 20

// maxValueText bounds the text of one side of a reported difference.
const maxValueText = 300

// absent renders the missing side of a difference.
const absent = "<absent>"

// AssertEqual reads g at snap through every read surface the duel covers and
// reports, through t.Errorf, the differences from model version version of m;
// it returns true when there is none. snap is a snapshot of g the caller
// opened (paged.Graph.BeginRead) and releases.
//
// The surfaces are: the snapshot's node and relationship counts (Order,
// Size); a node scan and a relationship scan (kernel NodeCursor and
// RelCursor, properties through PropertyCursor) and a point read of every
// node and relationship id either side holds; the user key of every node
// (ReadView.NodeKeyOf); a LabelScanCursor scan of every label and
// relationship type; the outgoing and incoming relationships of every node
// (ReadView.RelsFrom, ReadView.RelsTo) and the out-neighbours of every keyed
// node (ReadView.Neighbours); the count store per label, per relationship type
// and in total (a declined count, D24, is not compared); and, for every
// property index the model declares, an equality seek (IndexSeekCursor) of
// every value the model holds under it. Each difference names the entity —
// "node 12", "rel 7", "label \"L\" node 3", "seek \"idx2\" i:5 node 9" — with
// the model's and the engine's value; at most 20 are listed.
func AssertEqual[N comparable, W any](ctx context.Context, t testing.TB, m *Graph[N, W], version uint64, g *paged.Graph[N, W], snap *paged.Snapshot) bool {
	t.Helper()
	v, ok := m.At(version)
	if !ok {
		t.Errorf("model: AssertEqual: version %d does not exist (newest %d)", version, m.Version())
		return false
	}
	diffs, err := diff(ctx, v, g, snap)
	if err != nil {
		t.Errorf("model: AssertEqual at version %d: engine read failed: %v", version, err)
		return false
	}
	if len(diffs) == 0 {
		return true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "model: version %d differs from the engine at snapshot ts %d in %d entries", version, snap.StartTS(), len(diffs))
	if len(diffs) > maxReported {
		fmt.Fprintf(&b, " (first %d)", maxReported)
	}
	b.WriteString(":")
	for _, d := range diffs[:min(len(diffs), maxReported)] {
		b.WriteString("\n  ")
		b.WriteString(d)
	}
	t.Errorf("%s", b.String())
	return false
}

// lines maps the key of one observation (an entity and the surface that saw
// it) to its rendered value.
type lines map[string]string

// add records key → val; a key added twice is marked, so a duplicate
// observation differs from the other side.
func (l lines) add(key, val string) {
	if old, dup := l[key]; dup {
		val = old + " (observed twice: " + val + ")"
	}
	l[key] = val
}

// diff returns the rendered differences between v and g at snap, in key
// order.
func diff[N comparable, W any](ctx context.Context, v *View[N, W], g *paged.Graph[N, W], snap *paged.Snapshot) ([]string, error) {
	rv, ok := g.PagedView(snap).(*paged.ReadView[N, W])
	if !ok || rv == nil {
		return nil, errors.New("snapshot has no paged read view")
	}
	d := &duel[N, W]{v: v, g: g, rv: rv, s: rv.Snapshot(), k: g.Kernel(), want: lines{}, got: lines{}}
	if err := d.run(ctx); err != nil {
		return nil, err
	}
	var out []string
	for _, key := range slices.Sorted(maps.Keys(d.union())) {
		w, wok := d.want[key]
		e, eok := d.got[key]
		if wok && eok && w == e {
			continue
		}
		if !wok {
			w = absent
		}
		if !eok {
			e = absent
		}
		out = append(out, fmt.Sprintf("%s: model %s | engine %s", key, clip(w), clip(e)))
	}
	return out, nil
}

// clip bounds s to maxValueText bytes for display.
func clip(s string) string {
	if len(s) <= maxValueText {
		return s
	}
	return s[:maxValueText] + "…"
}

// duel holds one comparison: the model view rendered into want, the engine
// read into got.
type duel[N comparable, W any] struct {
	v         *View[N, W]
	g         *paged.Graph[N, W]
	rv        *paged.ReadView[N, W]
	s         mvcc.Snapshot
	k         *kernel.Kernel
	want, got lines
	names     map[record.TokenKind]map[uint32]string
}

// union returns every key either side observed.
func (d *duel[N, W]) union() map[string]struct{} {
	u := make(map[string]struct{}, len(d.want)+len(d.got))
	for k := range d.want {
		u[k] = struct{}{}
	}
	for k := range d.got {
		u[k] = struct{}{}
	}
	return u
}

// run renders both sides.
func (d *duel[N, W]) run(ctx context.Context) error {
	d.modelSide()
	steps := []func(context.Context) error{d.engineCounts, d.engineNodes, d.engineRels, d.engineTokenScans, d.engineAdjacency, d.engineCountStore, d.engineSeeks}
	for _, step := range steps {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return d.rv.Err()
}

// ── rendering shared by both sides ──────────────────────────────────────────

func nodeKey(id uint64) string    { return "node " + strconv.FormatUint(id, 10) }
func getNodeKey(id uint64) string { return "get node " + strconv.FormatUint(id, 10) }
func relKey(id uint64) string     { return "rel " + strconv.FormatUint(id, 10) }
func getRelKey(id uint64) string  { return "get rel " + strconv.FormatUint(id, 10) }
func labelKey(l string, id uint64) string {
	return "label " + strconv.Quote(l) + " node " + strconv.FormatUint(id, 10)
}
func typeKey(t string, id uint64) string {
	return "type " + strconv.Quote(t) + " rel " + strconv.FormatUint(id, 10)
}
func outKey(n, r uint64) string {
	return "out node " + strconv.FormatUint(n, 10) + " rel " + strconv.FormatUint(r, 10)
}
func inKey(n, r uint64) string {
	return "in node " + strconv.FormatUint(n, 10) + " rel " + strconv.FormatUint(r, 10)
}
func nbrKey(src, dst, w any) string {
	return fmt.Sprintf("neighbour key %#v -> key %#v w=%v", src, dst, w)
}
func adjVal(other uint64, typ string) string {
	return "node " + strconv.FormatUint(other, 10) + " :" + strconv.Quote(typ)
}

func countNodesKey(l string) string { return "count nodes :" + l }
func countRelsKey(t string) string  { return "count rels :" + t }

// anyToken is the count key suffix of the all-labels and all-types counts.
const anyToken = "*"

func seekKey(idx string, v value.PropertyValue) string {
	return "seek " + strconv.Quote(idx) + " " + formatValue(v)
}

func nodeVal[N comparable](key N, hasKey bool, labels []string, props map[string]value.PropertyValue) string {
	k := "-"
	if hasKey {
		k = fmt.Sprintf("%#v", key)
	}
	return "key=" + k + " labels=" + formatLabels(labels) + " props=" + formatProps(props)
}

func relVal(src, dst uint64, typ, w string, props map[string]value.PropertyValue) string {
	return strconv.FormatUint(src, 10) + "-[:" + strconv.Quote(typ) + " w=" + w + "]->" + strconv.FormatUint(dst, 10) + " props=" + formatProps(props)
}

// ── model side ──────────────────────────────────────────────────────────────

// modelSide renders the model view into want. Counts and seeks are rendered
// by the engine steps, which know which counts the engine declined.
func (d *duel[N, W]) modelSide() {
	st := d.v.st
	weighted := d.g.WeightCodec() != nil
	d.want.add("order", strconv.Itoa(len(st.nodes)))
	d.want.add("size", strconv.Itoa(len(st.rels)))
	for id, n := range st.nodes {
		labels := slices.Collect(maps.Keys(n.labels))
		val := nodeVal(n.key, n.hasKey, labels, n.props)
		d.want.add(nodeKey(id), val)
		d.want.add(getNodeKey(id), val)
		for _, l := range labels {
			d.want.add(labelKey(l, id), "carried")
		}
	}
	nbr := map[string]int{}
	for id, r := range st.rels {
		w := "-"
		if weighted {
			w = fmt.Sprint(r.w)
		}
		val := relVal(r.src, r.dst, r.typ, w, r.props)
		d.want.add(relKey(id), val)
		d.want.add(getRelKey(id), val)
		d.want.add(typeKey(r.typ, id), "typed")
		d.want.add(outKey(r.src, id), adjVal(r.dst, r.typ))
		d.want.add(inKey(r.dst, id), adjVal(r.src, r.typ))
		// A defective model may hold a relationship whose endpoint is gone; its
		// lines then differ from the engine instead of crashing the duel.
		if s, dn := st.nodes[r.src], st.nodes[r.dst]; s != nil && dn != nil && s.hasKey && dn.hasKey {
			nbr[nbrKey(s.key, dn.key, w)]++
		}
	}
	for k, c := range nbr {
		d.want.add(k, strconv.Itoa(c))
	}
}

// modelNodeCount returns the model's number of nodes carrying label, or of
// all nodes for anyToken.
func (d *duel[N, W]) modelNodeCount(label string) int {
	if label == anyToken {
		return len(d.v.st.nodes)
	}
	c := 0
	for _, n := range d.v.st.nodes {
		if _, ok := n.labels[label]; ok {
			c++
		}
	}
	return c
}

// modelRelCount returns the model's number of relationships of type typ, or
// of all relationships for anyToken.
func (d *duel[N, W]) modelRelCount(typ string) int {
	if typ == anyToken {
		return len(d.v.st.rels)
	}
	c := 0
	for _, r := range d.v.st.rels {
		if r.typ == typ {
			c++
		}
	}
	return c
}

// ── engine side ─────────────────────────────────────────────────────────────

// name resolves token id of kind to its name, caching it.
func (d *duel[N, W]) name(ctx context.Context, kind record.TokenKind, id uint32) (string, error) {
	if d.names == nil {
		d.names = map[record.TokenKind]map[uint32]string{}
	}
	m := d.names[kind]
	if m == nil {
		m = map[uint32]string{}
		d.names[kind] = m
	}
	if n, ok := m[id]; ok {
		return n, nil
	}
	n, ok, err := d.g.Tokens().Resolve(ctx, kind, id)
	if err != nil {
		return "", fmt.Errorf("resolve %v token %d: %w", kind, id, err)
	}
	if !ok {
		return "", fmt.Errorf("%v token %d has no name", kind, id)
	}
	m[id] = n
	return n, nil
}

// tokens returns every token of kind the engine holds.
func (d *duel[N, W]) tokens(ctx context.Context, kind record.TokenKind) ([]record.Token, error) {
	var out []record.Token
	for tok, err := range d.g.Tokens().All(ctx, kind) {
		if err != nil {
			return nil, fmt.Errorf("list %v tokens: %w", kind, err)
		}
		out = append(out, tok)
	}
	return out, nil
}

// lookup returns the id of token name of kind, and false when the engine has
// no such token.
func (d *duel[N, W]) lookup(ctx context.Context, kind record.TokenKind, name string) (uint32, bool, error) {
	id, ok, err := d.g.Tokens().Lookup(ctx, kind, name)
	if err != nil {
		return 0, false, fmt.Errorf("look up %v token %q: %w", kind, name, err)
	}
	return id, ok, nil
}

// engineCounts reads Order and Size at the snapshot.
func (d *duel[N, W]) engineCounts(ctx context.Context) error {
	o, err := d.rv.Order(ctx)
	if err != nil {
		return fmt.Errorf("Order: %w", err)
	}
	s, err := d.rv.Size(ctx)
	if err != nil {
		return fmt.Errorf("Size: %w", err)
	}
	d.got.add("order", strconv.FormatUint(o, 10))
	d.got.add("size", strconv.FormatUint(s, 10))
	return nil
}

// readProps reads the properties pc is positioned on.
func (d *duel[N, W]) readProps(ctx context.Context, pc *kernel.PropertyCursor) (map[string]value.PropertyValue, error) {
	props := map[string]value.PropertyValue{}
	for pc.Next() {
		k, err := d.name(ctx, record.TokenPropKey, pc.Key())
		if err != nil {
			return nil, err
		}
		v, err := pc.Value()
		if err != nil {
			return nil, fmt.Errorf("property %q value: %w", k, err)
		}
		if _, dup := props[k]; dup {
			k += " (duplicate key)"
		}
		props[k] = v
	}
	return props, pc.Err()
}

// nodeLabels reads the labels of the node nc is positioned on.
func (d *duel[N, W]) nodeLabels(ctx context.Context, nc *kernel.NodeCursor) ([]string, error) {
	ids, err := nc.Labels(nil)
	if err != nil {
		return nil, fmt.Errorf("labels of node %d: %w", nc.ID(), err)
	}
	out := make([]string, len(ids))
	for i, l := range ids {
		if out[i], err = d.name(ctx, record.TokenLabel, l); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// derivedKey reports whether key is one that the engine derives for a node without a stored key. The
// model has no key for such a node, because the key holds the identity of the store.
func derivedKey[N comparable](key N) bool {
	k, isString := any(key).(string)
	if !isString {
		return false
	}
	_, derived := synthkey.ParseDerived(k)
	return derived
}

// nodeKeyOf reads the stored user key of node id. A derived one must name the node, and counts as none.
func (d *duel[N, W]) nodeKeyOf(ctx context.Context, id uint64) (N, bool, error) {
	k, ok, err := d.rv.NodeKeyOf(ctx, graph.NodeID(id))
	if err != nil {
		return k, false, fmt.Errorf("NodeKeyOf(%d): %w", id, err)
	}
	if ok && derivedKey(k) {
		if back, found, err := d.rv.NodeIDOf(ctx, k); err != nil || !found || uint64(back) != id {
			return k, false, fmt.Errorf("NodeIDOf(%v), the derived key of node %d, = %d, %v, %v", k, id, back, found, err) //nolint:errorlint // err is nil when only the answer is wrong
		}
		return k, false, nil
	}
	return k, ok, nil
}

// engineNodes reads every node by a scan, then every node id either side
// holds by a point read.
func (d *duel[N, W]) engineNodes(ctx context.Context) error {
	nc := d.k.NodeCursor()
	defer nc.Close()
	pc := d.k.PropertyCursor()
	defer pc.Close()
	ids := map[uint64]struct{}{}
	nc.Scan(ctx, d.s, 0, 0)
	for nc.Next() {
		id := nc.ID()
		ids[id] = struct{}{}
		labels, err := d.nodeLabels(ctx, nc)
		if err != nil {
			return err
		}
		if err := nc.Properties(pc); err != nil {
			return fmt.Errorf("properties of node %d: %w", id, err)
		}
		props, err := d.readProps(ctx, pc)
		if err != nil {
			return fmt.Errorf("properties of node %d: %w", id, err)
		}
		key, hasKey, err := d.nodeKeyOf(ctx, id)
		if err != nil {
			return err
		}
		d.got.add(nodeKey(id), nodeVal(key, hasKey, labels, props))
	}
	if err := nc.Err(); err != nil {
		return fmt.Errorf("node scan: %w", err)
	}
	for id := range d.v.st.nodes {
		ids[id] = struct{}{}
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		ok, err := nc.Single(ctx, d.s, id)
		if err != nil {
			return fmt.Errorf("NodeCursor.Single(%d): %w", id, err)
		}
		if !ok {
			continue
		}
		labels, err := d.nodeLabels(ctx, nc)
		if err != nil {
			return err
		}
		ok, err = pc.InitNode(ctx, d.s, id)
		if err != nil {
			return fmt.Errorf("PropertyCursor.InitNode(%d): %w", id, err)
		}
		if !ok {
			return fmt.Errorf("PropertyCursor.InitNode(%d) found no node after NodeCursor.Single found it", id)
		}
		props, err := d.readProps(ctx, pc)
		if err != nil {
			return fmt.Errorf("properties of node %d: %w", id, err)
		}
		key, hasKey, err := d.nodeKeyOf(ctx, id)
		if err != nil {
			return err
		}
		d.got.add(getNodeKey(id), nodeVal(key, hasKey, labels, props))
	}
	return nil
}

// relLine renders the relationship rc is positioned on, with its properties
// read through pc.
func (d *duel[N, W]) relLine(ctx context.Context, rc *kernel.RelCursor, pc *kernel.PropertyCursor) (string, error) {
	id := rc.ID()
	typ, err := d.name(ctx, record.TokenRelType, rc.Type())
	if err != nil {
		return "", err
	}
	w := "-"
	if wc := d.g.WeightCodec(); wc != nil {
		x, _, err := wc.Decode(rc.Weight())
		if err != nil {
			return "", fmt.Errorf("weight of rel %d: %w", id, err)
		}
		w = fmt.Sprint(x)
	}
	if err := rc.Properties(pc); err != nil {
		return "", fmt.Errorf("properties of rel %d: %w", id, err)
	}
	props, err := d.readProps(ctx, pc)
	if err != nil {
		return "", fmt.Errorf("properties of rel %d: %w", id, err)
	}
	return relVal(rc.Source(), rc.Target(), typ, w, props), nil
}

// engineRels reads every relationship by a scan, then every relationship id
// either side holds by a point read.
func (d *duel[N, W]) engineRels(ctx context.Context) error {
	rc := d.k.RelCursor()
	defer rc.Close()
	pc := d.k.PropertyCursor()
	defer pc.Close()
	ids := map[uint64]struct{}{}
	rc.Scan(ctx, d.s, 0, 0)
	for rc.Next() {
		ids[rc.ID()] = struct{}{}
		line, err := d.relLine(ctx, rc, pc)
		if err != nil {
			return err
		}
		d.got.add(relKey(rc.ID()), line)
	}
	if err := rc.Err(); err != nil {
		return fmt.Errorf("relationship scan: %w", err)
	}
	for id := range d.v.st.rels {
		ids[id] = struct{}{}
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		ok, err := rc.Single(ctx, d.s, id)
		if err != nil {
			return fmt.Errorf("RelCursor.Single(%d): %w", id, err)
		}
		if !ok {
			continue
		}
		line, err := d.relLine(ctx, rc, pc)
		if err != nil {
			return err
		}
		d.got.add(getRelKey(id), line)
	}
	return nil
}

// engineTokenScans scans every label and relationship type token.
func (d *duel[N, W]) engineTokenScans(ctx context.Context) error {
	lc := d.k.LabelScanCursor()
	defer lc.Close()
	labels, err := d.tokens(ctx, record.TokenLabel)
	if err != nil {
		return err
	}
	for _, tok := range labels {
		lc.InitLabel(ctx, d.s, tok.ID, 0, 0)
		for lc.Next() {
			d.got.add(labelKey(tok.Name, lc.ID()), "carried")
		}
		if err := lc.Err(); err != nil {
			return fmt.Errorf("label scan %q: %w", tok.Name, err)
		}
	}
	types, err := d.tokens(ctx, record.TokenRelType)
	if err != nil {
		return err
	}
	for _, tok := range types {
		lc.InitRelType(ctx, d.s, tok.ID, 0, 0)
		for lc.Next() {
			d.got.add(typeKey(tok.Name, lc.ID()), "typed")
		}
		if err := lc.Err(); err != nil {
			return fmt.Errorf("relationship type scan %q: %w", tok.Name, err)
		}
	}
	return nil
}

// engineAdjacency reads the outgoing and incoming relationships of every node
// either side holds, and the out-neighbours of every keyed model node.
func (d *duel[N, W]) engineAdjacency(ctx context.Context) error {
	ids := map[uint64]struct{}{}
	for id := range d.v.st.nodes {
		ids[id] = struct{}{}
	}
	for k := range d.got {
		if id, ok := strings.CutPrefix(k, "node "); ok {
			n, err := strconv.ParseUint(id, 10, 64)
			if err == nil {
				ids[n] = struct{}{}
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		out, err := d.rv.RelsFrom(ctx, graph.NodeID(id))
		if err != nil {
			return fmt.Errorf("RelsFrom(%d): %w", id, err)
		}
		for _, r := range out {
			d.got.add(outKey(id, r.Handle), adjVal(uint64(r.Target), r.Type))
		}
		in, err := d.rv.RelsTo(ctx, graph.NodeID(id))
		if err != nil {
			return fmt.Errorf("RelsTo(%d): %w", id, err)
		}
		for _, r := range in {
			d.got.add(inKey(id, r.Handle), adjVal(uint64(r.Source), r.Type))
		}
	}
	nbr := map[string]int{}
	for _, id := range sortedKeys(d.v.st.nodes) {
		n := d.v.st.nodes[id]
		if !n.hasKey {
			continue
		}
		for dst, w := range d.rv.Neighbours(ctx, n.key) {
			if derivedKey(dst) {
				continue
			}
			ws := "-"
			if d.g.WeightCodec() != nil {
				ws = fmt.Sprint(w)
			}
			nbr[nbrKey(n.key, dst, ws)]++
		}
		if err := d.rv.Err(); err != nil {
			return fmt.Errorf("Neighbours(%#v): %w", n.key, err)
		}
	}
	for k, c := range nbr {
		d.got.add(k, strconv.Itoa(c))
	}
	return nil
}

// engineCountStore compares the count store with the model: all nodes and
// relationships, and per label and type of either side. A count the engine
// declines is rendered on neither side.
func (d *duel[N, W]) engineCountStore(ctx context.Context) error {
	cc := d.k.Counts(d.s, nil)
	labels := map[string]struct{}{anyToken: {}}
	types := map[string]struct{}{anyToken: {}}
	for _, n := range d.v.st.nodes {
		for l := range n.labels {
			labels[l] = struct{}{}
		}
	}
	for _, r := range d.v.st.rels {
		types[r.typ] = struct{}{}
	}
	toks, err := d.tokens(ctx, record.TokenLabel)
	if err != nil {
		return err
	}
	for _, t := range toks {
		labels[t.Name] = struct{}{}
	}
	if toks, err = d.tokens(ctx, record.TokenRelType); err != nil {
		return err
	}
	for _, t := range toks {
		types[t.Name] = struct{}{}
	}
	for _, l := range slices.Sorted(maps.Keys(labels)) {
		id := count.AnyLabel
		if l != anyToken {
			tid, ok, err := d.lookup(ctx, record.TokenLabel, l)
			if err != nil {
				return err
			}
			if !ok {
				d.want.add(countNodesKey(l), strconv.Itoa(d.modelNodeCount(l)))
				continue
			}
			id = tid
		}
		n, exact, err := cc.Nodes(ctx, id)
		if err != nil {
			return fmt.Errorf("count nodes :%s: %w", l, err)
		}
		if exact {
			d.want.add(countNodesKey(l), strconv.Itoa(d.modelNodeCount(l)))
			d.got.add(countNodesKey(l), strconv.FormatInt(n, 10))
		}
	}
	for _, t := range slices.Sorted(maps.Keys(types)) {
		id := count.AnyType
		if t != anyToken {
			tid, ok, err := d.lookup(ctx, record.TokenRelType, t)
			if err != nil {
				return err
			}
			if !ok {
				d.want.add(countRelsKey(t), strconv.Itoa(d.modelRelCount(t)))
				continue
			}
			id = tid
		}
		n, exact, err := cc.Relationships(ctx, id)
		if err != nil {
			return fmt.Errorf("count rels :%s: %w", t, err)
		}
		if exact {
			d.want.add(countRelsKey(t), strconv.Itoa(d.modelRelCount(t)))
			d.got.add(countRelsKey(t), strconv.FormatInt(n, 10))
		}
	}
	return nil
}

// seekTarget is one entity a model index covers: its id and indexed value.
type seekTarget struct {
	id  uint64
	val value.PropertyValue
}

// indexTargets returns the entities model index spec covers, in id order.
func (d *duel[N, W]) indexTargets(spec *paged.IndexSpec) []seekTarget {
	var out []seekTarget
	st := d.v.st
	if spec.Entity == record.SchemaRelationships {
		for _, id := range sortedKeys(st.rels) {
			r := st.rels[id]
			if v, ok := r.props[spec.PropKey]; ok && r.typ == spec.Token {
				out = append(out, seekTarget{id, v})
			}
		}
		return out
	}
	for _, id := range sortedKeys(st.nodes) {
		n := st.nodes[id]
		if v, ok := n.props[spec.PropKey]; ok {
			if _, has := n.labels[spec.Token]; has {
				out = append(out, seekTarget{id, v})
			}
		}
	}
	return out
}

// seekUnsupported reports a value an equality seek refuses: a list holding a
// number, a DateTime or a Time (index.PropIndex.SeekEqual).
func seekUnsupported(v value.PropertyValue) bool {
	l, ok := v.List()
	if !ok {
		return false
	}
	for _, e := range l {
		if k := e.Kind(); k == value.PropInt64 || k == value.PropFloat64 {
			return true
		}
		if t, _ := e.Temporal(); t.Kind == value.TemporalDateTime || t.Kind == value.TemporalTime {
			return true
		}
	}
	return false
}

// isNaN reports a float NaN, which an equality seek matches with nothing.
func isNaN(v value.PropertyValue) bool {
	f, ok := v.Float64()
	return ok && math.IsNaN(f)
}

// engineSeeks runs, for every property index the model declares, an equality
// seek of every value the model holds under it, and compares the hits with
// the model entities holding an equal value (index.AppendFoldedKey).
func (d *duel[N, W]) engineSeeks(ctx context.Context) error {
	sc := d.k.IndexSeekCursor()
	defer sc.Close()
	for i := range d.v.st.indexes {
		spec := &d.v.st.indexes[i]
		ent, kind, what := index.EntityNode, record.TokenLabel, "node "
		if spec.Entity == record.SchemaRelationships {
			ent, kind, what = index.EntityRel, record.TokenRelType, "rel "
		}
		ikey := "index " + strconv.Quote(spec.Name)
		d.want.add(ikey, "online")
		tok, ok, err := d.lookup(ctx, kind, spec.Token)
		if err != nil {
			return err
		}
		pk, pok, err := d.lookup(ctx, record.TokenPropKey, spec.PropKey)
		if err != nil {
			return err
		}
		var idx *index.PropIndex
		if ok && pok {
			idx, ok = d.k.FindIndex(d.s, ent, tok, pk)
		}
		if !ok || !pok {
			d.got.add(ikey, "not usable at the snapshot (Kernel.FindIndex)")
		} else {
			d.got.add(ikey, "online")
		}
		targets := d.indexTargets(spec)
		seen := map[string]struct{}{}
		for _, tg := range targets {
			key := seekKey(spec.Name, tg.val)
			if _, done := seen[key]; done {
				continue
			}
			seen[key] = struct{}{}
			if err := d.modelSeek(key, what, tg.val, targets); err != nil {
				return err
			}
			if idx == nil {
				continue
			}
			sc.SeekEqual(ctx, d.s, idx, tg.val)
			for sc.Next() {
				d.got.add(key+" "+what+strconv.FormatUint(sc.ID(), 10), "hit")
			}
			if err := sc.Err(); err != nil {
				if errors.Is(err, index.ErrUnsupportedSeek) {
					d.got.add(key, "unsupported")
					continue
				}
				return fmt.Errorf("%s: %w", key, err)
			}
		}
	}
	return nil
}

// modelSeek renders the model's answer to an equality seek of v over
// targets under key.
func (d *duel[N, W]) modelSeek(key, what string, v value.PropertyValue, targets []seekTarget) error {
	if seekUnsupported(v) {
		d.want.add(key, "unsupported")
		return nil
	}
	if isNaN(v) {
		return nil
	}
	fv, err := folded(v)
	if err != nil {
		return err
	}
	for _, tg := range targets {
		if ft, err := folded(tg.val); err == nil && ft == fv {
			d.want.add(key+" "+what+strconv.FormatUint(tg.id, 10), "hit")
		}
	}
	return nil
}
