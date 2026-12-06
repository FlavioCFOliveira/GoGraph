package ir

// ddl_create_index.go — IR node for CREATE INDEX DDL (task-294).

// IndexType selects the backing store for a Cypher index.
type IndexType uint8

const (
	// IndexTypeHash is a hash-based exact-match index (default).
	IndexTypeHash IndexType = iota
	// IndexTypeBTree is a B-tree range-capable index.
	IndexTypeBTree
	// IndexTypeLookup is the relationship-type (LOOKUP) index over every
	// relationship type (rmp #2166): CREATE LOOKUP INDEX … ON EACH type(r).
	IndexTypeLookup
	// IndexTypeBSI is a bit-sliced index over an INTEGER node property (rmp
	// #3200): OPTIONS {indexType: 'bsi'}. It serves ranges and the sum, min,
	// max, avg and count aggregates; node scope only.
	IndexTypeBSI
)

// EntityType names what an index covers (rmp #2166).
type EntityType uint8

const (
	// EntityNode is a node-label index; the zero value, so every CreateIndex
	// built before EntityType existed is a node index.
	EntityNode EntityType = iota
	// EntityRelationship is a relationship-type index.
	EntityRelationship
)

// CreateIndex is a DDL plan node representing a Cypher CREATE INDEX statement.
//
// CreateIndex is a leaf node; it has no child plan.
type CreateIndex struct {
	// Name is the user-defined index name, or empty for an auto-named index.
	Name string
	// Label is the node label on which the index is built.
	Label string
	// Property is the node property key indexed.
	Property string
	// Entity is what the index covers. For EntityRelationship, Label holds the
	// relationship type, and Property is empty for an IndexTypeLookup index.
	Entity EntityType
	// Type is the backing index kind (hash, btree, lookup or bsi).
	Type IndexType
	// IfNotExists suppresses ErrIndexExists when the index already exists.
	IfNotExists bool
}

// NewCreateIndex creates a CreateIndex IR node.
func NewCreateIndex(name, label, property string, idxType IndexType, ifNotExists bool) *CreateIndex {
	return &CreateIndex{
		Name:        name,
		Label:       label,
		Property:    property,
		Type:        idxType,
		IfNotExists: ifNotExists,
	}
}

// Children implements LogicalPlan. CreateIndex is a leaf.
func (c *CreateIndex) Children() []LogicalPlan { return nil }

// Vars implements LogicalPlan. CreateIndex introduces no variables.
func (c *CreateIndex) Vars() []string { return nil }
