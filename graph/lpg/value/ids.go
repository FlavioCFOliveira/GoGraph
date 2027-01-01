package value

// LabelID is the compact identifier of an interned label or relationship
// type name.
type LabelID uint32

// SchemaValidator is the per-property schema hook: Validate receives the
// property name and the value about to be written and returns a non-nil
// error to reject the write. It enforces per-value typing only; whole-node
// invariants are [NodeValidator]'s. It can run more than once for one write.
//
// Implementations must be safe for concurrent use.
type SchemaValidator interface {
	Validate(propertyName string, value PropertyValue) error
}

// NodeValidator is the optional whole-node hook of a [SchemaValidator]:
// ValidateNode receives a node's complete label set and property bag and
// returns a non-nil error to reject it (required-property existence).
//
// Implementations must be safe for concurrent use.
type NodeValidator interface {
	ValidateNode(labels []string, props map[string]PropertyValue) error
}
