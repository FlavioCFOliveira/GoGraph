package expr

import "fmt"

// partial.go — entity values that hold only some of their properties (rmp
// #3831).
//
// The engine binds a variable that an expression reads only through id(),
// labels(), type() and named properties to a value carrying just those parts. A
// property the engine did not load must never read as null: null is the answer
// for a property the entity does not have, and a query that confuses the two
// returns wrong rows without an error. A value marked partial therefore holds
// null under every key that was looked for and not found, and reading a key it
// does not hold is an [EvalError].

// markPartialNode returns v marked partial. The engine reaches it through
// internal/exprseam.
func markPartialNode(v NodeValue) NodeValue {
	v.partial = true
	return v
}

// markPartialRel is [markPartialNode] for a relationship.
func markPartialRel(v RelationshipValue) RelationshipValue {
	v.partial = true
	return v
}

// entityProperty reads key from the property map of an entity value: null when
// the entity does not have the property, an error when the value is partial and
// the property was not loaded.
func entityProperty(props MapValue, key string, partial bool) (Value, error) {
	if v, ok := props[key]; ok {
		return v, nil
	}
	if partial {
		return nil, &EvalError{Msg: fmt.Sprintf("internal error: property %q was read but not loaded", key)}
	}
	return Null, nil
}
