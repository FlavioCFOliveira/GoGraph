package randgen

import (
	"math/rand/v2"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Handle is a symbolic reference to a node or a relationship of a workload.
// The engine assigns entity ids when a workload is applied; the applier binds
// each handle to the id its creating operation returned. Node handles and
// relationship handles are separate sequences, each numbered from 0 in the
// order of the operations that take them.
type Handle int

// OpKind names the paged.Tx method an [Op] mirrors.
type OpKind uint8

// The operation kinds, one per mirrored paged.Tx method.
const (
	OpCreateNode OpKind = iota + 1
	OpCreateKeyedNode
	OpMergeNode
	OpCreateRel
	OpSetNodeProperty
	OpRemoveNodeProperty
	OpSetRelProperty
	OpRemoveRelProperty
	OpSetRelWeight
	OpAddLabel
	OpRemoveLabel
	OpDeleteRel
	OpDeleteNode
	OpDetachDeleteNode
)

// opNames are the names of the operation kinds, indexed by kind.
var opNames = [...]string{
	OpCreateNode: "CreateNode", OpCreateKeyedNode: "CreateKeyedNode", OpMergeNode: "MergeNode",
	OpCreateRel: "CreateRel", OpSetNodeProperty: "SetNodeProperty", OpRemoveNodeProperty: "RemoveNodeProperty",
	OpSetRelProperty: "SetRelProperty", OpRemoveRelProperty: "RemoveRelProperty", OpSetRelWeight: "SetRelWeight",
	OpAddLabel: "AddLabel", OpRemoveLabel: "RemoveLabel", OpDeleteRel: "DeleteRel",
	OpDeleteNode: "DeleteNode", OpDetachDeleteNode: "DetachDeleteNode",
}

// String returns the name of the mirrored paged.Tx method.
func (k OpKind) String() string {
	if int(k) < len(opNames) && opNames[k] != "" {
		return opNames[k]
	}
	return "OpKind(" + strconv.Itoa(int(k)) + ")"
}

// Op is one operation of a workload transaction. Which fields are meaningful
// depends on Kind, matching the arguments of the mirrored paged.Tx method:
//
//	CreateNode          Node (new), Labels, Props
//	CreateKeyedNode     Node (new), Key, Labels, Props
//	MergeNode           Node (the live node keyed Key, or new), Key
//	CreateRel           Rel (new), Src, Dst, RelType, Weight, Props
//	SetNodeProperty     Node, PropKey, Value
//	RemoveNodeProperty  Node, PropKey
//	SetRelProperty      Rel, PropKey, Value
//	RemoveRelProperty   Rel, PropKey
//	SetRelWeight        Rel, Weight
//	AddLabel            Node, Label
//	RemoveLabel         Node, Label
//	DeleteRel           Rel
//	DeleteNode          Node
//	DetachDeleteNode    Node
//
// A creating operation takes the next handle of its sequence even when it is
// expected to fail; MergeNode of a live key takes the live node's handle.
type Op struct {
	Kind     OpKind
	Node     Handle
	Rel      Handle
	Src, Dst Handle
	Key      string
	Labels   []string
	Label    string
	RelType  string
	PropKey  string
	Value    value.PropertyValue
	Props    []paged.Property
	Weight   int64
	// ExpectError reports that the operation is expected to return an
	// error: it references an entity deleted earlier in its transaction
	// (paged.ErrNodeNotFound, paged.ErrRelNotFound), deletes a node that
	// still has relationships (paged.ErrNodeHasRelationships), or makes two
	// nodes hold the same [UniqueKey] value under a label with a UNIQUE
	// constraint (an index.ConstraintError). Such an operation is always the
	// last of its transaction, and that transaction always rolls back.
	ExpectError bool
}

// DDL is a schema change, run through paged.Graph.CreateIndex or
// paged.Graph.CreateConstraint outside any transaction. Exactly one of Index
// and Constraint is set.
type DDL struct {
	Index      *paged.IndexSpec
	Constraint *paged.ConstraintSpec
	// ExpectError reports that the committed data violates the constraint,
	// so its creation is expected to fail and leave no constraint behind.
	ExpectError bool
}

// Tx is one step of a workload: a schema change when DDL is set (Ops is then
// empty), otherwise a transaction of Ops, rolled back after its last
// operation when Rollback is set and committed otherwise.
type Tx struct {
	Ops      []Op
	Rollback bool
	DDL      *DDL
}

// UniqueKey is the only property key the generated UNIQUE constraints
// constrain. Every value a workload gives it is a PropInt64 in [0, 8), so
// values collide often and equality is exact; no generated index covers it.
const UniqueKey = "uk"

// uniqueValues is the number of distinct UniqueKey values.
const uniqueValues = 8

// WorkloadSpec parameterises [Workload]. The zero value of a field selects
// the default its documentation states.
type WorkloadSpec struct {
	// Txs is the number of steps (transactions and schema changes); it must
	// not be negative.
	Txs int
	// MaxOps bounds the operations of one transaction (default 8). Half of
	// the transactions draw a size uniform in [1, MaxOps], the others 1 to 3.
	MaxOps int
	// RollbackProb is the probability that a transaction rolls back.
	RollbackProb float64
	// DDLProb is the probability that a step is a schema change.
	DDLProb float64
	// Labels, RelTypes and PropKeys size the token vocabularies and Keys the
	// node-key vocabulary of CreateKeyedNode and MergeNode; 0 draws a
	// low-cardinality size as [GraphSpec] does.
	Labels, RelTypes, PropKeys, Keys int
	// MinWeight and MaxWeight bound relationship weights; both 0 selects
	// [0, 1000]. MinWeight must not exceed MaxWeight.
	MinWeight, MaxWeight int64
	// MaxValueBytes bounds the string and byte-slice payload of one property
	// value (default 64).
	MaxValueBytes int
}

// Workload returns a random sequence of transactions and schema changes
// shaped by spec, mirroring the paged.Tx write methods and
// paged.Graph.CreateIndex and CreateConstraint. A quarter of entity
// references go to recently touched entities, as Lucene's TestStressNRT
// biases them. A dry-run model of the graph, applied in slice order, decides
// every reference: an operation never references a deleted entity unless it
// is labelled [Op.ExpectError], and every operation so labelled is expected
// to fail. The expectations assume the steps are applied serially, in order,
// to an initially empty graph. It panics on an invalid spec.
func Workload(r *rand.Rand, spec WorkloadSpec) []Tx { //nolint:gocritic // hugeParam: by value as the task specifies; called once per workload, and the caller's spec stays unaliased
	if spec.Txs < 0 || spec.MaxOps < 0 || spec.Labels < 0 || spec.RelTypes < 0 || spec.PropKeys < 0 ||
		spec.Keys < 0 || spec.MaxValueBytes < 0 || spec.MinWeight > spec.MaxWeight {
		panic("randgen: invalid WorkloadSpec")
	}
	w := newWorkloadGen(r, &spec)
	out := make([]Tx, 0, spec.Txs)
	for range spec.Txs {
		if r.Float64() < spec.DDLProb {
			if d := w.ddl(); d != nil {
				out = append(out, Tx{DDL: d})
				continue
			}
		}
		out = append(out, w.tx())
	}
	return out
}

// holdKey is a (label, UniqueKey value) pair a node holds.
type holdKey struct {
	label string
	v     int64
}

// indexKey identifies a property index.
type indexKey struct {
	entity      record.SchemaEntity
	token, prop string
}

// wNode is the model of one live node.
type wNode struct {
	key    string // "" for a node created without a key
	labels []string
	props  []string // property keys held, UniqueKey excluded
	uk     int64
	hasUK  bool
	deg    int // relationship endpoints at this node; a self-loop counts twice
}

// wRel is the model of one live relationship.
type wRel struct {
	src, dst Handle
	props    []string
}

// staleRef is an entity deleted by the current transaction.
type staleRef struct {
	h     Handle
	isRel bool
	key   string
}

// maxRecent bounds the recently touched entities remembered.
const maxRecent = 16

// workloadGen is the generator state: vocabularies, the dry-run model and the
// current transaction's undo log.
type workloadGen struct {
	r                       *rand.Rand
	spec                    WorkloadSpec
	labels, types, propKeys []string
	keys                    []string
	pg                      *propGen
	wlo, whi                int64

	nodes             map[Handle]*wNode
	rels              map[Handle]*wRel
	liveNodes         []Handle
	liveRels          []Handle
	keyed             map[string]Handle
	nextNode, nextRel Handle
	recentN, recentR  []Handle
	unique            map[string]bool
	indexed           map[indexKey]bool
	ddlSeq            int
	lastSrc, lastDst  Handle
	hasLast           bool

	undo     []func()
	released map[holdKey]bool
	stale    []staleRef
}

// newWorkloadGen returns a generator for spec.
func newWorkloadGen(r *rand.Rand, spec *WorkloadSpec) *workloadGen {
	maxBytes := orDefault(spec.MaxValueBytes, 64)
	w := &workloadGen{
		r: r, spec: *spec,
		labels:   vocabulary(r, "L", spec.Labels),
		types:    vocabulary(r, "T", spec.RelTypes),
		propKeys: vocabulary(r, "p", spec.PropKeys),
		keys:     vocabulary(r, "k", spec.Keys),
		wlo:      spec.MinWeight, whi: spec.MaxWeight,
		nodes:    make(map[Handle]*wNode),
		rels:     make(map[Handle]*wRel),
		keyed:    make(map[string]Handle),
		unique:   make(map[string]bool),
		indexed:  make(map[indexKey]bool),
		released: make(map[holdKey]bool),
	}
	if w.wlo == 0 && w.whi == 0 {
		w.whi = 1000
	}
	w.pg = newPropGen(w.propKeys, 0.25, maxBytes)
	return w
}

// tx generates one transaction and applies it to the model (or undoes it).
func (w *workloadGen) tx() Tx {
	r := w.r
	maxOps := orDefault(w.spec.MaxOps, 8)
	n := 1 + r.IntN(min(3, maxOps))
	if Bool(r) {
		n = 1 + r.IntN(maxOps)
	}
	t := Tx{Ops: make([]Op, 0, n), Rollback: r.Float64() < w.spec.RollbackProb}
	for range n {
		op := w.op()
		t.Ops = append(t.Ops, op)
		if op.ExpectError {
			t.Rollback = true
			break
		}
	}
	if t.Rollback {
		for i := len(w.undo) - 1; i >= 0; i-- {
			w.undo[i]()
		}
	}
	w.undo = w.undo[:0]
	clear(w.released)
	w.stale = w.stale[:0]
	return t
}

// opWeights are the relative weights of the operation kinds, indexed by kind.
var opWeights = [...]int{
	OpCreateNode: 15, OpCreateKeyedNode: 8, OpMergeNode: 6, OpCreateRel: 15,
	OpSetNodeProperty: 12, OpRemoveNodeProperty: 4, OpSetRelProperty: 6, OpRemoveRelProperty: 2,
	OpSetRelWeight: 3, OpAddLabel: 6, OpRemoveLabel: 3, OpDeleteRel: 5, OpDeleteNode: 5, OpDetachDeleteNode: 3,
}

// opWeightSum is the sum of opWeights.
var opWeightSum = func() int {
	s := 0
	for _, x := range opWeights {
		s += x
	}
	return s
}()

// staleOpPercent is the probability, in percent, that an operation of a
// transaction that deleted an entity references that entity.
const staleOpPercent = 3

// op generates one operation and applies it to the model. CreateNode is
// always applicable, so the attempts end.
func (w *workloadGen) op() Op {
	r := w.r
	if len(w.stale) > 0 && r.IntN(100) < staleOpPercent {
		return w.staleOp()
	}
	for range 8 {
		n := r.IntN(opWeightSum)
		k := OpCreateNode
		for i, x := range opWeights {
			if n < x {
				k = OpKind(i)
				break
			}
			n -= x
		}
		if op, ok := w.gen(k); ok {
			return op
		}
	}
	op, _ := w.gen(OpCreateNode)
	return op
}

// gen generates an operation of kind k; ok is false when k is not applicable
// to the model (no live entity of the needed kind, no free key, or only an
// ambiguous UNIQUE outcome).
func (w *workloadGen) gen(k OpKind) (Op, bool) {
	switch k {
	case OpCreateNode, OpCreateKeyedNode:
		return w.genCreateNode(k)
	case OpMergeNode:
		return w.genMerge(), true
	case OpCreateRel:
		return w.genCreateRel()
	case OpSetNodeProperty:
		return w.genSetNodeProp()
	case OpRemoveNodeProperty:
		return w.genRemoveNodeProp()
	case OpSetRelProperty, OpRemoveRelProperty, OpSetRelWeight:
		return w.genRelEdit(k)
	case OpAddLabel:
		return w.genAddLabel()
	case OpRemoveLabel:
		return w.genRemoveLabel()
	case OpDeleteRel:
		return w.genDeleteRel()
	default: // OpDeleteNode, OpDetachDeleteNode
		return w.genDeleteNode(k)
	}
}

// ── node creation ───────────────────────────────────────────────────────────

// genCreateNode generates a CreateNode or a CreateKeyedNode (with a key no
// live node holds).
func (w *workloadGen) genCreateNode(k OpKind) (Op, bool) {
	r := w.r
	op := Op{Kind: k}
	if k == OpCreateKeyedNode {
		key, ok := w.freeKey()
		if !ok {
			return Op{}, false
		}
		op.Key = key
	}
	op.Labels = pickDistinct(r, w.labels, r.IntN(3))
	op.Props = w.pg.props(r, r.IntN(4))
	var uk int64
	hasUK := r.IntN(3) == 0
	if hasUK {
		var violates bool
		uk, violates, hasUK = w.chooseUK(-1, op.Labels)
		if hasUK {
			op.Props = append(op.Props, paged.Property{Key: UniqueKey, Value: value.Int64Value(uk)})
			op.ExpectError = violates
		}
	}
	op.Node = w.nextNode
	w.nextNode++
	if op.ExpectError {
		return op, true
	}
	n := &wNode{key: op.Key, labels: append([]string(nil), op.Labels...), uk: uk, hasUK: hasUK}
	for _, p := range op.Props {
		if p.Key != UniqueKey {
			n.props = append(n.props, p.Key)
		}
	}
	w.addNode(op.Node, n)
	return op, true
}

// genMerge generates a MergeNode of a vocabulary key: the live node keyed so,
// or a new node with no label and no property.
func (w *workloadGen) genMerge() Op {
	key := zipf(w.r, w.keys)
	if h, ok := w.keyed[key]; ok {
		w.touchNode(h)
		return Op{Kind: OpMergeNode, Key: key, Node: h}
	}
	op := Op{Kind: OpMergeNode, Key: key, Node: w.nextNode}
	w.nextNode++
	w.addNode(op.Node, &wNode{key: key})
	return op
}

// freeKey returns a vocabulary key no live node holds.
func (w *workloadGen) freeKey() (string, bool) {
	for range 4 {
		k := zipf(w.r, w.keys)
		if _, ok := w.keyed[k]; !ok {
			return k, true
		}
	}
	for _, k := range w.keys {
		if _, ok := w.keyed[k]; !ok {
			return k, true
		}
	}
	return "", false
}

// chooseUK draws a UniqueKey value for node self (-1 for a node being
// created) carrying labels. violates reports that another live node holds it
// under a constrained label of labels. ok is false when every draw was
// ambiguous: a value self already holds, or one released by the current
// transaction (whose UNIQUE outcome the model does not decide).
func (w *workloadGen) chooseUK(self Handle, labels []string) (v int64, violates, ok bool) {
	for range uniqueValues {
		v = int64(w.r.IntN(uniqueValues))
		if n := w.nodes[self]; self >= 0 && n.hasUK && n.uk == v {
			continue
		}
		violates, ambiguous := w.ukOutcome(self, labels, v)
		if !ambiguous {
			return v, violates, true
		}
	}
	return 0, false, false
}

// ukOutcome reports whether node self holding value v under labels violates a
// UNIQUE constraint, and whether the outcome is ambiguous (the pair was
// released by the current transaction).
func (w *workloadGen) ukOutcome(self Handle, labels []string, v int64) (violates, ambiguous bool) {
	for _, l := range labels {
		if !w.unique[l] {
			continue
		}
		if w.released[holdKey{l, v}] {
			return false, true
		}
		if w.holder(l, v, self) {
			violates = true
		}
	}
	return violates, false
}

// holder reports whether a live node other than self holds v under label l.
func (w *workloadGen) holder(l string, v int64, self Handle) bool {
	for _, h := range w.liveNodes {
		n := w.nodes[h]
		if h != self && n.hasUK && n.uk == v && containsString(n.labels, l) {
			return true
		}
	}
	return false
}

// release records that node n stops holding its UniqueKey value under its
// constrained labels (or under label l only, when l is not empty).
func (w *workloadGen) release(n *wNode, l string) {
	if !n.hasUK {
		return
	}
	for _, x := range n.labels {
		if w.unique[x] && (l == "" || x == l) {
			w.released[holdKey{x, n.uk}] = true
		}
	}
}

// ── node edits ──────────────────────────────────────────────────────────────

// genSetNodeProp sets a vocabulary property, or UniqueKey a third of the
// time, on a live node.
func (w *workloadGen) genSetNodeProp() (Op, bool) {
	h, ok := w.pickNode()
	if !ok {
		return Op{}, false
	}
	r := w.r
	n := w.nodes[h]
	op := Op{Kind: OpSetNodeProperty, Node: h}
	if r.IntN(3) != 0 {
		op.PropKey = zipf(r, w.propKeys)
		op.Value = w.pg.value(r, op.PropKey)
		if !containsString(n.props, op.PropKey) {
			w.setNode(h, func(n *wNode) { n.props = append(n.props, op.PropKey) })
		}
		return op, true
	}
	v, violates, ok := w.chooseUK(h, n.labels)
	if !ok {
		return Op{}, false
	}
	op.PropKey, op.Value, op.ExpectError = UniqueKey, value.Int64Value(v), violates
	if !violates {
		w.release(n, "")
		w.setNode(h, func(n *wNode) { n.uk, n.hasUK = v, true })
	}
	return op, true
}

// genRemoveNodeProp removes a property of a live node: one it holds, or,
// rarely, a vocabulary key it may not hold (a no-op).
func (w *workloadGen) genRemoveNodeProp() (Op, bool) {
	h, ok := w.pickNode()
	if !ok {
		return Op{}, false
	}
	r := w.r
	n := w.nodes[h]
	op := Op{Kind: OpRemoveNodeProperty, Node: h}
	switch {
	case n.hasUK && r.IntN(3) == 0:
		op.PropKey = UniqueKey
		w.release(n, "")
		w.setNode(h, func(n *wNode) { n.hasUK, n.uk = false, 0 })
	case len(n.props) > 0 && r.IntN(4) != 0:
		op.PropKey = n.props[r.IntN(len(n.props))]
		w.setNode(h, func(n *wNode) { n.props = removeString(n.props, op.PropKey) })
	default:
		op.PropKey = zipf(r, w.propKeys)
		if containsString(n.props, op.PropKey) {
			w.setNode(h, func(n *wNode) { n.props = removeString(n.props, op.PropKey) })
		}
	}
	return op, true
}

// genAddLabel adds a label to a live node.
func (w *workloadGen) genAddLabel() (Op, bool) {
	h, ok := w.pickNode()
	if !ok {
		return Op{}, false
	}
	n := w.nodes[h]
	l := zipf(w.r, w.labels)
	op := Op{Kind: OpAddLabel, Node: h, Label: l}
	if containsString(n.labels, l) {
		return op, true // the engine reports false and changes nothing
	}
	if n.hasUK {
		violates, ambiguous := w.ukOutcome(h, []string{l}, n.uk)
		if ambiguous {
			return Op{}, false
		}
		if violates {
			op.ExpectError = true
			return op, true
		}
	}
	w.setNode(h, func(n *wNode) { n.labels = append(n.labels, l) })
	return op, true
}

// genRemoveLabel removes a label from a live node: one it carries, or a
// vocabulary label it may not carry (a no-op).
func (w *workloadGen) genRemoveLabel() (Op, bool) {
	h, ok := w.pickNode()
	if !ok {
		return Op{}, false
	}
	r := w.r
	n := w.nodes[h]
	l := zipf(r, w.labels)
	if len(n.labels) > 0 && r.IntN(4) != 0 {
		l = n.labels[r.IntN(len(n.labels))]
	}
	if containsString(n.labels, l) {
		w.release(n, l)
		w.setNode(h, func(n *wNode) { n.labels = removeString(n.labels, l) })
	}
	return Op{Kind: OpRemoveLabel, Node: h, Label: l}, true
}

// ── relationships ───────────────────────────────────────────────────────────

// genCreateRel creates a relationship between live nodes: a self-loop or a
// repeat of the previous relationship's endpoints a tenth of the time each.
func (w *workloadGen) genCreateRel() (Op, bool) {
	r := w.r
	if len(w.liveNodes) == 0 {
		return Op{}, false
	}
	src, _ := w.pickNode()
	dst, _ := w.pickNode()
	switch x := r.IntN(10); {
	case x == 0:
		dst = src
	case x == 1 && w.hasLast && w.nodes[w.lastSrc] != nil && w.nodes[w.lastDst] != nil:
		src, dst = w.lastSrc, w.lastDst
	}
	op := Op{
		Kind: OpCreateRel, Rel: w.nextRel, Src: src, Dst: dst,
		RelType: zipf(r, w.types), Weight: Int64(r, w.wlo, w.whi), Props: w.pg.props(r, r.IntN(3)),
	}
	w.nextRel++
	rel := &wRel{src: src, dst: dst}
	for _, p := range op.Props {
		rel.props = append(rel.props, p.Key)
	}
	w.addRel(op.Rel, rel)
	w.lastSrc, w.lastDst, w.hasLast = src, dst, true
	return op, true
}

// genRelEdit sets or removes a property, or sets the weight, of a live
// relationship.
func (w *workloadGen) genRelEdit(k OpKind) (Op, bool) {
	h, ok := w.pickRel()
	if !ok {
		return Op{}, false
	}
	r := w.r
	rel := w.rels[h]
	op := Op{Kind: k, Rel: h}
	switch k {
	case OpSetRelProperty:
		op.PropKey = zipf(r, w.propKeys)
		op.Value = w.pg.value(r, op.PropKey)
		if !containsString(rel.props, op.PropKey) {
			w.setRel(h, func(x *wRel) { x.props = append(x.props, op.PropKey) })
		}
	case OpRemoveRelProperty:
		op.PropKey = zipf(r, w.propKeys)
		if len(rel.props) > 0 && r.IntN(4) != 0 {
			op.PropKey = rel.props[r.IntN(len(rel.props))]
		}
		if containsString(rel.props, op.PropKey) {
			w.setRel(h, func(x *wRel) { x.props = removeString(x.props, op.PropKey) })
		}
	default:
		op.Weight = Int64(r, w.wlo, w.whi)
	}
	return op, true
}

// genDeleteRel deletes a live relationship.
func (w *workloadGen) genDeleteRel() (Op, bool) {
	h, ok := w.pickRel()
	if !ok {
		return Op{}, false
	}
	w.removeRel(h)
	return Op{Kind: OpDeleteRel, Rel: h}, true
}

// genDeleteNode deletes a live node. DeleteNode prefers a node without
// relationships four times in five; one with relationships is expected to
// fail. DetachDeleteNode deletes the node's relationships first.
func (w *workloadGen) genDeleteNode(k OpKind) (Op, bool) {
	h, ok := w.pickNode()
	if !ok {
		return Op{}, false
	}
	if k == OpDeleteNode && w.nodes[h].deg > 0 && w.r.IntN(5) != 0 {
		for _, x := range w.liveNodes {
			if w.nodes[x].deg == 0 {
				h = x
				break
			}
		}
	}
	op := Op{Kind: k, Node: h}
	if k == OpDeleteNode && w.nodes[h].deg > 0 {
		op.ExpectError = true
		return op, true
	}
	if k == OpDetachDeleteNode {
		for _, rh := range append([]Handle(nil), w.liveRels...) {
			if rel := w.rels[rh]; rel.src == h || rel.dst == h {
				w.removeRel(rh)
			}
		}
	}
	w.removeNode(h)
	return op, true
}

// staleOp references an entity the current transaction deleted, with an
// operation the engine refuses for a deleted entity.
func (w *workloadGen) staleOp() Op {
	r := w.r
	s := w.stale[r.IntN(len(w.stale))]
	if s.isRel {
		return Op{Kind: OpDeleteRel, Rel: s.h, ExpectError: true}
	}
	switch r.IntN(4) {
	case 0:
		return Op{Kind: OpSetNodeProperty, Node: s.h, PropKey: zipf(r, w.propKeys), Value: value.Int64Value(Int64(r, -8, 8)), ExpectError: true}
	case 1:
		return Op{Kind: OpAddLabel, Node: s.h, Label: zipf(r, w.labels), ExpectError: true}
	case 2:
		return Op{Kind: OpDeleteNode, Node: s.h, ExpectError: true}
	default:
		op := Op{
			Kind: OpCreateRel, Rel: w.nextRel, Src: s.h, Dst: s.h,
			RelType: zipf(r, w.types), Weight: Int64(r, w.wlo, w.whi), ExpectError: true,
		}
		if o, ok := w.pickNode(); ok {
			if Bool(r) {
				op.Dst = o
			} else {
				op.Src, op.Dst = o, s.h
			}
		}
		w.nextRel++
		return op
	}
}

// ── schema changes ──────────────────────────────────────────────────────────

// ddl generates a schema change, or nil when no new one is available: a
// property index (two times in three) on a (token, key) not yet indexed, or
// a UNIQUE constraint on UniqueKey for a label not yet constrained, expected
// to fail when the committed data already holds a duplicate.
func (w *workloadGen) ddl() *DDL {
	r := w.r
	w.ddlSeq++
	if r.IntN(3) != 0 {
		for range 4 {
			ik := indexKey{entity: record.SchemaNodes, token: zipf(r, w.labels), prop: zipf(r, w.propKeys)}
			kind := uint8(1) // 1 hash, 2 btree
			if Bool(r) {
				kind = 2
			}
			if Bool(r) {
				ik.entity, ik.token = record.SchemaRelationships, zipf(r, w.types)
				kind += 2 // 3 relationship hash, 4 relationship btree
			}
			if w.indexed[ik] {
				continue
			}
			w.indexed[ik] = true
			return &DDL{Index: &paged.IndexSpec{
				Name: "idx" + strconv.Itoa(w.ddlSeq), Token: ik.token, PropKey: ik.prop, Entity: ik.entity, Kind: kind,
			}}
		}
		return nil
	}
	for range 4 {
		l := zipf(r, w.labels)
		if w.unique[l] {
			continue
		}
		d := &DDL{Constraint: &paged.ConstraintSpec{
			Name: "uc" + strconv.Itoa(w.ddlSeq), Token: l, PropKey: UniqueKey,
			Entity: record.SchemaNodes, Kind: index.ConstraintUnique,
		}}
		seen := make(map[int64]bool)
		for _, h := range w.liveNodes {
			n := w.nodes[h]
			if n.hasUK && containsString(n.labels, l) {
				if seen[n.uk] {
					d.ExpectError = true
					break
				}
				seen[n.uk] = true
			}
		}
		if !d.ExpectError {
			w.unique[l] = true
		}
		return d
	}
	return nil
}

// ── model mutations (undone on rollback) ────────────────────────────────────

// pickNode returns a live node: a recently touched one a quarter of the time
// when one is live, otherwise a uniform one.
func (w *workloadGen) pickNode() (Handle, bool) {
	h, ok := w.pick(w.recentN, w.liveNodes, func(h Handle) bool { return w.nodes[h] != nil })
	if ok {
		w.touchNode(h)
	}
	return h, ok
}

// pickRel is [workloadGen.pickNode] for relationships.
func (w *workloadGen) pickRel() (Handle, bool) {
	h, ok := w.pick(w.recentR, w.liveRels, func(h Handle) bool { return w.rels[h] != nil })
	if ok {
		w.recentR = touch(w.recentR, h)
	}
	return h, ok
}

// pick returns a live entity of live, from recent a quarter of the time.
func (w *workloadGen) pick(recent, live []Handle, isLive func(Handle) bool) (Handle, bool) {
	if len(live) == 0 {
		return 0, false
	}
	if len(recent) > 0 && w.r.IntN(4) == 0 {
		if h := recent[w.r.IntN(len(recent))]; isLive(h) {
			return h, true
		}
	}
	return live[w.r.IntN(len(live))], true
}

// touchNode records h as recently touched.
func (w *workloadGen) touchNode(h Handle) { w.recentN = touch(w.recentN, h) }

// touch appends h to the bounded recent list, dropping the oldest entry.
func touch(recent []Handle, h Handle) []Handle {
	if len(recent) == maxRecent {
		copy(recent, recent[1:])
		recent = recent[:maxRecent-1]
	}
	return append(recent, h)
}

// addNode makes node h live.
func (w *workloadGen) addNode(h Handle, n *wNode) {
	w.nodes[h] = n
	w.liveNodes = append(w.liveNodes, h)
	if n.key != "" {
		w.keyed[n.key] = h
		w.dropStaleKey(n.key)
	}
	w.touchNode(h)
	w.undo = append(w.undo, func() {
		delete(w.nodes, h)
		w.liveNodes = removeHandle(w.liveNodes, h)
		if n.key != "" {
			delete(w.keyed, n.key)
		}
	})
}

// dropStaleKey forgets a stale node keyed key: a CreateKeyedNode or MergeNode
// of a key deleted by the same transaction revives the same node id, so the
// stale handle would no longer reference a deleted node.
func (w *workloadGen) dropStaleKey(key string) {
	out := w.stale[:0]
	for _, s := range w.stale {
		if s.isRel || s.key != key {
			out = append(out, s)
		}
	}
	w.stale = out
}

// removeNode deletes node h, which has no relationship.
func (w *workloadGen) removeNode(h Handle) {
	n := w.nodes[h]
	w.release(n, "")
	delete(w.nodes, h)
	w.liveNodes = removeHandle(w.liveNodes, h)
	if n.key != "" {
		delete(w.keyed, n.key)
	}
	w.stale = append(w.stale, staleRef{h: h, key: n.key})
	w.undo = append(w.undo, func() {
		w.nodes[h] = n
		w.liveNodes = append(w.liveNodes, h)
		if n.key != "" {
			w.keyed[n.key] = h
		}
	})
}

// setNode applies edit to a copy of node h's model.
func (w *workloadGen) setNode(h Handle, edit func(*wNode)) {
	old := w.nodes[h]
	n := *old
	n.labels = append([]string(nil), old.labels...)
	n.props = append([]string(nil), old.props...)
	edit(&n)
	w.nodes[h] = &n
	w.undo = append(w.undo, func() { w.nodes[h] = old })
}

// addRel makes relationship h live.
func (w *workloadGen) addRel(h Handle, rel *wRel) {
	w.rels[h] = rel
	w.liveRels = append(w.liveRels, h)
	w.recentR = touch(w.recentR, h)
	w.setNode(rel.src, func(n *wNode) { n.deg++ })
	w.setNode(rel.dst, func(n *wNode) { n.deg++ })
	w.undo = append(w.undo, func() {
		delete(w.rels, h)
		w.liveRels = removeHandle(w.liveRels, h)
	})
}

// removeRel deletes relationship h.
func (w *workloadGen) removeRel(h Handle) {
	rel := w.rels[h]
	delete(w.rels, h)
	w.liveRels = removeHandle(w.liveRels, h)
	w.setNode(rel.src, func(n *wNode) { n.deg-- })
	w.setNode(rel.dst, func(n *wNode) { n.deg-- })
	w.stale = append(w.stale, staleRef{h: h, isRel: true})
	w.undo = append(w.undo, func() {
		w.rels[h] = rel
		w.liveRels = append(w.liveRels, h)
	})
}

// setRel applies edit to a copy of relationship h's model.
func (w *workloadGen) setRel(h Handle, edit func(*wRel)) {
	old := w.rels[h]
	x := *old
	x.props = append([]string(nil), old.props...)
	edit(&x)
	w.rels[h] = &x
	w.undo = append(w.undo, func() { w.rels[h] = old })
}

// removeHandle returns s without h, preserving order.
func removeHandle(s []Handle, h Handle) []Handle {
	for i, x := range s {
		if x == h {
			return append(s[:i], s[i+1:]...)
		}
	}
	return s
}

// removeString returns a copy of s without x.
func removeString(s []string, x string) []string {
	out := make([]string, 0, len(s))
	for _, e := range s {
		if e != x {
			out = append(out, e)
		}
	}
	return out
}
