package exec

// prop_map.go — resolution of a write operator's property map (rmp #3180).
//
// The CREATE, MERGE and SET-map write operators receive their property map as
// the parsed AST — a *ast.MapLiteral, or a *ast.Parameter for a whole-map
// parameter (`CREATE (n $props)`) — and read its keys directly from
// [ast.MapLiteral.Keys]. They used to receive the map as its printed text
// (MapLiteral.String()) and split it on ':' and ',', which silently dropped or
// corrupted every key containing a colon, a comma or leading or trailing
// spaces. A key is now never re-read from text. Each value is still decoded
// from its own printed form by [parsePropValue], the single-value literal
// decoder that the `SET n.k = v` and ON CREATE / ON MATCH paths share.

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// propMapText returns the Cypher text of a property map for error messages,
// or "" when the map is absent.
func propMapText(props ast.Expression) string {
	if isNilPropMap(props) {
		return ""
	}
	return props.String()
}

// propMapTextAsWritten is [propMapText] with the literals of the statement in the place
// of the parameters the plan cache put there ([parser.StripLiterals]), which params binds.
func propMapTextAsWritten(props ast.Expression, params map[string]expr.Value) string {
	if ml, ok := props.(*ast.MapLiteral); ok && ml != nil {
		props = ast.MapParts(ml, func(v ast.Expression) ast.Expression {
			p, isParam := v.(*ast.Parameter)
			if !isParam || !parser.IsAutoParam(p.Name) {
				return v
			}
			switch x := params[p.Name].(type) {
			case expr.StringValue:
				return &ast.StringLiteral{Value: string(x)}
			case expr.IntegerValue:
				return &ast.IntLiteral{Value: int64(x)}
			case expr.FloatValue:
				return &ast.FloatLiteral{Value: float64(x)}
			}
			return v
		})
	}
	return propMapText(props)
}

// isNilPropMap reports whether props denotes an absent property map: a nil
// interface or a typed nil *ast.MapLiteral / *ast.Parameter.
func isNilPropMap(props ast.Expression) bool {
	switch p := props.(type) {
	case nil:
		return true
	case *ast.MapLiteral:
		return p == nil
	case *ast.Parameter:
		return p == nil
	}
	return false
}

// splitPropMap classifies a write operator's property map. It returns the map
// literal, or the whole-map parameter, or neither when the map is absent. Any
// other expression is an error: openCypher's node and relationship Properties
// production admits only a MapLiteral or a Parameter.
func splitPropMap(props ast.Expression) (*ast.MapLiteral, *ast.Parameter, error) {
	if isNilPropMap(props) {
		return nil, nil, nil
	}
	switch p := props.(type) {
	case *ast.MapLiteral:
		return p, nil, nil
	case *ast.Parameter:
		return nil, p, nil
	}
	return nil, nil, fmt.Errorf("expected map literal enclosed in {}, got %q", props.String())
}

// propValueText returns the trimmed printed form of a map value, the input of
// [parsePropValue].
func propValueText(v ast.Expression) string {
	if v == nil {
		return ""
	}
	return strings.TrimSpace(v.String())
}

// errDeferredValue reports a map value that only the runtime evaluator of the entry can
// give.
var errDeferredValue = errors.New("exec: the value is no literal")

// unstorableLiteral reports whether v is written as a map, or as a list with a map, a
// list or a null in it: a value that is no property whatever the row holds.
func unstorableLiteral(v ast.Expression) bool {
	switch v := v.(type) {
	case *ast.MapLiteral:
		return true
	case *ast.ListLiteral:
		return slices.ContainsFunc(v.Elements, func(e ast.Expression) bool {
			switch e.(type) {
			case *ast.MapLiteral, *ast.ListLiteral, *ast.NullLiteral:
				return true
			}
			return false
		})
	}
	return false
}

// literalPropValue decodes the value v from its printed text. What the text begins with
// does not tell what the value is: `{b: 1}.b` and `[[1], [2]][0]` are no map and no
// nested list, so only a value that is one as an expression is refused here; the runtime
// evaluator decides any other (rmp #4110).
func literalPropValue(v ast.Expression, text string, params map[string]expr.Value) (lpg.PropertyValue, error) {
	pv, err := parsePropValueWithParams(text, params)
	if isInvalidPropertyValueErr(err) && !unstorableLiteral(v) {
		return lpg.PropertyValue{}, errDeferredValue
	}
	return pv, err
}

// resolvePropMapValue resolves one map value with $name substitution from
// params, exactly as [parsePropValueWithParams] does on its printed form. A
// bare parameter is looked up by name without printing it, which saves the
// "$name" string allocation per entry.
func resolvePropMapValue(v ast.Expression, params map[string]expr.Value) (lpg.PropertyValue, error) {
	if p, ok := v.(*ast.Parameter); ok && p != nil {
		return resolveParamPropValue(p.Name, params)
	}
	return literalPropValue(v, propValueText(v), params)
}

// propMapDeferred resolves the literal entries of a property map when the query
// parameters are not yet available (plan construction). It silently skips
// non-literal values (variable references, property accesses, arithmetic) and
// $param values: these are deferred, either to a [PropsEvalFn] the physical
// builder installs, or to a later WithParams call. A whole-map parameter yields
// no entries for the same reason (#2028). A null value is omitted. A nested
// collection, or a list with a null element, is a hard InvalidPropertyType
// error (F3, rmp #2941).
func propMapDeferred(props ast.Expression) ([]propLiteral, error) {
	ml, _, err := splitPropMap(props)
	if err != nil || ml == nil || len(ml.Keys) == 0 {
		return nil, err
	}
	var out []propLiteral
	for i, key := range ml.Keys {
		if p, ok := ml.Values[i].(*ast.Parameter); ok && p != nil {
			// $param reference — deferred; skip without printing it.
			continue
		}
		valStr := propValueText(ml.Values[i])
		if strings.HasPrefix(valStr, "$") {
			// An expression printed with a leading $param — deferred.
			continue
		}
		pv, err := literalPropValue(ml.Values[i], valStr, nil)
		if err != nil {
			if errors.Is(err, ErrPropertyValueIsNull) {
				continue // null value: openCypher says do not set the property
			}
			if isInvalidPropertyValueErr(err) {
				// A nested collection, or a list with a null element, is a hard
				// InvalidPropertyType error, not a deferrable non-literal:
				// fail-stop rather than store or drop it (F3, rmp #2941).
				return nil, err
			}
			// Non-literal expression (variable ref, property access, arithmetic):
			// silently defer. The physical builder is responsible for installing a
			// PropsEvalFn that evaluates these at runtime.
			continue // intentional: non-literal values are deferred, not an error
		}
		if out == nil {
			// Sized once, on the first literal entry: a map whose values are
			// all deferred allocates nothing.
			out = make([]propLiteral, 0, len(ml.Keys)-i)
		}
		out = append(out, propLiteral{key: key, value: pv})
	}
	return out, nil
}

// propMapWithParams resolves the literal entries of a property map with $name
// substitution from params. mergeContext selects the null-value policy: false
// (CREATE) omits a null-valued entry; true (MERGE) raises MergeReadOwnWrites,
// because a MERGE property resolving to null can never match its own write
// (#2035). A whole-map parameter is expanded by [parseWholeMapParam] (#2028);
// MERGE forbids one (InvalidParameterUse, rejected by semantic analysis), so
// that branch is reached by CREATE only. A non-literal value, or an unbound
// $param value, is deferred to the runtime evaluator.
func propMapWithParams(props ast.Expression, params map[string]expr.Value, mergeContext bool) ([]propLiteral, error) {
	ml, param, err := splitPropMap(props)
	if err != nil {
		return nil, err
	}
	if param != nil {
		return parseWholeMapParam(param.String(), params)
	}
	if ml == nil || len(ml.Keys) == 0 {
		return nil, nil
	}
	var out []propLiteral
	for i, key := range ml.Keys {
		pv, err := resolvePropMapValue(ml.Values[i], params)
		if err != nil {
			if errors.Is(err, ErrPropertyValueIsNull) {
				if mergeContext {
					// A MERGE property resolving to null (here via a parameter)
					// can never match its own write; openCypher raises
					// MergeReadOwnWrites, matching the literal-null and
					// runtime-expression-null guards rather than silently merging
					// with the key omitted (#2035).
					return nil, fmt.Errorf("cypher: SemanticError.MergeReadOwnWrites: MERGE property %q resolves to a null parameter", key)
				}
				continue // null value: openCypher says do not set the property
			}
			if isInvalidPropertyValueErr(err) {
				// A nested collection or a list with a null element (incl. one
				// reached through a resolved parameter) is a hard
				// InvalidPropertyType error, not a deferrable non-literal:
				// fail-stop rather than drop it (F3, rmp #2941).
				return nil, err
			}
			// Non-literal expression or unresolvable param: silently defer.
			// A PropsEvalFn is responsible for evaluating these at runtime.
			continue // intentional: non-literal values are deferred
		}
		if out == nil {
			// Sized once, on the first literal entry: a map whose values are
			// all deferred allocates nothing.
			out = make([]propLiteral, 0, len(ml.Keys)-i)
		}
		out = append(out, propLiteral{key: key, value: pv})
	}
	return out, nil
}

// propMapWithNulls resolves the entries of a SET-map source (`SET n = {…}` /
// `SET n += {…}`) like [propMapWithParams], but reports the keys whose values
// are null separately, so the SetAllProperties operator can implement
// openCypher's "null in a SET map removes the property" semantics. params may
// be nil. A non-literal value, or an unbound $param value, is skipped (the
// per-row [MapEvalFn] covers it). An absent or empty map yields no entries.
func propMapWithNulls(ml *ast.MapLiteral, params map[string]expr.Value) (props []propLiteral, nullKeys []string, err error) {
	if ml == nil || len(ml.Keys) == 0 {
		return nil, nil, nil
	}
	for i, key := range ml.Keys {
		var (
			pv   lpg.PropertyValue
			perr error
		)
		if p, ok := ml.Values[i].(*ast.Parameter); ok && p != nil {
			// A bare parameter: resolved by name, without printing it. Its
			// text is never a map or list literal, so the check below does
			// not apply.
			pv, perr = resolveParamPropValue(p.Name, params)
		} else {
			valStr := propValueText(ml.Values[i])

			// A map, or a list that transitively contains a map, is not a
			// storable property value (openCypher: property values are
			// primitives or homogeneous lists of primitives). Reject with
			// InvalidPropertyType rather than silently dropping the key —
			// matching the single-property form `SET n.k = {…}` (Set1 [10]).
			if unstorableLiteral(ml.Values[i]) && valueStringIsNonStorable(valStr) {
				return nil, nil, fmt.Errorf("value for key %q is a map or a list of maps, which cannot be stored as a property: %w", key, ErrNestedPropertyValue)
			}
			pv, perr = literalPropValue(ml.Values[i], valStr, params)
		}
		if perr != nil {
			if errors.Is(perr, ErrPropertyValueIsNull) {
				nullKeys = append(nullKeys, key)
				continue
			}
			if isInvalidPropertyValueErr(perr) {
				// A nested collection (e.g. a nested list that valueStringIsNonStorable
				// does not catch) is a hard InvalidPropertyType error, not a
				// deferrable non-literal: fail-stop rather than drop the key (F3).
				return nil, nil, fmt.Errorf("InvalidPropertyType: value for key %q: %w", key, perr)
			}
			// Non-literal expression or unresolvable param: defer (skip).
			continue
		}
		if props == nil {
			props = make([]propLiteral, 0, len(ml.Keys)-i)
		}
		props = append(props, propLiteral{key: key, value: pv})
	}
	return props, nullKeys, nil
}

// PropMapHasNullLiteral reports whether props is a map literal with a
// top-level value that is the null literal. MERGE uses it to raise the
// openCypher MergeReadOwnWrites error when a merge predicate contains a null
// property value: such a merge can never match its own write, because a null
// comparison is never true. CREATE omits a null-valued property and does not
// use this check. A nil map, a parameter, or a non-null value reports false.
func PropMapHasNullLiteral(props ast.Expression) bool {
	ml, ok := props.(*ast.MapLiteral)
	if !ok || ml == nil {
		return false
	}
	for _, v := range ml.Values {
		if _, isNull := v.(*ast.NullLiteral); isNull {
			return true
		}
	}
	return false
}
