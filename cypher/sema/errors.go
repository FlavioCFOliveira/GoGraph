// Package sema implements the scope-analysis pass for openCypher queries.
// It operates on a parsed [github.com/FlavioCFOliveira/GoGraph/cypher/ast.Query] and enforces variable
// scoping rules: WITH boundaries, UNWIND introduction, undefined references,
// and redeclaration within the same scope.
//
// Concurrency: [Analyse] is a pure function; the returned slice of errors is
// safe for concurrent reads after the call returns. Input AST nodes are treated
// as immutable (see [github.com/FlavioCFOliveira/GoGraph/cypher/ast] package documentation).
package sema

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// ErrorKind classifies a scope-analysis violation.
type ErrorKind string

const (
	// KindUndefinedVar is reported when an expression references a variable
	// that has not been introduced by any preceding clause in the current scope.
	KindUndefinedVar ErrorKind = "UNDEFINED_VAR"

	// KindRedeclaration is reported when a variable is introduced a second time
	// within the same scope without a WITH boundary that would shadow it.
	KindRedeclaration ErrorKind = "REDECLARATION"

	// KindScopeLeak is reported when a variable introduced inside a sub-scope
	// (e.g. a list comprehension) is referenced outside that scope.
	KindScopeLeak ErrorKind = "SCOPE_LEAK"

	// KindInvalidArgumentType is reported when a literal expression of a
	// statically known non-boolean type is used as the operand of a logical
	// operator (AND / OR / XOR / NOT). Variables and other expressions whose
	// type is only known at runtime are not flagged.
	KindInvalidArgumentType ErrorKind = "INVALID_ARGUMENT_TYPE"

	// KindNestedAggregation is reported when an aggregate function call appears
	// inside the argument of another aggregate function (e.g. count(count(*))).
	// openCypher forbids nesting aggregates; the TCK expects a SyntaxError with
	// detail NestedAggregation (Return6 [14]).
	KindNestedAggregation ErrorKind = "NESTED_AGGREGATION"

	// KindInvalidAggregation is reported when an aggregation function call
	// appears in an ORDER BY item but the surrounding projection does not
	// itself contain any aggregation. Aggregations only fold over groups
	// defined by the projection; standing alone in an ORDER BY is illegal.
	KindInvalidAggregation ErrorKind = "INVALID_AGGREGATION"

	// KindVariableAlreadyBound is reported when CREATE re-uses a previously
	// bound variable AND attempts to add new labels or properties to it.
	// openCypher 9 §3.5.1: a bound node may be referenced from CREATE (so
	// the pattern can describe edges around it) but cannot have its labels
	// or properties augmented.
	KindVariableAlreadyBound ErrorKind = "VARIABLE_ALREADY_BOUND"

	// KindColumnNameConflict is reported when a RETURN or WITH projection
	// declares two columns with the same output name (e.g.
	// `RETURN 1 AS a, 2 AS a`). openCypher 9 §3.3.3 rejects this at
	// compile time because the downstream consumer cannot disambiguate
	// the columns.
	KindColumnNameConflict ErrorKind = "COLUMN_NAME_CONFLICT"

	// KindUnknownFunction is reported when a function-call expression
	// names a function that is not registered in the engine's function
	// registry and is not a recognised aggregate (count, sum, avg, min,
	// max, collect, stdev, stdevp, percentileCont, percentileDisc).
	// openCypher 9 §6.1 requires compile-time rejection of unknown
	// function calls.
	KindUnknownFunction ErrorKind = "UNKNOWN_FUNCTION"

	// KindInvalidNumberOfArguments is reported when an aggregate function is called
	// with another number of arguments than it takes.
	KindInvalidNumberOfArguments ErrorKind = "INVALID_NUMBER_OF_ARGUMENTS"

	// KindRelationshipUniqueness is reported when a relationship
	// variable is introduced more than once within the same path
	// pattern (e.g. `MATCH (a)-[r]->()-[r]->(a)`). openCypher 9
	// §3.3.1.2 forbids this: a single path pattern cannot bind two
	// distinct edges to the same relationship name.
	KindRelationshipUniqueness ErrorKind = "RELATIONSHIP_UNIQUENESS"

	// KindNegativeIntegerArgument is reported when a SKIP or LIMIT
	// clause is given a negative integer literal. openCypher 9 §3.6
	// requires the argument to be a non-negative INTEGER.
	KindNegativeIntegerArgument ErrorKind = "NEGATIVE_INTEGER_ARGUMENT"

	// KindAmbiguousAggregationExpression is reported when a projection
	// item contains an aggregating sub-expression nested inside a larger
	// expression (e.g. `me.age + count(you.age)`) and a Variable or
	// Property reference appearing OUTSIDE the aggregate call does not
	// match any standalone "simple" grouping-key projection item.
	// openCypher 9 §5.3.3 rejects this at compile time because the
	// runtime cannot decide which row of the group should supply the
	// non-grouped reference.
	KindAmbiguousAggregationExpression ErrorKind = "AMBIGUOUS_AGGREGATION_EXPRESSION"

	// KindNoVariablesInScope is reported when `RETURN *` or `WITH *`
	// appears in a projection but no variables are in scope at that
	// point (openCypher 9 §3.3.2 forbids a star projection with an
	// empty scope).
	KindNoVariablesInScope ErrorKind = "NO_VARIABLES_IN_SCOPE"

	// KindDifferentColumnsInUnion is reported when the branches of a UNION do not
	// return the same columns (openCypher 9, UNION: "The number and the names of
	// the fields must be identical in all queries combined by using UNION").
	// Surfaces as SyntaxError(DifferentColumnsInUnion).
	KindDifferentColumnsInUnion ErrorKind = "DIFFERENT_COLUMNS_IN_UNION"

	// KindNoExpressionAlias is reported when a WITH projection item is
	// neither a bare Variable nor aliased via AS. openCypher 9 §5.1.2
	// requires every non-Variable WITH item to have an explicit alias
	// so the downstream scope can name it.
	KindNoExpressionAlias ErrorKind = "NO_EXPRESSION_ALIAS"

	// KindExpressionTooDeep is reported when a binary or unary operator chain
	// is so deeply nested that the recursive checkExpr walk would overflow the
	// Go goroutine stack. Operators such as '*' and '-' are excluded from the
	// pre-parse [parser.countBinaryOpTokens] guard (they appear structurally in
	// relationship arrows and varlen path patterns), so they can produce
	// arbitrarily deep BinaryOp AST spines that must be bounded here instead.
	// The limit [maxExprDepth] is generous for any legitimate Cypher expression.
	KindExpressionTooDeep ErrorKind = "EXPRESSION_TOO_DEEP"

	// KindInvalidShortestPath is reported when a shortestPath() /
	// allShortestPaths() binding violates an openCypher structural rule: a lower
	// hop bound other than 0 or 1, an inner pattern that is not exactly a single
	// relationship between two node patterns, or a placement the parser does not
	// rewrite into a named binding (an unnamed wrapper, or a wrapper in an
	// expression / subquery context). openCypher 9 restricts shortestPath to a
	// named binding over a single (variable-length) relationship whose minimal
	// length is 0 or 1.
	KindInvalidShortestPath ErrorKind = "INVALID_SHORTEST_PATH"

	// KindTypeMismatch is reported for static type mismatches in clauses that
	// require a specific operand type:
	//   - SET/REMOVE of a label on a non-node receiver (`SET r:Foo` where r is
	//     a relationship): relationships have a single immutable type and no
	//     labels in the openCypher data model.
	//   - A whole-entity SET (`SET n = …` / `SET n += …`) whose right-hand side
	//     is a statically-known non-null, non-map literal (integer, float,
	//     string, boolean, list): the RHS must be a map, node, or relationship.
	//   - A property of a scalar or a list (`WITH 1 AS x RETURN x.num`; TCK
	//     Graph6 [9], Map1 [6]).
	// openCypher/Neo4j classify them as TypeError, so this kind maps to
	// [CategoryTypeError] (unlike the scope violations, which are SyntaxError).
	KindTypeMismatch ErrorKind = "TYPE_MISMATCH"
)

// ScopeError is the error type produced by the scope-analysis pass.
// It implements the standard error interface.
type ScopeError struct {
	// Kind classifies the violation; one of the Kind* constants.
	Kind ErrorKind
	// Message is a human-readable description.
	Message string
	// Pos is the source position of the offending token or node.
	Pos ast.Position
}

// Error implements the error interface.
func (e *ScopeError) Error() string {
	return fmt.Sprintf("scope error at %s [%s]: %s", e.Pos, e.Kind, e.Message)
}

// undefinedVarError constructs a KindUndefinedVar ScopeError.
func undefinedVarError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindUndefinedVar,
		Pos:     pos,
		Message: fmt.Sprintf("undefined variable %q", name),
	}
}

// redeclarationError constructs a KindRedeclaration ScopeError.
func redeclarationError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindRedeclaration,
		Pos:     pos,
		Message: fmt.Sprintf("variable %q already declared in this scope", name),
	}
}

// ScopeLeakError constructs a KindScopeLeak ScopeError, returned when a
// variable introduced inside a sub-scope is referenced outside that scope.
// It is exported so that callers and future analysis passes can build
// KindScopeLeak errors with a consistent message format.
func ScopeLeakError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindScopeLeak,
		Pos:     pos,
		Message: fmt.Sprintf("variable %q is not visible outside its declaring scope", name),
	}
}

// tooDeepExprError constructs a KindExpressionTooDeep ScopeError for an
// operator chain that exceeds [maxExprDepth] levels of BinaryOp/UnaryOp
// nesting, which would otherwise drive unbounded Go stack recursion.
func tooDeepExprError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindExpressionTooDeep,
		Pos:     pos,
		Message: fmt.Sprintf("operator chain too deep (max %d binary operators)", maxExprDepth),
	}
}

// invalidBooleanOperandError constructs a KindInvalidArgumentType ScopeError
// for a non-boolean literal used as the operand of a logical operator.
func invalidBooleanOperandError(op, gotKind string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: fmt.Sprintf("operator %q expects Boolean operands, got %s literal", op, gotKind),
	}
}

// variableInCountError constructs a KindInvalidArgumentType ScopeError for a SKIP or LIMIT that
// reads a variable; clause is its name.
func variableInCountError(clause string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: clause + " is evaluated once and not for each row, so it cannot read a variable",
	}
}

// nonConstantAggregationError constructs a KindInvalidArgumentType ScopeError for a call of
// rand() or randomUUID() in the argument of an aggregate.
func nonConstantAggregationError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: "rand() and randomUUID() cannot be used inside an aggregate function",
	}
}

// writtenRelationshipError constructs a KindInvalidArgumentType ScopeError for a
// relationship that CREATE or MERGE cannot write; rule says what it must be.
func writtenRelationshipError(rule string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: "a relationship to write " + rule,
	}
}

// nonListSourceError constructs a KindInvalidArgumentType ScopeError for the
// source of a list comprehension, quantifier or reduce that is statically
// known not to be a List; got describes it (e.g. "Integer literal",
// "node variable") (rmp #3325).
func nonListSourceError(got string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: "the iteration source of a list comprehension, quantifier or reduce must be a List, got " + got,
	}
}

// sliceOperandError constructs a KindInvalidArgumentType ScopeError for a slice of
// a value statically known not to be a List; got describes it as in
// [nonListSourceError] (rmp #4138).
func sliceOperandError(got string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: "a slice needs a List, got " + got,
	}
}

// sliceBoundError constructs a KindInvalidArgumentType ScopeError for a slice bound
// statically known not to be an Integer; got describes it as in
// [nonListSourceError] (rmp #4138).
func sliceBoundError(got string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: "a slice bound must be an Integer, got " + got,
	}
}

// propertyAccessError constructs a KindTypeMismatch ScopeError for a property of a
// value statically known to be a scalar or a list.
func propertyAccessError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindTypeMismatch,
		Pos:     pos,
		Message: "property access needs a map, a node or a relationship",
	}
}

// emptyTypeOrLabelError constructs a ScopeError for an empty relationship-type
// or node-label name (the empty backtick identifier “). openCypher's property-
// graph data model has no empty type or label, so such a pattern predicate is
// rejected at sema. subject is "relationship type" or "node label" (#1878).
func emptyTypeOrLabelError(subject string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: subject + " must not be empty",
	}
}

// invalidAggregationError constructs a KindInvalidAggregation ScopeError
// for an aggregation used in ORDER BY without a matching projection-level
// aggregation.
func invalidAggregationError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidAggregation,
		Pos:     pos,
		Message: "aggregation in ORDER BY requires a matching aggregation in the projection",
	}
}

// nestedAggregationError constructs a KindNestedAggregation ScopeError for an
// aggregate function call nested inside another aggregate's argument.
func nestedAggregationError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindNestedAggregation,
		Pos:     pos,
		Message: "aggregate functions may not be nested inside other aggregate functions",
	}
}

// aggregationInWhereError constructs a KindInvalidAggregation ScopeError for an
// aggregate function used in a WHERE clause (forbidden — the filter applies
// per row, before any grouping). Same kind as [invalidAggregationError] so the
// TCK error-type classification is unchanged; only the message names WHERE
// rather than ORDER BY (#1806).
func aggregationInWhereError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidAggregation,
		Pos:     pos,
		Message: "aggregation is not allowed in WHERE",
	}
}

// misplacedAggregationError constructs a KindInvalidAggregation ScopeError for a call of
// the aggregate function name outside the items and sort keys of RETURN and WITH.
func misplacedAggregationError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidAggregation,
		Pos:     pos,
		Message: fmt.Sprintf("aggregate function %s() is allowed only in an item or a sort key of RETURN or WITH, outside a comprehension", name),
	}
}

// ambiguousAggregationError constructs a KindAmbiguousAggregationExpression
// ScopeError for a non-grouped Variable / Property reference that appears
// outside an aggregate call in an aggregating projection item.
func ambiguousAggregationError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindAmbiguousAggregationExpression,
		Pos:     pos,
		Message: fmt.Sprintf("variable %q appears outside an aggregate in an aggregating projection item but is not a grouping key", name),
	}
}

// noVariablesInScopeError constructs a KindNoVariablesInScope ScopeError
// for a `RETURN *` / `WITH *` projection emitted with no variables in
// scope at that point.
func noVariablesInScopeError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindNoVariablesInScope,
		Pos:     pos,
		Message: "star projection requires at least one variable in scope",
	}
}

// noExpressionAliasError constructs a KindNoExpressionAlias ScopeError
// for a WITH item that is neither a bare Variable nor aliased via AS.
func noExpressionAliasError(pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindNoExpressionAlias,
		Pos:     pos,
		Message: "WITH item is not a bare variable and must be aliased with AS",
	}
}

// variableAlreadyBoundError constructs a KindVariableAlreadyBound ScopeError
// for a clause that declares a variable the scope already has, or adds labels or
// properties to a bound node in CREATE or MERGE.
func variableAlreadyBoundError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindVariableAlreadyBound,
		Pos:     pos,
		Message: fmt.Sprintf("variable %q is already bound and cannot be declared again", name),
	}
}

// columnNameConflictError constructs a KindColumnNameConflict ScopeError
// for a RETURN/WITH projection that declares duplicate output column names.
func columnNameConflictError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindColumnNameConflict,
		Pos:     pos,
		Message: fmt.Sprintf("duplicate column name %q in projection", name),
	}
}

// differentColumnsError constructs a KindDifferentColumnsInUnion ScopeError for a
// UNION branch that returns got where the first branch returns want.
func differentColumnsError(want, got []string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindDifferentColumnsInUnion,
		Pos:     pos,
		Message: fmt.Sprintf("all UNION branches must return the same columns: %q in the first, %q here", want, got),
	}
}

// unknownFunctionError constructs a KindUnknownFunction ScopeError for a
// function-call expression whose name does not resolve to any registered
// scalar built-in or recognised aggregate.
func unknownFunctionError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindUnknownFunction,
		Pos:     pos,
		Message: fmt.Sprintf("unknown function %q", name),
	}
}

// quantifierCallError constructs the ScopeError for a quantifier written as a function of
// a list.
func quantifierCallError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindUnknownFunction,
		Pos:     pos,
		Message: fmt.Sprintf("unknown function %q; the predicate is written %s(x IN list WHERE ...)", name, name),
	}
}

// argumentCountError constructs a KindInvalidNumberOfArguments ScopeError for a call of
// the aggregate function name.
func argumentCountError(name string, want, got int, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidNumberOfArguments,
		Pos:     pos,
		Message: fmt.Sprintf("%s() takes %d argument(s), got %d", name, want, got),
	}
}

// distinctFunctionError constructs the ScopeError for DISTINCT in the call of a
// function that is not an aggregate.
func distinctFunctionError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidAggregation,
		Pos:     pos,
		Message: fmt.Sprintf("Invalid use of DISTINCT with function '%s'", name),
	}
}

// relationshipUniquenessError constructs a KindRelationshipUniqueness
// ScopeError for a relationship variable introduced twice within the
// same CLAUSE — whether twice in one path pattern
// (`MATCH (a)-[r]->()-[r]->(a)`) or once in each of two comma-separated
// patterns of the same clause (`MATCH (a)-[r]->(b), (b)-[r]->(a)`).
// The message says "clause" rather than "path pattern" because the
// scope is the clause: saying otherwise misdescribed the sibling case
// when rmp #2252 brought it under the same check.
func relationshipUniquenessError(name string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindRelationshipUniqueness,
		Pos:     pos,
		Message: fmt.Sprintf("relationship variable %q cannot be used twice in the same clause", name),
	}
}

// negativeIntegerArgumentError constructs a KindNegativeIntegerArgument
// ScopeError for a SKIP or LIMIT clause supplied with a negative
// integer literal.
func negativeIntegerArgumentError(clause string, value int64, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindNegativeIntegerArgument,
		Pos:     pos,
		Message: fmt.Sprintf("%s expects a non-negative integer, got %d", clause, value),
	}
}

// invalidIntegerArgumentError constructs a KindInvalidArgumentType
// ScopeError for a SKIP or LIMIT clause supplied with a non-integer
// literal (e.g. a float).
func invalidIntegerArgumentError(clause, gotKind string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidArgumentType,
		Pos:     pos,
		Message: fmt.Sprintf("%s expects an INTEGER, got %s literal", clause, gotKind),
	}
}

// invalidShortestPathError constructs a KindInvalidShortestPath ScopeError with
// a specific human-readable reason.
func invalidShortestPathError(reason string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindInvalidShortestPath,
		Pos:     pos,
		Message: reason,
	}
}

// labelOnNonNodeError constructs a KindTypeMismatch ScopeError for a
// SET/REMOVE label item whose target is not a node (e.g. a relationship).
// Relationships have a single immutable type and carry no labels.
func labelOnNonNodeError(name, gotType string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindTypeMismatch,
		Pos:     pos,
		Message: fmt.Sprintf("Type mismatch: expected Node but was %s (cannot set or remove a label on %q)", gotType, name),
	}
}

// invalidSetEntityRHSError constructs a KindTypeMismatch ScopeError for a
// whole-entity SET (`SET n = …` / `SET n += …`) whose right-hand side is a
// statically-known non-null, non-map literal. The RHS must evaluate to a map,
// node, or relationship.
func invalidSetEntityRHSError(gotType string, pos ast.Position) *ScopeError {
	return &ScopeError{
		Kind:    KindTypeMismatch,
		Pos:     pos,
		Message: fmt.Sprintf("Type mismatch: expected Map, Node or Relationship but was %s", gotType),
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Bolt-compatible mapping (TCK error categories)
// ─────────────────────────────────────────────────────────────────────────────

// Bolt-compatible error category / sub-type strings raised at compile time
// by the semantic-analysis pass. They mirror the openCypher TCK expectations:
//
//	"a <Category> should be raised at compile time: <SubType>"
//
// See cypher/tck/features/**/*.feature for the full enumeration. Only the
// subset emitted by [Analyse] is defined here.
const (
	// CategorySyntaxError matches the TCK "a SyntaxError should be raised"
	// step. Used for scope violations such as UndefinedVariable and
	// VariableTypeConflict.
	CategorySyntaxError = "SyntaxError"

	// CategoryTypeError matches the TCK "a TypeError should be raised" step.
	// Reserved for static type mismatches surfaced by future passes.
	CategoryTypeError = "TypeError"

	// SubTypeUndefinedVariable is the canonical TCK sub-type for references
	// to variables that are not in scope. Produced from KindUndefinedVar and
	// KindScopeLeak (both surface as "variable not visible here").
	SubTypeUndefinedVariable = "UndefinedVariable"

	// SubTypeVariableTypeConflict is the TCK sub-type for re-introductions
	// of a name with an incompatible type within the same scope. Produced
	// from KindRedeclaration.
	SubTypeVariableTypeConflict = "VariableTypeConflict"

	// SubTypeInvalidArgumentType is the TCK sub-type for operator/function
	// argument type mismatches detected at compile time. Reserved for
	// [TypeError] use.
	SubTypeInvalidArgumentType = "InvalidArgumentType"

	// SubTypeNestedAggregation is the TCK sub-type for an aggregate function in
	// the argument of another one.
	SubTypeNestedAggregation = "NestedAggregation"

	// SubTypeInvalidAggregation is the TCK sub-type for an aggregation
	// used in ORDER BY when the projection does not itself aggregate.
	SubTypeInvalidAggregation = "InvalidAggregation"

	// SubTypeVariableAlreadyBound is the TCK sub-type for CREATE on a
	// previously bound variable with new labels or properties.
	SubTypeVariableAlreadyBound = "VariableAlreadyBound"

	// SubTypeColumnNameConflict is the TCK sub-type for a RETURN/WITH
	// projection that declares duplicate output column names.
	SubTypeColumnNameConflict = "ColumnNameConflict"

	// SubTypeDifferentColumnsInUnion is the TCK sub-type for UNION branches with
	// other columns.
	SubTypeDifferentColumnsInUnion = "DifferentColumnsInUnion"

	// SubTypeUnknownFunction is the canonical TCK sub-type for
	// references to functions the engine does not implement.
	SubTypeUnknownFunction = "UnknownFunction"

	// SubTypeInvalidNumberOfArguments is the canonical TCK sub-type for a call with
	// too few or too many arguments.
	SubTypeInvalidNumberOfArguments = "InvalidNumberOfArguments"

	// SubTypeRelationshipUniqueness is the canonical TCK sub-type for
	// a relationship variable introduced more than once in the same
	// path pattern.
	SubTypeRelationshipUniqueness = "RelationshipUniquenessViolation"

	// SubTypeNegativeIntegerArgument is the canonical TCK sub-type for
	// a negative integer literal supplied to SKIP or LIMIT.
	SubTypeNegativeIntegerArgument = "NegativeIntegerArgument"

	// SubTypeAmbiguousAggregationExpression is the canonical TCK
	// sub-type for non-grouped references appearing outside an
	// aggregate call in an aggregating projection item.
	SubTypeAmbiguousAggregationExpression = "AmbiguousAggregationExpression"

	// SubTypeNoVariablesInScope is the canonical TCK sub-type for a
	// star projection with no in-scope variables.
	SubTypeNoVariablesInScope = "NoVariablesInScope"

	// SubTypeNoExpressionAlias is the canonical TCK sub-type for a
	// WITH item that is not a bare Variable and lacks an explicit
	// alias.
	SubTypeNoExpressionAlias = "NoExpressionAlias"

	// SubTypeExpressionTooDeep is the sub-type for a query whose operator
	// chain nesting exceeds [maxExprDepth] in the semantic-analysis pass.
	// There is no matching openCypher TCK category; this is an implementation
	// limit surfaced as SyntaxError to signal that the query is malformed.
	SubTypeExpressionTooDeep = "ExpressionTooDeep"

	// SubTypeInvalidShortestPath is the sub-type for a shortestPath() /
	// allShortestPaths() binding that violates an openCypher structural rule
	// (see [KindInvalidShortestPath]). Surfaced as SyntaxError.
	SubTypeInvalidShortestPath = "InvalidShortestPath"
)

// SemanticError is the engine-facing wrapper around one or more
// [ScopeError]s. It carries the Bolt-compatible Category/SubType strings
// expected by the TCK error assertions and embeds the first underlying
// ScopeError so callers can recover the source position via [errors.As].
//
// SemanticError implements the error interface; its message is the message
// of the first wrapped ScopeError, prefixed with the Bolt category.
//
// Concurrency: SemanticError values are immutable after construction; safe
// for concurrent reads.
type SemanticError struct {
	// Category is the Bolt error category ("SyntaxError" or "TypeError").
	Category string
	// SubType is the Bolt error sub-type (e.g. "UndefinedVariable").
	SubType string
	// Errors holds every scope violation reported by [Analyse] in source
	// order. Always non-empty when SemanticError is non-nil.
	Errors []ScopeError

	// named is the index in Errors of the error Category and SubType name.
	named int
}

// Error implements the error interface. The format is:
//
//	"cypher: <Category>.<SubType>: <message of the ScopeError they name>"
func (e *SemanticError) Error() string {
	if len(e.Errors) == 0 {
		return fmt.Sprintf("cypher: %s.%s", e.Category, e.SubType)
	}
	return fmt.Sprintf("cypher: %s.%s: %s", e.Category, e.SubType, e.Errors[e.named].Error())
}

// Unwrap returns the [ScopeError] that Category and SubType name, so [errors.As] can
// recover it. Only that error is exposed because errors.Unwrap is single-valued;
// callers needing the full set should read [SemanticError.Errors] directly.
func (e *SemanticError) Unwrap() error {
	if len(e.Errors) == 0 {
		return nil
	}
	return &e.Errors[e.named]
}

// boltMapping pairs an ErrorKind with its TCK Category/SubType. The ordering
// in [kindMappings] defines mapping precedence when an analyser run produces
// more than one kind: the first matching entry wins.
type boltMapping struct {
	Kind     ErrorKind
	Category string
	SubType  string
}

// kindMappings is the canonical [ErrorKind] → Bolt mapping. Order matters:
// entries earlier in the slice win when multiple kinds appear in the same
// analyser output (see [MapToBolt]). The rationale for each row is:
//
//   - KindUndefinedVar and KindScopeLeak both surface as "variable not in
//     scope" to the user; the TCK consistently expects SyntaxError /
//     UndefinedVariable for them.
//   - KindRedeclaration is the analyser's signal that a name is used in
//     conflicting roles (e.g. a node variable reused as a relationship
//     variable). The TCK label is VariableTypeConflict. A name declared where it
//     exists already is KindVariableAlreadyBound.
var kindMappings = []boltMapping{
	{Kind: KindUndefinedVar, Category: CategorySyntaxError, SubType: SubTypeUndefinedVariable},
	{Kind: KindScopeLeak, Category: CategorySyntaxError, SubType: SubTypeUndefinedVariable},
	{Kind: KindRedeclaration, Category: CategorySyntaxError, SubType: SubTypeVariableTypeConflict},
	{Kind: KindInvalidArgumentType, Category: CategorySyntaxError, SubType: SubTypeInvalidArgumentType},
	{Kind: KindNestedAggregation, Category: CategorySyntaxError, SubType: SubTypeNestedAggregation},
	{Kind: KindInvalidAggregation, Category: CategorySyntaxError, SubType: SubTypeInvalidAggregation},
	{Kind: KindVariableAlreadyBound, Category: CategorySyntaxError, SubType: SubTypeVariableAlreadyBound},
	{Kind: KindColumnNameConflict, Category: CategorySyntaxError, SubType: SubTypeColumnNameConflict},
	{Kind: KindDifferentColumnsInUnion, Category: CategorySyntaxError, SubType: SubTypeDifferentColumnsInUnion},
	{Kind: KindUnknownFunction, Category: CategorySyntaxError, SubType: SubTypeUnknownFunction},
	{Kind: KindInvalidNumberOfArguments, Category: CategorySyntaxError, SubType: SubTypeInvalidNumberOfArguments},
	{Kind: KindRelationshipUniqueness, Category: CategorySyntaxError, SubType: SubTypeRelationshipUniqueness},
	{Kind: KindNegativeIntegerArgument, Category: CategorySyntaxError, SubType: SubTypeNegativeIntegerArgument},
	{Kind: KindAmbiguousAggregationExpression, Category: CategorySyntaxError, SubType: SubTypeAmbiguousAggregationExpression},
	{Kind: KindNoVariablesInScope, Category: CategorySyntaxError, SubType: SubTypeNoVariablesInScope},
	{Kind: KindNoExpressionAlias, Category: CategorySyntaxError, SubType: SubTypeNoExpressionAlias},
	{Kind: KindExpressionTooDeep, Category: CategorySyntaxError, SubType: SubTypeExpressionTooDeep},
	{Kind: KindInvalidShortestPath, Category: CategorySyntaxError, SubType: SubTypeInvalidShortestPath},
	{Kind: KindTypeMismatch, Category: CategoryTypeError, SubType: SubTypeInvalidArgumentType},
}

// MapToBolt converts a slice of [ScopeError]s into a single [*SemanticError]
// tagged with the Bolt category/sub-type the TCK expects. It returns nil
// when errs is empty.
//
// When the slice contains multiple kinds the precedence in [kindMappings]
// decides which (Category, SubType) pair labels the wrapper; the full error
// slice is preserved in [SemanticError.Errors] regardless of which mapping
// was chosen, so callers retain visibility into every violation.
//
// Unknown kinds fall back to ("SyntaxError", "SemanticError") so the engine
// never returns an unmapped sema failure.
func MapToBolt(errs []ScopeError) *SemanticError {
	if len(errs) == 0 {
		return nil
	}
	for _, m := range kindMappings {
		for i := range errs {
			if errs[i].Kind == m.Kind {
				return &SemanticError{
					Category: m.Category,
					SubType:  m.SubType,
					Errors:   errs,
					named:    i,
				}
			}
		}
	}
	// Unknown ErrorKind: fall back to a generic SyntaxError envelope so the
	// engine still produces a typed error instead of silently dropping the
	// analyser's report.
	return &SemanticError{
		Category: CategorySyntaxError,
		SubType:  "SemanticError",
		Errors:   errs,
	}
}
