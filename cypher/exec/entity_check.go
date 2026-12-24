package exec

import (
	"context"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// EntityKind is what a pattern asks of a variable that is bound before it.
type EntityKind uint8

const (
	// EntityNode asks for a node.
	EntityNode EntityKind = iota
	// EntityRelationship asks for a relationship.
	EntityRelationship
	// EntityRelationshipList asks for a list of relationships (`[rs*]`).
	EntityRelationshipList
)

// String returns the name an error gives the kind.
func (k EntityKind) String() string {
	switch k {
	case EntityNode:
		return "Node"
	case EntityRelationship:
		return "Relationship"
	default:
		return "List of Relationships"
	}
}

// CheckEntity returns an InvalidArgumentType error when v, the value of the variable
// name, is not what a pattern asks of it. A null is no error: it matches nothing. An
// Integer is a number here, never the id of an entity; a caller whose value may be a
// raw id must tell the two apart before the call.
func CheckEntity(name string, v expr.Value, want EntityKind) error {
	if v == nil || expr.IsNull(v) {
		return nil
	}
	switch v := v.(type) {
	case expr.NodeValue, *expr.LazyNodeValue:
		if want == EntityNode {
			return nil
		}
	case expr.RelationshipValue, *expr.LazyRelationshipValue:
		if want == EntityRelationship {
			return nil
		}
	case expr.ListValue:
		if want != EntityRelationshipList {
			break
		}
		for _, el := range v {
			if err := CheckEntity(name, el, EntityRelationship); err != nil {
				return err
			}
		}
		return nil
	}
	return &expr.EvalError{Msg: fmt.Sprintf("InvalidArgumentType: a pattern names %q as a %s, but its value is of type %s", name, want, v.Kind())}
}

// EntityColumn is one column [EntityCheck] checks.
type EntityColumn struct {
	Name string
	Col  int
	Kind EntityKind
}

// EntityCheck passes its input's rows on and fails on the first with a column that
// does not hold the entity a pattern above names it as; see [CheckEntity].
//
// EntityCheck is NOT safe for concurrent use; it is driven by one goroutine.
type EntityCheck struct {
	input Operator
	cols  []EntityColumn
}

// NewEntityCheck returns the check of cols over input's rows. No column may hold a
// raw id.
func NewEntityCheck(input Operator, cols []EntityColumn) *EntityCheck {
	return &EntityCheck{input: input, cols: cols}
}

// Init implements [Operator].
func (op *EntityCheck) Init(ctx context.Context) error { return op.input.Init(ctx) }

// Next implements [Operator].
func (op *EntityCheck) Next(out *Row) (bool, error) {
	ok, err := op.input.Next(out)
	if err != nil || !ok {
		return false, err
	}
	for i := range op.cols {
		c := &op.cols[i]
		if c.Col < len(*out) {
			if err := CheckEntity(c.Name, (*out)[c.Col], c.Kind); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// Close implements [Operator].
func (op *EntityCheck) Close() error { return op.input.Close() }

// readsNoStorage marks the operator for db-hits: it reads its input's cells only.
func (op *EntityCheck) readsNoStorage() {}

// PlanChildren reports the input.
func (op *EntityCheck) PlanChildren() []Operator { return []Operator{op.input} }

// PlanDetail names the checked variables.
func (op *EntityCheck) PlanDetail() string {
	names := make([]string, len(op.cols))
	for i := range op.cols {
		names[i] = op.cols[i].Name
	}
	return strings.Join(names, ", ")
}
