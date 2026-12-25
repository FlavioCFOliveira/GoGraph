package expr

// map.go — map projection evaluation (task-265).
//
// Implements ast.MapProjection: n {.name, .age, .*,  extra: expr}.
//
// Projection item semantics (openCypher 9 §3.5):
//
//   - Property selector  .key   — copies a single property from the subject.
//   - Star selector      .*     — copies all properties from the subject.
//   - Computed entry   key: e   — evaluates e and assigns it to key.
//   - Variable selector  var    — variable references are handled as computed
//                                  entries whose key is the variable name.
//
// Key order in the result MapValue follows the order of the items in the
// projection. Because MapValue is map[string]Value (unordered) the logical
// order is documented here but not enforced in the map; the ordered key slice
// in the returned OrderedMapValue (if needed externally) is recorded in the
// mapProjectionResult helper below.
//
// NULL subject: returns NULL per openCypher semantics. A subject that is no map, node or
// relationship is an InvalidArgumentType error, whatever the items (rmp #3920).

import (
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// evalMapProjection evaluates a [ast.MapProjection] node.
func evalMapProjection(n *ast.MapProjection, row RowContext, st *evalCallState, params map[string]Value, reg FunctionRegistry) (Value, error) {
	subject, err := evalExpr(n.Subject, row, st, params, reg)
	if err != nil {
		return nil, err
	}
	if IsNull(subject) {
		return Null, nil
	}

	// Extract the source property map from the subject.
	var srcProps MapValue
	deleted := "" // the kind of the subject when it is a deleted entity
	partial := false
	// A detached lazy node is observed whole here (rmp #3339).
	if lz, ok := subject.(*LazyNodeValue); ok {
		if nv, built := lz.Materialize(); built {
			if err := st.hold(nodeBehind(&nv, math.MaxInt64), 0); err != nil {
				return nil, err
			}
			subject = nv
		}
	}
	switch s := subject.(type) {
	case NodeValue:
		srcProps, partial = s.Properties, s.partial
		if s.Deleted {
			deleted = "node"
		}
	case RelationshipValue:
		srcProps, partial = s.Properties, s.partial
		if s.Deleted {
			deleted = "relationship"
		}
	case MapValue:
		srcProps = s
	default:
		return nil, &EvalError{Msg: fmt.Sprintf("InvalidArgumentType: a map projection requires Map, Node, or Relationship, got %s", subject.Kind())}
	}

	size := len(n.Items)
	for _, item := range n.Items {
		if item.IsAll {
			size += len(srcProps)
		}
	}
	if err := st.holdMap(size); err != nil {
		return nil, err
	}
	result := make(MapValue, len(n.Items))
	for _, item := range n.Items {
		if deleted != "" && (item.IsAll || item.Value == nil) {
			key := item.Key
			if item.IsAll {
				key = "*"
			}
			return nil, deletedPropertyError(key, deleted)
		}
		if item.IsAll {
			// .* — copy all source properties.
			if partial {
				return nil, &EvalError{Msg: "internal error: every property was read but not loaded"}
			}
			for k, v := range srcProps {
				result[k] = v
			}
			continue
		}

		if item.Value == nil {
			// .key shorthand — extract a single property from the subject.
			v, err := entityProperty(srcProps, item.Key, partial)
			if err != nil {
				return nil, err
			}
			result[item.Key] = v
			continue
		}

		// key: expr  or  variable reference (key == "").
		v, err := evalExpr(item.Value, row, st, params, reg)
		if err != nil {
			return nil, err
		}
		if err := st.admit(v); err != nil {
			return nil, err
		}
		key := item.Key
		if key == "" {
			// Variable reference: derive the key from the expression.
			if name, ok := varName(item.Value); ok {
				key = name
			} else {
				// Unnamed expression — skip (should not happen for well-formed AST).
				continue
			}
		}
		result[key] = v
	}
	return result, nil
}
