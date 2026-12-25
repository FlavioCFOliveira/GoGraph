package index

// constraint.go — the constraints of the paged engine (sprint 382 task 3441,
// catalogue need N58; docs/storage-format-v1.md §12.3, §12.6; gap analysis
// §3.3 UNIQUE; decisions D9a, D10a, D19, D25). It re-hosts the three kinds the
// current engine enforces (cypher/exec/constraints.go,
// cypher/exec/constraint_property_type.go, cypher/constraint_check.go) on the
// paged stores; the current engine is unchanged (D16a).
//
// # Responsibility
//
// This file owns the RAM catalogue of the constraint definitions of the
// schema store ([Constraints]: loaded with [Constraints.Load], changed with
// [Constraints.Add] and [Constraints.Remove] by the schema layer when a DDL
// transaction commits), the typed violation ([ConstraintError]) and the NOT
// NULL and property-type checks ([Constraints.CheckSet],
// [Constraints.CheckEntity]). unique.go owns the UNIQUE insert.
//
// # Boundaries
//
// It does not own the schema records (store/record.SchemaStore), the
// creation, population and drop of backing trees (the schema layer), the
// validation of pre-existing data when a constraint is created, the choice of
// which entities a transaction must check at commit (the Cypher write
// surface, task 3450, which knows the entities it touched), or the attempt
// loop that waits out a blocker (the engine, graph/mvcc.WaitTable).
//
// # Why the current engine's machinery has no counterpart here
//
// The current engine needs the per-node constraint stamp
// (graph/lpg/mvcc_constraintversion.go) because labels and properties are
// separate versioned substores, so two transactions can each write one half
// of a NOT NULL invariant without conflicting. A paged node record carries
// labels and properties in one version (D8b) and the node is the unit of
// conflict (D19), so that write skew is unreachable by construction and the
// commit-time check of the node's final state ([Constraints.CheckEntity]) is
// sufficient. The UNIQUE value-sets, their deferred releases
// (exec.ConstraintTxn) and the reservation journal have no counterpart
// either: an index entry is the reservation, its IDXINS undo record rolls it
// back, and a release is a new record version that leaves the entry a dead
// candidate (D9a), so a rollback never writes shared state a peer changed.

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// ErrConstraintViolation is the sentinel every [ConstraintError] wraps: a
// write would leave an entity violating a declared constraint.
var ErrConstraintViolation = errors.New("index: constraint violation")

// ConstraintKind is the kind of a constraint: the subKind byte of its schema
// record (§12.3), numbered as cypher.ConstraintKind.
//
// A ConstraintKind is a plain value and safe for concurrent use.
type ConstraintKind uint8

// Constraint kinds.
const (
	// ConstraintUnique: at most one entity with the token holds a given value
	// of the property (openCypher equality; null is not constrained).
	ConstraintUnique ConstraintKind = 1
	// ConstraintNotNull: every entity with the token holds the property.
	ConstraintNotNull ConstraintKind = 2
	// ConstraintPropertyType: every entity with the token that holds the
	// property holds a value of the declared type; an absent value conforms.
	ConstraintPropertyType ConstraintKind = 3
)

// String returns the kind's name as the current engine's violations spell it.
func (k ConstraintKind) String() string {
	switch k {
	case ConstraintUnique:
		return "UNIQUE"
	case ConstraintNotNull:
		return "NOT NULL"
	case ConstraintPropertyType:
		return "PROPERTY TYPE"
	}
	return fmt.Sprintf("ConstraintKind(%d)", uint8(k))
}

// ViolationReason says which rule a [ConstraintError] reports.
//
// A ViolationReason is a plain value and safe for concurrent use.
type ViolationReason uint8

// Violation reasons.
const (
	// ReasonDuplicate: another entity holds an equal value (UNIQUE).
	ReasonDuplicate ViolationReason = iota + 1
	// ReasonNullValue: a write sets the property to null (NOT NULL, checked at
	// the write; the current engine's "value is null").
	ReasonNullValue
	// ReasonMissing: the entity's final state lacks the property (NOT NULL,
	// checked at commit).
	ReasonMissing
	// ReasonType: the entity's final state holds a value of another type
	// (PROPERTY TYPE, checked at commit).
	ReasonType
)

// Constraint is one constraint definition in force, as the catalogue holds
// it. A UNIQUE constraint carries its backing property index.
//
// A Constraint is immutable once returned and safe for concurrent use.
type Constraint struct {
	// Name is the constraint name (the schema record's name).
	Name string
	// Index is the backing property index of a UNIQUE constraint; nil for
	// the other kinds.
	Index *PropIndex
	// Type is the declared type of a PROPERTY TYPE constraint; zero otherwise.
	Type proptype.Type
	// SchemaID is the schema record id.
	SchemaID uint32
	// Token is the label (EntityNode) or relationship type (EntityRel).
	Token uint32
	// PropKey is the constrained property-key token id.
	PropKey uint32
	// Entity is the entity kind.
	Entity Entity
	// Kind is the constraint kind.
	Kind ConstraintKind
	// gen is the catalogue generation that added the constraint.
	gen uint64
}

// ConstraintError is a constraint violation: which constraint, which rule,
// which entity and which value. It wraps [ErrConstraintViolation]. The Cypher
// layer renders it with names (cypher/exec.FromPagedConstraintError).
//
// A ConstraintError is immutable once returned and safe for concurrent reads.
type ConstraintError struct {
	// Constraint is the violated constraint.
	Constraint *Constraint
	// Value is the offending value: the duplicate value (ReasonDuplicate),
	// the value of the wrong type (ReasonType); null otherwise.
	Value value.PropertyValue
	// EntityID is the entity whose write or final state violates it.
	EntityID uint64
	// Holder is the entity that already holds the value (ReasonDuplicate);
	// 0 otherwise.
	Holder uint64
	// EntityKey and HolderKey are the keys of the nodes EntityID and Holder, quoted, and cut
	// when they are long; "" when the check did not know them, or for a relationship.
	EntityKey, HolderKey string
	// Reason is the rule that was violated.
	Reason ViolationReason
}

// Error implements error.
func (e *ConstraintError) Error() string {
	c := e.Constraint
	switch e.Reason {
	case ReasonDuplicate:
		return fmt.Sprintf("index: constraint violation: %s constraint %q (token %d, property key %d): %s holds the value of %s",
			c.Kind, c.Name, c.Token, c.PropKey, entityName(e.EntityKey, e.EntityID), entityName(e.HolderKey, e.Holder))
	case ReasonType:
		return fmt.Sprintf("index: constraint violation: %s constraint %q (token %d, property key %d): %s holds a value of type %s, not %s",
			c.Kind, c.Name, c.Token, c.PropKey, entityName(e.EntityKey, e.EntityID), proptype.ValueTypeName(e.Value), c.Type.String())
	default:
		return fmt.Sprintf("index: constraint violation: %s constraint %q (token %d, property key %d): property is null on %s",
			c.Kind, c.Name, c.Token, c.PropKey, entityName(e.EntityKey, e.EntityID))
	}
}

// entityName names an entity by its key, or by its id without one.
func entityName(key string, id uint64) string {
	if key != "" {
		return "node " + key
	}
	return fmt.Sprintf("entity %d", id)
}

// Unwrap returns [ErrConstraintViolation].
func (e *ConstraintError) Unwrap() error { return ErrConstraintViolation }

// ConstraintsConfig configures [NewConstraints]. Every field is required
// except Stripes.
//
// A ConstraintsConfig is a plain value; NewConstraints keeps the pointers.
type ConstraintsConfig struct {
	// Indexes are the store's indexes; UNIQUE constraints register their
	// backing trees there.
	Indexes *Indexes
	// Status resolves the stamps of the record versions a UNIQUE check
	// classifies.
	Status *mvcc.CommitStatus
	// Stripes is the number of value stripes that serialise the UNIQUE
	// inserts of equal values, a power of two in [1, MaxStripes]; 0 selects
	// DefaultStripes.
	Stripes int
}

// constraintCatalog is an immutable view of the constraints in force.
type constraintCatalog struct {
	byID map[uint32]*Constraint
	// byToken lists, per entity kind and token, the constraints scoped to it.
	byToken [2]map[uint32][]*Constraint
	// byTree maps a backing tree id to its UNIQUE constraint.
	byTree map[uint32]*Constraint
	// checkTokens lists, per entity kind and in ascending order, the tokens
	// that carry a NOT NULL or PROPERTY TYPE constraint.
	checkTokens [2][]uint32
	// checked counts the NOT NULL and PROPERTY TYPE constraints.
	checked int
	// unique counts the UNIQUE constraints.
	unique int
}

// Constraints is the catalogue of the constraints of one paged store and
// their enforcement: the UNIQUE insert (unique.go), the NOT NULL write check
// and the commit-time check of an entity's final state.
//
// Constraints is safe for concurrent use by any number of goroutines. Reads
// of the catalogue are one atomic load; [Constraints.Add] and
// [Constraints.Remove] serialise on a mutex no checker takes. A UNIQUE insert
// serialises with the inserts of equal values on one of a fixed number of
// value stripes (see unique.go).
type Constraints struct {
	x      *Indexes
	status *mvcc.CommitStatus
	seed   maphash.Seed

	regMu sync.Mutex
	cat   atomic.Pointer[constraintCatalog]
	gen   atomic.Uint64

	values []valueLock
	vmask  uint64

	scratch sync.Pool // *uniqueScratch
}

// NewConstraints returns an empty catalogue over cfg. It fails with an error
// wrapping [ErrInvalidConfig] for a missing component or an invalid stripe
// count.
func NewConstraints(cfg ConstraintsConfig) (*Constraints, error) {
	if cfg.Indexes == nil || cfg.Status == nil {
		return nil, fmt.Errorf("%w: constraints need the indexes and the commit-status table", ErrInvalidConfig)
	}
	n := cfg.Stripes
	if n == 0 {
		n = DefaultStripes
	}
	if n < 1 || n > MaxStripes || bits.OnesCount(uint(n)) != 1 {
		return nil, fmt.Errorf("%w: %d value stripes (a power of two in [1, %d])", ErrInvalidConfig, cfg.Stripes, MaxStripes)
	}
	c := &Constraints{
		x: cfg.Indexes, status: cfg.Status, seed: maphash.MakeSeed(),
		values: make([]valueLock, n), vmask: uint64(n - 1),
	}
	for i := range c.values {
		c.values[i] = make(valueLock, 1)
	}
	c.cat.Store(&constraintCatalog{
		byID:    map[uint32]*Constraint{},
		byToken: [2]map[uint32][]*Constraint{{}, {}},
		byTree:  map[uint32]*Constraint{},
	})
	c.scratch.New = func() any { return newUniqueScratch() }
	return c, nil
}

// Load adds every constraint definition the schema store holds in its newest
// committed state (store/record.SchemaStore.All) with [Constraints.Add]. The
// schema layer calls it once at open, after recovery, before the store serves
// writes.
func (c *Constraints) Load(ctx context.Context, schema *record.SchemaStore) error {
	if schema == nil {
		return fmt.Errorf("%w: loading constraints needs the schema store", ErrInvalidConfig)
	}
	for def, err := range schema.All(ctx) {
		if err != nil {
			return err
		}
		if def.Kind != record.SchemaConstraint {
			continue
		}
		if _, err := c.Add(ctx, def); err != nil {
			return err
		}
	}
	return nil
}

// Add puts the constraint def describes in force and returns it: a UNIQUE
// constraint registers its backing tree with [Indexes.Register]. A definition
// in state POPULATING is enforced as soon as it is added, so writers that run
// while its pre-existing data is validated already respect it; a FAILED one
// is not added (nil, nil). Adding a schema id again returns the constraint in
// force when the definition is the same, and an error wrapping
// [ErrInvalidConfig] otherwise. It fails with an error wrapping
// ErrInvalidConfig for a definition that is not a node or relationship
// constraint of a known kind, a UNIQUE constraint without a backing tree, or
// a property type the type language refuses, and with the errors of
// Indexes.Register.
func (c *Constraints) Add(ctx context.Context, def record.SchemaDef) (*Constraint, error) {
	if def.Kind != record.SchemaConstraint {
		return nil, fmt.Errorf("%w: schema definition %d is not a constraint", ErrInvalidConfig, def.ID)
	}
	if def.State == record.SchemaFailed {
		return nil, nil
	}
	e, ok := constraintEntity(def.Entity)
	if !ok || def.PropKeyID == record.NoPropKey {
		return nil, fmt.Errorf("%w: constraint %d has entity %d and property key %d", ErrInvalidConfig, def.ID, def.Entity, def.PropKeyID)
	}
	k := &Constraint{
		Name: def.Name, SchemaID: def.ID, Token: def.TokenID, PropKey: def.PropKeyID,
		Entity: e, Kind: ConstraintKind(def.SubKind),
	}
	switch k.Kind {
	case ConstraintUnique:
		if def.TreeID == 0 {
			return nil, fmt.Errorf("%w: UNIQUE constraint %d has no backing tree", ErrInvalidConfig, def.ID)
		}
		p, err := c.x.Register(ctx, PropDef{TreeID: def.TreeID, Token: def.TokenID, PropKey: def.PropKeyID, Entity: e})
		if err != nil {
			return nil, err
		}
		k.Index = p
	case ConstraintNotNull:
	case ConstraintPropertyType:
		t, err := proptype.Parse(def.TypeText)
		if err != nil {
			return nil, fmt.Errorf("%w: constraint %d: %w", ErrInvalidConfig, def.ID, err)
		}
		k.Type = t
	default:
		return nil, fmt.Errorf("%w: constraint %d has kind %d", ErrInvalidConfig, def.ID, def.SubKind)
	}
	c.regMu.Lock()
	defer c.regMu.Unlock()
	old := c.cat.Load()
	if cur, ok := old.byID[def.ID]; ok {
		if !sameConstraint(cur, k) {
			return nil, fmt.Errorf("%w: schema id %d already holds constraint %q", ErrInvalidConfig, def.ID, cur.Name)
		}
		return cur, nil
	}
	k.gen = c.gen.Load() + 1 // raised below; regMu keeps every other change out
	next := old.clone()
	next.byID[k.SchemaID] = k
	m := next.byToken[e-1]
	list := append(slices.Clip(m[k.Token]), k)
	slices.SortFunc(list, compareConstraints)
	m[k.Token] = list
	if k.Kind == ConstraintUnique {
		next.byTree[def.TreeID] = k
		next.unique++
	} else {
		next.checked++
		next.indexCheckTokens(e)
	}
	// The catalogue first, then the generation: whoever sees the generation finds the constraint
	// in [Constraints.Since]. The other way round, a commit in between missed it. A transaction
	// that starts in between records the older generation, and its commit checks once more than it
	// must (rmp #4080).
	c.cat.Store(next)
	c.gen.Store(k.gen)
	return k, nil
}

// compareConstraints orders the constraints of one token as the commit-time
// check visits them, deterministically: PROPERTY TYPE before NOT NULL (the
// current engine's order per label, cypher/constraint_check.go), then UNIQUE,
// each by property key, then schema id.
func compareConstraints(a, b *Constraint) int {
	rank := func(k ConstraintKind) int {
		switch k {
		case ConstraintPropertyType:
			return 0
		case ConstraintNotNull:
			return 1
		}
		return 2
	}
	if d := rank(a.Kind) - rank(b.Kind); d != 0 {
		return d
	}
	if a.PropKey != b.PropKey {
		if a.PropKey < b.PropKey {
			return -1
		}
		return 1
	}
	if a.SchemaID < b.SchemaID {
		return -1
	}
	if a.SchemaID > b.SchemaID {
		return 1
	}
	return 0
}

// indexCheckTokens rebuilds the ascending list of the tokens of entity kind e
// that carry a NOT NULL or PROPERTY TYPE constraint.
func (c *constraintCatalog) indexCheckTokens(e Entity) {
	var out []uint32
	for token, list := range c.byToken[e-1] {
		for _, k := range list {
			if k.Kind != ConstraintUnique {
				out = append(out, token)
				break
			}
		}
	}
	slices.Sort(out)
	c.checkTokens[e-1] = out
}

// sameConstraint reports whether a and b define the same constraint.
func sameConstraint(a, b *Constraint) bool {
	return a.Name == b.Name && a.Kind == b.Kind && a.Entity == b.Entity && a.Token == b.Token &&
		a.PropKey == b.PropKey && a.Type == b.Type && a.Index == b.Index
}

// constraintEntity maps a schema entity to an index entity kind.
func constraintEntity(e record.SchemaEntity) (Entity, bool) {
	switch e {
	case record.SchemaNodes:
		return EntityNode, true
	case record.SchemaRelationships:
		return EntityRel, true
	}
	return 0, false
}

// Remove takes constraint schemaID out of force; the schema layer calls it
// when the drop commits, before it unregisters and drops a backing tree.
// Removing an unknown id does nothing.
func (c *Constraints) Remove(schemaID uint32) {
	c.regMu.Lock()
	defer c.regMu.Unlock()
	old := c.cat.Load()
	k, ok := old.byID[schemaID]
	if !ok {
		return
	}
	next := old.clone()
	delete(next.byID, schemaID)
	m := next.byToken[k.Entity-1]
	list := slices.DeleteFunc(slices.Clone(m[k.Token]), func(q *Constraint) bool { return q == k })
	if len(list) == 0 {
		delete(m, k.Token)
	} else {
		m[k.Token] = list
	}
	if k.Kind == ConstraintUnique {
		delete(next.byTree, k.Index.def.TreeID)
		next.unique--
	} else {
		next.checked--
		next.indexCheckTokens(k.Entity)
	}
	c.gen.Add(1)
	c.cat.Store(next)
}

// clone copies c's maps (the constraint pointers are shared; slices are
// copied on write by the caller).
func (c *constraintCatalog) clone() *constraintCatalog {
	n := &constraintCatalog{
		byID:    make(map[uint32]*Constraint, len(c.byID)+1),
		byTree:  make(map[uint32]*Constraint, len(c.byTree)+1),
		checked: c.checked, unique: c.unique, checkTokens: c.checkTokens,
	}
	for k, v := range c.byID {
		n.byID[k] = v
	}
	for k, v := range c.byTree {
		n.byTree[k] = v
	}
	for i := range n.byToken {
		n.byToken[i] = make(map[uint32][]*Constraint, len(c.byToken[i])+1)
		for k, v := range c.byToken[i] {
			n.byToken[i][k] = v
		}
	}
	return n
}

// Any reports whether any constraint is in force: one atomic load, the
// zero-constraint gate of every write path.
func (c *Constraints) Any() bool {
	cat := c.cat.Load()
	return cat.unique+cat.checked > 0
}

// AnyUnique reports whether any UNIQUE constraint is in force.
func (c *Constraints) AnyUnique() bool { return c.cat.Load().unique > 0 }

// AnyChecked reports whether any NOT NULL or PROPERTY TYPE constraint is in
// force: the gate of the commit-time [Constraints.CheckEntity].
func (c *Constraints) AnyChecked() bool { return c.cat.Load().checked > 0 }

// ByID returns constraint schemaID when it is in force.
func (c *Constraints) ByID(schemaID uint32) (*Constraint, bool) {
	k, ok := c.cat.Load().byID[schemaID]
	return k, ok
}

// For returns the constraints in force for entity kind e and token (a label
// or relationship type). The slice is shared and must not be modified; it
// stays valid after a later Add or Remove.
func (c *Constraints) For(e Entity, token uint32) []*Constraint {
	if !e.valid() {
		return nil
	}
	return c.cat.Load().byToken[e-1][token]
}

// UniqueByTree returns the UNIQUE constraint backed by property-index tree
// treeID. Index maintenance (task 3444) asks it for every index it writes: an
// entry of a constraint-backing tree is inserted only through
// [Constraints.InsertUnique], never through [PropIndex.Insert], because the
// value stripe that makes the UNIQUE check exact serialises only the inserts
// that take it.
func (c *Constraints) UniqueByTree(treeID uint32) (*Constraint, bool) {
	k, ok := c.cat.Load().byTree[treeID]
	return k, ok
}

// Generation returns the catalogue generation: it grows with every Add and
// Remove. A transaction records it when it starts; at commit,
// [Constraints.Since] lists the constraints added meanwhile, against which
// the transaction re-checks the entities it wrote (the current engine's
// straddle validation, cypher/exec/constraint_straddle.go).
func (c *Constraints) Generation() uint64 { return c.gen.Load() }

// Since returns the constraints in force that were added after generation
// gen, appended to dst, in schema id order.
func (c *Constraints) Since(gen uint64, dst []*Constraint) []*Constraint {
	mark := len(dst)
	for _, k := range c.cat.Load().byID {
		if k.gen > gen {
			dst = append(dst, k)
		}
	}
	slices.SortFunc(dst[mark:], func(a, b *Constraint) int { return int(a.SchemaID) - int(b.SchemaID) })
	return dst
}

// CheckSet checks a write of property key = v on an entity of kind e that
// carries tokens: a null v (the zero PropertyValue, which removes the
// property) under a NOT NULL constraint of one of the tokens is a
// [ConstraintError] with ReasonNullValue — the current engine's write-time
// "value is null". UNIQUE is enforced by [Constraints.InsertUnique] and the
// final state by [Constraints.CheckEntity]. It allocates only when it fails.
func (c *Constraints) CheckSet(e Entity, tokens []uint32, key uint32, v value.PropertyValue, id uint64) error {
	if v.Kind() != 0 || !e.valid() {
		return nil
	}
	cat := c.cat.Load()
	if cat.checked == 0 {
		return nil
	}
	for _, t := range tokens {
		for _, k := range cat.byToken[e-1][t] {
			if k.Kind == ConstraintNotNull && k.PropKey == key {
				return &ConstraintError{Constraint: k, EntityID: id, Reason: ReasonNullValue}
			}
		}
	}
	return nil
}

// CheckEntity checks the final state of entity id of kind e — the version
// visible to s, the committing transaction's own view (its txid and
// mvcc.AllOwnWrites) — against every NOT NULL and PROPERTY TYPE constraint of
// the tokens it carries: tokens in ascending id order, and per token PROPERTY
// TYPE before NOT NULL, each by property key. An entity that
// does not exist at s is exempt. It returns the first violation as a
// [ConstraintError] (ReasonMissing or ReasonType), the store's errors, or nil.
//
// The write surface calls it at commit for every entity the transaction
// created or whose tokens or constrained properties it wrote; the node being
// the unit of conflict (D19), no concurrent transaction can change the state
// it checked before the commit is published. It allocates only to build a
// value whose type it checks, and when it fails.
func (c *Constraints) CheckEntity(ctx context.Context, e Entity, id uint64, s mvcc.Snapshot) error {
	if !e.valid() {
		return fmt.Errorf("%w: entity kind %d", ErrInvalidConfig, e)
	}
	cat := c.cat.Load()
	if cat.checked == 0 {
		return nil
	}
	sc := c.getScratch()
	defer c.putScratch(sc)
	if e == EntityRel {
		return c.checkRel(ctx, cat, sc, id, s)
	}
	return c.checkNode(ctx, cat, sc, id, s)
}

// checkRel is [Constraints.CheckEntity] for relationship id: its one type
// decides which constraints apply.
func (c *Constraints) checkRel(ctx context.Context, cat *constraintCatalog, sc *uniqueScratch, id uint64, s mvcc.Snapshot) error {
	x, l := c.x, &sc.lk
	rec, ok, err := x.vis.Rel(ctx, id, s, &l.vb)
	if err != nil || !ok {
		return err
	}
	if _, found := slices.BinarySearch(cat.checkTokens[EntityRel-1], rec.Slot.Type); !found {
		return nil
	}
	block, err := relPropBlock(ctx, x.chains, rec, &l.props)
	if err != nil {
		return err
	}
	for _, k := range cat.byToken[EntityRel-1][rec.Slot.Type] {
		if err := k.checkFinal(ctx, x, block, id); err != nil {
			return err
		}
	}
	return nil
}

// checkNode is [Constraints.CheckEntity] for node id: every constrained
// label it carries, its property block read once.
func (c *Constraints) checkNode(ctx context.Context, cat *constraintCatalog, sc *uniqueScratch, id uint64, s mvcc.Snapshot) error {
	x, l := c.x, &sc.lk
	body, ok, err := l.visibleNode(ctx, x, id, s)
	if err != nil || !ok {
		return err
	}
	var (
		block []byte
		read  bool
	)
	labels := body.Labels()
	for _, token := range cat.checkTokens[EntityNode-1] {
		has, err := nodeHasLabel(ctx, x.chains, &labels, id, token, &l.chain)
		if err != nil {
			return err
		}
		if !has {
			continue
		}
		if !read {
			if block, err = nodePropBlock(ctx, x.chains, &body, id, &l.props); err != nil {
				return err
			}
			read = true
		}
		for _, k := range cat.byToken[EntityNode-1][token] {
			if err := k.checkFinal(ctx, x, block, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkFinal checks the property block of an entity's final state against a
// NOT NULL or PROPERTY TYPE constraint k; UNIQUE passes.
func (k *Constraint) checkFinal(ctx context.Context, x *Indexes, block []byte, id uint64) error {
	if k.Kind != ConstraintNotNull && k.Kind != ConstraintPropertyType {
		return nil
	}
	pe, found, err := record.FindProp(block, k.PropKey)
	if err != nil {
		return err
	}
	if k.Kind == ConstraintNotNull {
		if !found {
			return &ConstraintError{Constraint: k, EntityID: id, Reason: ReasonMissing}
		}
		return nil
	}
	if !found {
		return nil // an absent value conforms
	}
	v, err := pe.Value(ctx, id, x.chains)
	if err != nil {
		return err
	}
	if k.Type.Accepts(v) {
		return nil
	}
	return &ConstraintError{Constraint: k, Value: v, EntityID: id, Reason: ReasonType}
}
