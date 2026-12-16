package migrate_test

// Fixtures of the migration tests (task 3487): stores of the previous engine
// written by that engine itself, a model of what they hold, the model's
// cross-check against the previous engine's recovery, and the canonical
// rendering of a migrated paged store.
//
// Ids are not preserved by the migration (user decision of 2026-12-12) and a
// multi-typed relationship becomes one relationship per type (decision 551):
// renderings therefore name nodes by user key and relationships by (source
// key, type, target key, weight, properties), and the ids are checked apart.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// testMemory is the migration budget of the tests: the accepted minimum.
const testMemory = migrate.MinMemoryBytes

// mNode is a node of the model.
type mNode struct {
	labels map[string]bool
	props  map[string]lpg.PropertyValue
}

// mRel is a relationship of the model: one old relationship (one handle),
// with every type the previous engine recorded for it.
type mRel struct {
	props    map[string]lpg.PropertyValue
	src, dst string
	types    []string
	handle   uint64
	w        float64
}

// model is what a fixture store holds after its last committed transaction.
type model struct {
	nodes map[string]*mNode
	rels  map[string]*mRel // by the script's relationship name
	idx   map[string]snapshot.IndexDefSpec
	cons  map[string]snapshot.ConstraintSpec
	// keys is every node key the script ever named, live or deleted.
	keys map[string]bool
	// lastHandle is the last relationship handle the script minted.
	lastHandle uint64
}

func newModel() *model {
	return &model{
		nodes: map[string]*mNode{}, rels: map[string]*mRel{},
		idx: map[string]snapshot.IndexDefSpec{}, cons: map[string]snapshot.ConstraintSpec{},
		keys: map[string]bool{},
	}
}

// oldTx is one transaction of the fixture script, replayed on the model only:
// the store it describes is the committed fixture under testdata/legacy,
// written once by the previous engine (D641).
type oldTx struct {
	t testing.TB
	m *model
}

// node creates key with labels and properties.
func (o *oldTx) node(key string, labels []string, props map[string]lpg.PropertyValue) {
	o.t.Helper()
	n := &mNode{labels: map[string]bool{}, props: map[string]lpg.PropertyValue{}}
	for _, l := range labels {
		n.labels[l] = true
	}
	for _, k := range slices.Sorted(maps.Keys(props)) {
		n.props[k] = props[k]
	}
	o.m.nodes[key], o.m.keys[key] = n, true
}

func (o *oldTx) setNodeProp(key, k string, v lpg.PropertyValue) {
	o.t.Helper()
	o.m.nodes[key].props[k] = v
}

func (o *oldTx) delNodeProp(key, k string) {
	o.t.Helper()
	delete(o.m.nodes[key].props, k)
}

func (o *oldTx) addLabel(key, l string) {
	o.t.Helper()
	o.m.nodes[key].labels[l] = true
}

func (o *oldTx) removeLabel(key, l string) {
	o.t.Helper()
	delete(o.m.nodes[key].labels, l)
}

// delNode removes key; the script removes its relationships first.
func (o *oldTx) delNode(key string) {
	o.t.Helper()
	delete(o.m.nodes, key)
}

// rel creates relationship name src->dst with weight w, the given types (in
// order; none leaves it untyped) and properties, under a freshly minted
// handle.
func (o *oldTx) rel(name, src, dst string, w float64, types []string, props map[string]lpg.PropertyValue) {
	o.t.Helper()
	o.m.lastHandle++ // the previous engine minted handles 1, 2, 3, … in creation order
	h := o.m.lastHandle
	r := &mRel{src: src, dst: dst, w: w, handle: h, props: map[string]lpg.PropertyValue{}}
	for _, ty := range types {
		if !slices.Contains(r.types, ty) {
			r.types = append(r.types, ty)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(props)) {
		r.props[k] = props[k]
	}
	o.m.rels[name] = r
}

func (o *oldTx) setRelProp(name, k string, v lpg.PropertyValue) {
	o.t.Helper()
	r := o.m.rels[name]
	r.props[k] = v
}

func (o *oldTx) delRelProp(name, k string) {
	o.t.Helper()
	r := o.m.rels[name]
	delete(r.props, k)
}

func (o *oldTx) delRel(name string) {
	o.t.Helper()
	delete(o.m.rels, name)
}

func (o *oldTx) index(kind txn.IndexKind, label, prop, name string) {
	o.t.Helper()
	o.m.idx[name] = snapshot.IndexDefSpec{Name: name, Label: label, Property: prop, Kind: uint8(kind)}
}

func (o *oldTx) constraint(kind txn.ConstraintKind, label, prop, name string) {
	o.t.Helper()
	o.m.cons[name] = snapshot.ConstraintSpec{Name: name, Label: label, Property: prop, Kind: uint8(kind)}
}

// legacyKind selects a fixture's shape.
type legacyKind struct {
	name string
	// slug names the committed fixture directory under testdata/legacy.
	slug string
	// frameVersion is the WAL frame version of the tail: 4 (as written) or 3
	// (every frame re-stamped; the script then writes no point value).
	frameVersion uint16
	// snapshot writes a checkpoint after the base transactions; false leaves
	// the whole history in the WAL (no snapshot).
	snapshot bool
	// tail runs the tail transactions after the checkpoint.
	tail bool
	// tailConstraint adds a CREATE CONSTRAINT to the tail, which the
	// migration refuses with ErrTailNeedsOldRecovery (D641).
	tailConstraint bool
}

// testDate returns a date temporal value.
func testDate(t testing.TB, s string) lpg.PropertyValue {
	t.Helper()
	d, ok := lpg.ParseTemporal(lpg.TemporalDate, s)
	if !ok {
		t.Fatalf("parse date %q", s)
	}
	return lpg.TemporalValue(d)
}

// writeLegacy copies the committed fixture store of kind k into dir and
// returns its model. The fixtures under testdata/legacy were written once by
// the previous engine (the release at commit 70a5c5ac, through this script),
// because that engine is no longer part of the module (D641, D642); the
// script below is replayed on the model only. Needles of the corruption
// tests: the node key "needle-key-alpha", the label "NeedleLabel", the
// property string "needle-prop-value" and the relationship type
// "NEEDLE_TYPE".
func writeLegacy(t testing.TB, dir string, k legacyKind) *model {
	t.Helper()
	copyTree(t, filepath.Join("testdata", "legacy", k.slug), dir)
	m := newModel()
	commit := func(fn func(*oldTx)) {
		t.Helper()
		fn(&oldTx{t: t, m: m})
	}
	point := k.frameVersion != 3
	s := lpg.StringValue

	// Base: schema, nodes of every value kind, typed, untyped, parallel and
	// multi-typed relationships, a deleted node and a deleted relationship.
	commit(func(o *oldTx) {
		o.index(txn.IndexKindHash, "Person", "name", "person_name")
		o.index(txn.IndexKindBTree, "Person", "age", "person_age")
		o.index(txn.IndexKindRelHash, "KNOWS", "since", "knows_since")
		o.constraint(txn.ConstraintUnique, "Person", "email", "person_email")
	})
	commit(func(o *oldTx) {
		alice := map[string]lpg.PropertyValue{
			"name": s("Alice"), "age": lpg.Int64Value(30), "email": s("a@x"),
			"score": lpg.Float64Value(1.5), "active": lpg.BoolValue(true),
			"tags": lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1), lpg.Int64Value(2)}),
			"born": testDate(t, "1994-05-06"), "note": s("needle-prop-value"),
		}
		if point {
			alice["home"] = lpg.PointValue(lpg.Point{SRID: 7203, X: 1.25, Y: -2.5})
		}
		o.node("alice", []string{"Person", "Employee"}, alice)
		o.node("bob", []string{"Person"}, map[string]lpg.PropertyValue{"name": s("Bob"), "age": lpg.Int64Value(41), "email": s("b@x")})
		o.node("carol", []string{"Person"}, map[string]lpg.PropertyValue{"name": s("Carol"), "email": s("c@x")})
		o.node("lisbon", []string{"City", "NeedleLabel"}, map[string]lpg.PropertyValue{"name": s("Lisbon")})
		o.node("needle-key-alpha", nil, nil)
		o.node("ghost", []string{"Person"}, map[string]lpg.PropertyValue{"name": s("Ghost")})
	})
	commit(func(o *oldTx) {
		o.rel("ab", "alice", "bob", 7.25, []string{"KNOWS"}, map[string]lpg.PropertyValue{"since": lpg.Int64Value(2020), "via": s("work")})
		o.rel("ab2", "alice", "bob", 1.5, []string{"WORKS_WITH"}, map[string]lpg.PropertyValue{"team": s("core")})
		o.rel("ba", "bob", "alice", 2, []string{"KNOWS"}, map[string]lpg.PropertyValue{"since": lpg.Int64Value(2021)})
		o.rel("multi", "carol", "alice", 3.5, []string{"KNOWS", "LIKES"}, map[string]lpg.PropertyValue{"since": lpg.Int64Value(2019), "w": lpg.Float64Value(0.5)})
		o.rel("lives", "alice", "lisbon", 0, []string{"NEEDLE_TYPE"}, nil)
		o.rel("loop", "bob", "bob", 4, []string{"SELF"}, map[string]lpg.PropertyValue{"k": s("v")})
		o.rel("untyped", "carol", "needle-key-alpha", 5, nil, nil)
		o.rel("doomed", "carol", "bob", 6, []string{"KNOWS"}, nil)
	})
	commit(func(o *oldTx) {
		o.delRel("doomed")
		o.delNode("ghost")
	})

	if k.tail {
		// Tail: new nodes and relationships, writes by handle to snapshot
		// relationships (one of them split), deletions, a schema change.
		commit(func(o *oldTx) {
			o.node("dave", []string{"Person"}, map[string]lpg.PropertyValue{"name": s("Dave"), "email": s("d@x"), "age": lpg.Int64Value(22)})
			o.rel("da", "dave", "alice", 8, []string{"KNOWS"}, map[string]lpg.PropertyValue{"since": lpg.Int64Value(2024)})
			o.setRelProp("ab", "since", lpg.Int64Value(2018))
			o.setRelProp("multi", "extra", s("both"))
			o.delRelProp("ab", "via")
			o.setNodeProp("bob", "age", lpg.Int64Value(42))
			o.delNodeProp("alice", "score")
			o.addLabel("carol", "Manager")
			o.removeLabel("alice", "Employee")
		})
		commit(func(o *oldTx) {
			o.setRelProp("da", "note", s("tail-created"))
			o.delRel("ab2")
			o.delRel("untyped")
			o.delNode("needle-key-alpha")
			o.index(txn.IndexKindBTree, "City", "name", "city_name")
			if point {
				o.setNodeProp("dave", "spot", lpg.PointValue(lpg.Point{SRID: 4326, X: -9.1, Y: 38.7}))
			}
		})
		if k.tailConstraint {
			commit(func(o *oldTx) {
				o.constraint(txn.ConstraintNotNull, "Person", "name", "person_name_nn")
			})
		}
	}

	return m
}

// copyTree copies the directory src to the new directory dst.
func copyTree(t testing.TB, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: fixture tree under t.TempDir
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600) //nolint:gosec // G703: a copy under t.TempDir of a fixture tree under t.TempDir
	})
	if err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
}

// treeDigest returns every entry under dir with the SHA-256 of each regular
// file: equal digests mean byte-identical trees.
func treeDigest(t testing.TB, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel] = "dir"
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: fixture tree under t.TempDir
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("digest %s: %v", dir, err)
	}
	return out
}

// assertSameTree fails when dir's digest differs from want.
func assertSameTree(t testing.TB, what, dir string, want map[string]string) {
	t.Helper()
	got := treeDigest(t, dir)
	if maps.Equal(got, want) {
		return
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if got[k] != want[k] {
			t.Errorf("%s: %s changed (%q -> %q)", what, k, want[k], got[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: %s added", what, k)
		}
	}
	t.FailNow()
}

// renderValue renders a property value canonically (kind and record
// encoding), the same on both engines.
func renderValue(t testing.TB, v lpg.PropertyValue) string {
	t.Helper()
	b, err := record.AppendValue(nil, v)
	if err != nil {
		t.Fatalf("encode value: %v", err)
	}
	return fmt.Sprintf("%d:%s", v.Kind(), hex.EncodeToString(b))
}

func renderProps(t testing.TB, ps map[string]lpg.PropertyValue) string {
	t.Helper()
	parts := make([]string, 0, len(ps))
	for _, k := range slices.Sorted(maps.Keys(ps)) {
		parts = append(parts, k+"="+renderValue(t, ps[k]))
	}
	return strings.Join(parts, ",")
}

func renderWeight(t testing.TB, w float64) string {
	t.Helper()
	b, err := txn.NewFloat64WeightCodec().Encode(nil, w)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// graphView is the id-free canonical rendering of a graph: nodes by key,
// relationships one per type, schema definitions with the size of their
// trees.
type graphView struct {
	nodes  []string
	rels   []string
	schema []string
}

// expected renders the model as the migrated store must hold it.
func (m *model) expected(t testing.TB) *graphView {
	t.Helper()
	v := &graphView{}
	for key, n := range m.nodes {
		v.nodes = append(v.nodes, fmt.Sprintf("%q labels=%v props={%s}", key, slices.Sorted(maps.Keys(n.labels)), renderProps(t, n.props)))
	}
	for _, r := range m.rels {
		types := r.types
		if len(types) == 0 {
			types = []string{paged.DefaultRelType}
		}
		for _, ty := range types {
			v.rels = append(v.rels, fmt.Sprintf("%q-[%s w=%s]->%q props={%s}", r.src, ty, renderWeight(t, r.w), r.dst, renderProps(t, r.props)))
		}
	}
	for _, s := range m.idx {
		kind, entity := bulk.IndexHash, record.SchemaNodes
		switch txn.IndexKind(s.Kind) {
		case txn.IndexKindBTree:
			kind = bulk.IndexRange
		case txn.IndexKindRelHash:
			kind, entity = bulk.IndexRelHash, record.SchemaRelationships
		}
		v.schema = append(v.schema, fmt.Sprintf("%q index sub=%d entity=%d token=%s prop=%s type=%q state=%d entries=%d",
			s.Name, kind, entity, s.Label, s.Property, "", record.SchemaOnline, m.entries(s.Label, s.Property, entity == record.SchemaRelationships)))
	}
	for _, s := range m.cons {
		kind, entries := index.ConstraintUnique, m.entries(s.Label, s.Property, false)
		if txn.ConstraintKind(s.Kind) == txn.ConstraintNotNull {
			kind, entries = index.ConstraintNotNull, -1
		}
		v.schema = append(v.schema, fmt.Sprintf("%q constraint sub=%d entity=%d token=%s prop=%s type=%q state=%d entries=%d",
			s.Name, kind, record.SchemaNodes, s.Label, s.Property, "", record.SchemaOnline, entries))
	}
	slices.Sort(v.nodes)
	slices.Sort(v.rels)
	slices.Sort(v.schema)
	return v
}

// entries counts the live entities a property index on token.prop must
// index: the nodes (or relationships of that type) carrying the property.
func (m *model) entries(token, prop string, rels bool) int {
	n := 0
	if rels {
		for _, r := range m.rels {
			if _, ok := r.props[prop]; ok && slices.Contains(r.types, token) {
				n++
			}
		}
		return n
	}
	for _, nd := range m.nodes {
		if _, ok := nd.props[prop]; ok && nd.labels[token] {
			n++
		}
	}
	return n
}

// pagedOptions are the engine options of the tests' opens: a small page
// cache and no background checkpoint.
func pagedOptions() *paged.Options {
	return &paged.Options{
		PageCacheBytes:     8 << 20,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
	}
}

// openMigrated opens the migrated paged store in dir.
func openMigrated(t testing.TB, dir string) *store.Opened[string, float64] {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), dir, store.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	}, pagedOptions())
	if err != nil {
		t.Fatalf("open the migrated store %s: %v", dir, err)
	}
	return o
}

// pagedView is a migrated store's rendering plus its ids.
type pagedView struct {
	graphView
	nodeIDs, relIDs []uint64
}

// renderPaged renders the paged store in dir canonically, then closes it.
func renderPaged(t testing.TB, dir string) *pagedView {
	t.Helper()
	ctx := context.Background()
	o := openMigrated(t, dir)
	defer func() {
		if err := o.CloseCtx(ctx); err != nil {
			t.Errorf("close the migrated store: %v", err)
		}
	}()
	g := o.Paged()
	c := g.Components()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only
	snap := tx.Snapshot()
	k := g.Kernel()
	tokens := map[record.TokenKind][]string{}
	for _, kind := range []record.TokenKind{record.TokenLabel, record.TokenRelType, record.TokenPropKey} {
		for id := record.FirstTokenID; ; id++ {
			name, ok, err := c.Tokens.Resolve(ctx, kind, id)
			if err != nil {
				t.Fatalf("resolve token %v %d: %v", kind, id, err)
			}
			if !ok {
				break
			}
			tokens[kind] = append(tokens[kind], name)
		}
	}
	tokenName := func(kind record.TokenKind, id uint32) string {
		names := tokens[kind]
		if id < record.FirstTokenID || int(id-record.FirstTokenID) >= len(names) {
			t.Fatalf("token %v %d not resolved", kind, id)
		}
		return names[id-record.FirstTokenID]
	}
	v := &pagedView{}

	pc := k.PropertyCursor()
	defer pc.Close()
	readProps := func() string {
		ps := map[string]lpg.PropertyValue{}
		for pc.Next() {
			val, err := pc.Value()
			if err != nil {
				t.Fatalf("property value: %v", err)
			}
			ps[tokenName(record.TokenPropKey, pc.Key())] = val
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("property cursor: %v", err)
		}
		return renderProps(t, ps)
	}

	keys := map[uint64]string{}
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		id := nc.ID()
		v.nodeIDs = append(v.nodeIDs, id)
		lids, err := nc.Labels(nil)
		if err != nil {
			t.Fatalf("labels of node %d: %v", id, err)
		}
		labels := make([]string, len(lids))
		for i, l := range lids {
			labels[i] = tokenName(record.TokenLabel, l)
		}
		slices.Sort(labels)
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("properties of node %d: %v", id, err)
		}
		key, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatalf("key of node %d: %v (found %v)", id, err, ok)
		}
		if back, ok, err := tx.NodeID(ctx, key); err != nil || !ok || back != id {
			t.Fatalf("NodeID(%q) = %d, %v, %v; want %d", key, back, ok, err, id)
		}
		keys[id] = key
		v.nodes = append(v.nodes, fmt.Sprintf("%q labels=%v props={%s}", key, labels, readProps()))
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}

	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		id := rc.ID()
		v.relIDs = append(v.relIDs, id)
		w := hex.EncodeToString(rc.Weight())
		if err := rc.Properties(pc); err != nil {
			t.Fatalf("properties of rel %d: %v", id, err)
		}
		src, ok1 := keys[rc.Source()]
		dst, ok2 := keys[rc.Target()]
		if !ok1 || !ok2 {
			t.Fatalf("rel %d joins %d->%d, not both live nodes", id, rc.Source(), rc.Target())
		}
		v.rels = append(v.rels, fmt.Sprintf("%q-[%s w=%s]->%q props={%s}", src, tokenName(record.TokenRelType, rc.Type()), w, dst, readProps()))
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("rel scan: %v", err)
	}

	liveNodes, liveRels := map[uint64]bool{}, map[uint64]bool{}
	for _, id := range v.nodeIDs {
		liveNodes[id] = true
	}
	for _, id := range v.relIDs {
		liveRels[id] = true
	}
	for def, err := range c.Schema.All(ctx) {
		if err != nil {
			t.Fatalf("schema: %v", err)
		}
		kind, tokKind := "index", record.TokenLabel
		if def.Kind == record.SchemaConstraint {
			kind = "constraint"
		}
		if def.Entity == record.SchemaRelationships {
			tokKind = record.TokenRelType
		}
		entries := -1
		if def.TreeID != 0 {
			tree, err := c.Directory.Open(ctx, def.TreeID)
			if err != nil {
				t.Fatalf("open tree %d: %v", def.TreeID, err)
			}
			// Stale entries of superseded versions stay until purge
			// (storage format §15.6), so the tree is rendered by the live
			// entities it indexes: the key's trailing entity id (§12.6).
			live := liveNodes
			if def.Entity == record.SchemaRelationships {
				live = liveRels
			}
			indexed := map[uint64]bool{}
			cur := tree.Seek(ctx, nil, nil)
			for cur.Next() {
				key := cur.Key()
				if len(key) < 8 {
					t.Fatalf("tree %d: key %x shorter than an entity id", def.TreeID, key)
				}
				if id := binary.BigEndian.Uint64(key[len(key)-8:]); live[id] {
					indexed[id] = true
				}
			}
			entries = len(indexed)
			if err := cur.Err(); err != nil {
				t.Fatalf("tree %d: %v", def.TreeID, err)
			}
			cur.Close()
		}
		v.schema = append(v.schema, fmt.Sprintf("%q %s sub=%d entity=%d token=%s prop=%s type=%q state=%d entries=%d",
			def.Name, kind, def.SubKind, def.Entity, tokenName(tokKind, def.TokenID), tokenName(record.TokenPropKey, def.PropKeyID),
			def.TypeText, def.State, entries))
	}
	slices.Sort(v.nodes)
	slices.Sort(v.rels)
	slices.Sort(v.schema)
	return v
}

// diffLines fails with the lines only one side holds.
func diffLines(t testing.TB, what string, want, got []string) {
	t.Helper()
	if slices.Equal(want, got) {
		return
	}
	var b strings.Builder
	for _, l := range want {
		if !slices.Contains(got, l) {
			fmt.Fprintf(&b, "\n  missing: %s", l)
		}
	}
	for _, l := range got {
		if !slices.Contains(want, l) {
			fmt.Fprintf(&b, "\n  extra:   %s", l)
		}
	}
	t.Errorf("%s differ (want %d, got %d):%s", what, len(want), len(got), b.String())
}

// assertIDs checks that ids are non-zero and distinct; dense additionally
// requires exactly 1..len(ids) (a store with no deletion after the build).
func assertIDs(t testing.TB, what string, ids []uint64, dense bool) {
	t.Helper()
	s := slices.Sorted(slices.Values(ids))
	for i, id := range s {
		if id == 0 {
			t.Errorf("%s: id 0 assigned (reserved, D550)", what)
		}
		if i > 0 && s[i-1] == id {
			t.Errorf("%s: id %d assigned twice", what, id)
		}
		if dense && id != uint64(i)+1 {
			t.Errorf("%s: ids %v are not dense from 1", what, s)
			return
		}
	}
}

// assertMigrated checks the migrated store in dir against m.
func assertMigrated(t testing.TB, dir string, m *model, dense bool) {
	t.Helper()
	got := renderPaged(t, dir)
	want := m.expected(t)
	t.Logf("migrated: %d nodes, %d relationships, %d schema definitions", len(got.nodes), len(got.rels), len(got.schema))
	diffLines(t, "nodes", want.nodes, got.nodes)
	diffLines(t, "relationships", want.rels, got.rels)
	diffLines(t, "schema", want.schema, got.schema)
	assertIDs(t, "node ids", got.nodeIDs, dense)
	assertIDs(t, "relationship ids", got.relIDs, dense)
}

// migrateDir runs the migration of dir with the tests' configuration.
func migrateDir(ctx context.Context, dir string) (*migrate.Report, error) {
	return migrate.Migrate(ctx, migrate.Config[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
		Dir: dir, MemoryBytes: testMemory,
	})
}
