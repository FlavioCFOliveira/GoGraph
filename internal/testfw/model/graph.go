package model

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

var (
	// ErrIDInUse reports that a creating operation was given an id — the one
	// the engine assigned — that names an entity still live in the model:
	// the engine handed out a live id twice.
	ErrIDInUse = errors.New("model: engine-assigned id is still live")
	// ErrUnsupported reports a schema change the model does not model: any
	// constraint other than a node UNIQUE constraint, or a lookup index.
	ErrUnsupported = errors.New("model: schema change not modelled")
)

// node is one node version of the model. A node reachable from a committed
// state is never mutated; a Tx copies it before its first change.
type node[N comparable] struct {
	key    N
	hasKey bool
	labels map[string]struct{}
	props  map[string]value.PropertyValue
}

// rel is one relationship version of the model, copied on write like node.
type rel[W any] struct {
	src, dst uint64
	typ      string
	w        W
	props    map[string]value.PropertyValue
}

// state is the content of one model version. A committed state is immutable.
type state[N comparable, W any] struct {
	nodes   map[uint64]*node[N]
	rels    map[uint64]*rel[W]
	keys    map[N]uint64
	indexes []paged.IndexSpec
	uniques []paged.ConstraintSpec
}

// clone returns a state sharing every entity of s, for copy-on-write.
func (s *state[N, W]) clone() *state[N, W] {
	return &state[N, W]{
		nodes:   maps.Clone(s.nodes),
		rels:    maps.Clone(s.rels),
		keys:    maps.Clone(s.keys),
		indexes: slices.Clone(s.indexes),
		uniques: slices.Clone(s.uniques),
	}
}

// Graph is the reference model of a labelled property graph: a sequence of
// immutable versions, version 0 empty, each commit and each schema change
// adding one. N is the user-key type and W the weight type of the paged.Graph
// it models.
//
// A Graph is safe for concurrent use; at most one Tx may be open at a time
// (see the package documentation).
type Graph[N comparable, W any] struct {
	mu       sync.Mutex
	versions []*state[N, W]
	open     bool
}

// New returns an empty model at version 0.
func New[N comparable, W any]() *Graph[N, W] {
	return &Graph[N, W]{versions: []*state[N, W]{{
		nodes: map[uint64]*node[N]{},
		rels:  map[uint64]*rel[W]{},
		keys:  map[N]uint64{},
	}}}
}

// Version returns the newest version.
func (g *Graph[N, W]) Version() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return uint64(len(g.versions) - 1) //nolint:gosec // G115: len(g.versions) >= 1 (version 0 always exists), so the difference is never negative
}

// At returns the immutable view of version v, and false when v is newer than
// the newest version.
func (g *Graph[N, W]) At(v uint64) (*View[N, W], bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if v >= uint64(len(g.versions)) {
		return nil, false
	}
	return &View[N, W]{st: g.versions[v], version: v}, true
}

// Begin opens a write transaction on the newest version. It panics when
// another Tx of g is open: the model serialises its writers.
func (g *Graph[N, W]) Begin() *Tx[N, W] {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mustBeIdle("Begin")
	g.open = true
	return &Tx[N, W]{
		g:     g,
		st:    g.versions[len(g.versions)-1].clone(),
		ownsN: map[uint64]bool{},
		ownsR: map[uint64]bool{},
	}
}

// mustBeIdle panics when a Tx is open; g.mu is held.
func (g *Graph[N, W]) mustBeIdle(op string) {
	if g.open {
		panic("model: " + op + " while a Tx is open")
	}
}

// publish appends st as the newest version and returns its number; g.mu is
// held.
func (g *Graph[N, W]) publish(st *state[N, W]) uint64 {
	g.versions = append(g.versions, st)
	return uint64(len(g.versions) - 1) //nolint:gosec // G115: len(g.versions) >= 1 after the append, so the difference is never negative
}

// CreateIndex declares the property index spec describes, as
// paged.Graph.CreateIndex does, and returns the new version. A lookup index
// (no property key) is refused with ErrUnsupported. It panics when a Tx is
// open.
func (g *Graph[N, W]) CreateIndex(spec paged.IndexSpec) (uint64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mustBeIdle("CreateIndex")
	if spec.PropKey == "" || spec.Token == "" {
		return 0, fmt.Errorf("%w: lookup index %q", ErrUnsupported, spec.Name)
	}
	st := g.versions[len(g.versions)-1].clone()
	st.indexes = append(st.indexes, spec)
	return g.publish(st), nil
}

// CreateConstraint declares the constraint spec describes, as
// paged.Graph.CreateConstraint does, and returns the new version. Only a
// node UNIQUE constraint is modelled; any other is refused with
// ErrUnsupported. When two live nodes carrying the label hold equal values
// (index.AppendFoldedKey) it fails with an error wrapping
// index.ErrConstraintViolation and declares nothing. It panics when a Tx is
// open.
func (g *Graph[N, W]) CreateConstraint(spec paged.ConstraintSpec) (uint64, error) { //nolint:gocritic // hugeParam: the spec is a value of the published API, and a CREATE is rare
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mustBeIdle("CreateConstraint")
	if spec.Kind != index.ConstraintUnique || spec.Entity != record.SchemaNodes || spec.Token == "" || spec.PropKey == "" {
		return 0, fmt.Errorf("%w: constraint %q kind %d entity %d", ErrUnsupported, spec.Name, spec.Kind, spec.Entity)
	}
	cur := g.versions[len(g.versions)-1]
	seen := map[string]uint64{}
	for _, id := range sortedKeys(cur.nodes) {
		n := cur.nodes[id]
		v, ok := n.props[spec.PropKey]
		if _, has := n.labels[spec.Token]; !has || !ok {
			continue
		}
		fk, err := folded(v)
		if err != nil {
			return 0, err
		}
		if holder, dup := seen[fk]; dup {
			return 0, fmt.Errorf("%w: UNIQUE %q on :%s(%s): nodes %d and %d hold %s (model)",
				index.ErrConstraintViolation, spec.Name, spec.Token, spec.PropKey, holder, id, formatValue(v))
		}
		seen[fk] = id
	}
	st := cur.clone()
	st.uniques = append(st.uniques, spec)
	return g.publish(st), nil
}

// Tx is a write transaction of the model. Its operations mirror the paged.Tx
// write methods; a creating operation takes the id the engine assigned. It
// sees its own writes; Commit publishes them as one new version and Rollback
// discards them.
//
// A Tx belongs to one goroutine and must not be used after Commit or
// Rollback.
type Tx[N comparable, W any] struct {
	g     *Graph[N, W]
	st    *state[N, W]
	ownsN map[uint64]bool // nodes already copied by this Tx
	ownsR map[uint64]bool // relationships already copied by this Tx
}

// Commit publishes the transaction's writes as a new version and returns it.
func (t *Tx[N, W]) Commit() uint64 {
	g := t.g
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open = false
	v := g.publish(t.st)
	t.st = nil
	return v
}

// Rollback discards the transaction's writes.
func (t *Tx[N, W]) Rollback() {
	g := t.g
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open = false
	t.st = nil
}

// errNode is the error of an operation on node id, which is not live.
func errNode(id uint64) error { return fmt.Errorf("%w: node %d (model)", paged.ErrNodeNotFound, id) }

// errRel is the error of an operation on relationship id, which is not live.
func errRel(id uint64) error {
	return fmt.Errorf("%w: relationship %d (model)", paged.ErrRelNotFound, id)
}

// errInUse is the error of a creating operation given the live id.
func errInUse(what string, id uint64) error { return fmt.Errorf("%w: %s %d", ErrIDInUse, what, id) }

// nodeW returns node id for writing: a private copy on the Tx's first change.
func (t *Tx[N, W]) nodeW(id uint64) (*node[N], bool) {
	n, ok := t.st.nodes[id]
	if !ok {
		return nil, false
	}
	if !t.ownsN[id] {
		c := *n
		c.labels = maps.Clone(n.labels)
		c.props = maps.Clone(n.props)
		n = &c
		t.st.nodes[id] = n
		t.ownsN[id] = true
	}
	return n, true
}

// relW returns relationship id for writing, copied like nodeW.
func (t *Tx[N, W]) relW(id uint64) (*rel[W], bool) {
	r, ok := t.st.rels[id]
	if !ok {
		return nil, false
	}
	if !t.ownsR[id] {
		c := *r
		c.props = maps.Clone(r.props)
		r = &c
		t.st.rels[id] = r
		t.ownsR[id] = true
	}
	return r, true
}

// newNode builds a node from labels and props; a repeated property key keeps
// its last value.
func newNode[N comparable](labels []string, props []paged.Property) *node[N] {
	n := &node[N]{labels: make(map[string]struct{}, len(labels)), props: make(map[string]value.PropertyValue, len(props))}
	for _, l := range labels {
		n.labels[l] = struct{}{}
	}
	for _, p := range props {
		n.props[p.Key] = p.Value
	}
	return n
}

// noNode is the self argument of checkUnique for a node not yet created: no
// live node has this id.
const noNode = ^uint64(0)

// checkUnique reports the first UNIQUE constraint node self (holding labels
// and props) violates against the other live nodes, or nil.
func (t *Tx[N, W]) checkUnique(self uint64, labels map[string]struct{}, props map[string]value.PropertyValue) error {
	for i := range t.st.uniques {
		c := &t.st.uniques[i]
		v, ok := props[c.PropKey]
		if _, has := labels[c.Token]; !has || !ok {
			continue
		}
		fk, err := folded(v)
		if err != nil {
			return err
		}
		for id, n := range t.st.nodes {
			if id == self {
				continue
			}
			w, ok := n.props[c.PropKey]
			if _, has := n.labels[c.Token]; !has || !ok {
				continue
			}
			if fw, err := folded(w); err == nil && fw == fk {
				return fmt.Errorf("%w: UNIQUE %q on :%s(%s): node %d already holds %s (model)",
					index.ErrConstraintViolation, c.Name, c.Token, c.PropKey, id, formatValue(v))
			}
		}
	}
	return nil
}

// CreateNode mirrors paged.Tx.CreateNode: node id, the id the engine
// assigned, is created with labels and props. A UNIQUE violation is checked
// before id is used.
func (t *Tx[N, W]) CreateNode(id uint64, labels []string, props []paged.Property) error {
	n := newNode[N](labels, props)
	if err := t.checkUnique(noNode, n.labels, n.props); err != nil {
		return err
	}
	if _, live := t.st.nodes[id]; live {
		return errInUse("node", id)
	}
	t.st.nodes[id] = n
	t.ownsN[id] = true
	return nil
}

// CreateKeyedNode mirrors paged.Tx.CreateKeyedNode: when a live node holds key
// it returns that node's id and created false, writing nothing; otherwise node
// id, the id the engine assigned, is created keyed key with labels and props.
func (t *Tx[N, W]) CreateKeyedNode(id uint64, key N, labels []string, props []paged.Property) (uint64, bool, error) {
	if holder, ok := t.st.keys[key]; ok {
		return holder, false, nil
	}
	n := newNode[N](labels, props)
	if err := t.checkUnique(noNode, n.labels, n.props); err != nil {
		return 0, false, err
	}
	if _, live := t.st.nodes[id]; live {
		return 0, false, errInUse("node", id)
	}
	n.key, n.hasKey = key, true
	t.st.nodes[id] = n
	t.ownsN[id] = true
	t.st.keys[key] = id
	return id, true, nil
}

// MergeNode mirrors paged.Tx.MergeNode: the live node keyed key, or a new
// empty node id (the id the engine assigned) keyed key.
func (t *Tx[N, W]) MergeNode(id uint64, key N) (uint64, bool, error) {
	if holder, ok := t.st.keys[key]; ok {
		return holder, false, nil
	}
	if _, live := t.st.nodes[id]; live {
		return 0, false, errInUse("node", id)
	}
	n := newNode[N](nil, nil)
	n.key, n.hasKey = key, true
	t.st.nodes[id] = n
	t.ownsN[id] = true
	t.st.keys[key] = id
	return id, true, nil
}

// CreateRel mirrors paged.Tx.CreateRel: relationship id, the id the engine
// assigned, from src to dst; both endpoints must be live.
func (t *Tx[N, W]) CreateRel(id, src, dst uint64, relType string, w W, props []paged.Property) error {
	if _, ok := t.st.nodes[src]; !ok {
		return errNode(src)
	}
	if _, ok := t.st.nodes[dst]; !ok {
		return errNode(dst)
	}
	if _, live := t.st.rels[id]; live {
		return errInUse("relationship", id)
	}
	r := &rel[W]{src: src, dst: dst, typ: relType, w: w, props: make(map[string]value.PropertyValue, len(props))}
	for _, p := range props {
		r.props[p.Key] = p.Value
	}
	t.st.rels[id] = r
	t.ownsR[id] = true
	return nil
}

// SetNodeProperty mirrors paged.Tx.SetNodeProperty.
func (t *Tx[N, W]) SetNodeProperty(id uint64, key string, v value.PropertyValue) error {
	n, ok := t.st.nodes[id]
	if !ok {
		return errNode(id)
	}
	if err := t.checkUnique(id, n.labels, map[string]value.PropertyValue{key: v}); err != nil {
		return err
	}
	n, _ = t.nodeW(id)
	n.props[key] = v
	return nil
}

// RemoveNodeProperty mirrors paged.Tx.RemoveNodeProperty: false when the node
// has no property key.
func (t *Tx[N, W]) RemoveNodeProperty(id uint64, key string) (bool, error) {
	n, ok := t.st.nodes[id]
	if !ok {
		return false, errNode(id)
	}
	if _, has := n.props[key]; !has {
		return false, nil
	}
	n, _ = t.nodeW(id)
	delete(n.props, key)
	return true, nil
}

// AddLabel mirrors paged.Tx.AddLabel: false when the node already carries
// label.
func (t *Tx[N, W]) AddLabel(id uint64, label string) (bool, error) {
	n, ok := t.st.nodes[id]
	if !ok {
		return false, errNode(id)
	}
	if _, has := n.labels[label]; has {
		return false, nil
	}
	if err := t.checkUnique(id, map[string]struct{}{label: {}}, n.props); err != nil {
		return false, err
	}
	n, _ = t.nodeW(id)
	n.labels[label] = struct{}{}
	return true, nil
}

// RemoveLabel mirrors paged.Tx.RemoveLabel: false when the node does not
// carry label.
func (t *Tx[N, W]) RemoveLabel(id uint64, label string) (bool, error) {
	n, ok := t.st.nodes[id]
	if !ok {
		return false, errNode(id)
	}
	if _, has := n.labels[label]; !has {
		return false, nil
	}
	n, _ = t.nodeW(id)
	delete(n.labels, label)
	return true, nil
}

// SetRelProperty mirrors paged.Tx.SetRelProperty.
func (t *Tx[N, W]) SetRelProperty(id uint64, key string, v value.PropertyValue) error {
	r, ok := t.relW(id)
	if !ok {
		return errRel(id)
	}
	r.props[key] = v
	return nil
}

// RemoveRelProperty mirrors paged.Tx.RemoveRelProperty: false when the
// relationship has no property key.
func (t *Tx[N, W]) RemoveRelProperty(id uint64, key string) (bool, error) {
	r, ok := t.st.rels[id]
	if !ok {
		return false, errRel(id)
	}
	if _, has := r.props[key]; !has {
		return false, nil
	}
	r, _ = t.relW(id)
	delete(r.props, key)
	return true, nil
}

// SetRelWeight mirrors paged.Tx.SetRelWeight.
func (t *Tx[N, W]) SetRelWeight(id uint64, w W) error {
	r, ok := t.relW(id)
	if !ok {
		return errRel(id)
	}
	r.w = w
	return nil
}

// DeleteRel mirrors paged.Tx.DeleteRel.
func (t *Tx[N, W]) DeleteRel(id uint64) error {
	if _, ok := t.st.rels[id]; !ok {
		return errRel(id)
	}
	delete(t.st.rels, id)
	delete(t.ownsR, id)
	return nil
}

// DeleteNode mirrors paged.Tx.DeleteNode: a node with a live relationship is
// refused with an error wrapping paged.ErrNodeHasRelationships.
func (t *Tx[N, W]) DeleteNode(id uint64) error {
	if _, ok := t.st.nodes[id]; !ok {
		return errNode(id)
	}
	for rid, r := range t.st.rels {
		if r.src == id || r.dst == id {
			return fmt.Errorf("%w: node %d has relationship %d (model)", paged.ErrNodeHasRelationships, id, rid)
		}
	}
	t.removeNode(id)
	return nil
}

// DetachDeleteNode mirrors paged.Tx.DetachDeleteNode: every relationship of
// the node, then the node.
func (t *Tx[N, W]) DetachDeleteNode(id uint64) error {
	if _, ok := t.st.nodes[id]; !ok {
		return errNode(id)
	}
	for rid, r := range t.st.rels {
		if r.src == id || r.dst == id {
			delete(t.st.rels, rid)
			delete(t.ownsR, rid)
		}
	}
	t.removeNode(id)
	return nil
}

// removeNode deletes live node id and releases its user key.
func (t *Tx[N, W]) removeNode(id uint64) {
	if n := t.st.nodes[id]; n.hasKey {
		delete(t.st.keys, n.key)
	}
	delete(t.st.nodes, id)
	delete(t.ownsN, id)
}

// folded returns the openCypher equality key of v (index.AppendFoldedKey).
func folded(v value.PropertyValue) (string, error) {
	b, err := index.AppendFoldedKey(nil, v)
	if err != nil {
		return "", fmt.Errorf("model: fold %s: %w", formatValue(v), err)
	}
	return string(b), nil
}

// sortedKeys returns the keys of m in ascending order.
func sortedKeys[V any](m map[uint64]V) []uint64 {
	return slices.Sorted(maps.Keys(m))
}

// checkCreate returns the error CreateNode would return for labels and props
// without creating anything: the outcome a creation the engine refused (and
// so assigned no id) must have had.
func (t *Tx[N, W]) checkCreate(labels []string, props []paged.Property) error {
	n := newNode[N](labels, props)
	return t.checkUnique(noNode, n.labels, n.props)
}

// checkCreateKeyed is checkCreate for CreateKeyedNode: a live key succeeds
// without writing.
func (t *Tx[N, W]) checkCreateKeyed(key N, labels []string, props []paged.Property) error {
	if _, ok := t.st.keys[key]; ok {
		return nil
	}
	return t.checkCreate(labels, props)
}

// checkCreateRel is checkCreate for CreateRel.
func (t *Tx[N, W]) checkCreateRel(src, dst uint64) error {
	if _, ok := t.st.nodes[src]; !ok {
		return errNode(src)
	}
	if _, ok := t.st.nodes[dst]; !ok {
		return errNode(dst)
	}
	return nil
}
