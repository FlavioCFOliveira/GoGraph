// temporal_literal.go — string-form temporal literal recogniser.
//
// The Cypher executor stores property-map literals as opaque strings in the
// CreateNode/CreateRelationship IR nodes; the executor re-parses them in
// [parsePropValue] when writing to storage. Temporal constructors such as
// `date('2020-01-01')` therefore arrive as their source-text representation
// rather than as evaluated expressions.
//
// A recognised temporal is stored as an [lpg.PropTemporal] (rmp #3186; before
// it, a PropString tagged by its first byte, which made a user string with
// such a byte ambiguous). The conversion is [temporalprop.Property]; the read
// half is cypher.lpgPropToExpr.

package exec

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalprop"
)

// parseTemporalLiteral attempts to recognise s as a temporal constructor on a string
// literal (e.g. `date('2020-01-01')`). When the function name matches but the argument
// is anything else, or a string the constructor refuses, it returns (zero, true, err):
// the callers defer the value to the expression evaluator, which has the clock, reads
// component maps and raises the error of the statement. So the rules of the component
// maps live in one place, package funcs.
// When s is not a temporal literal it returns (zero, false, nil).
func parseTemporalLiteral(s string) (lpg.PropertyValue, bool, error) {
	fn, body, ok := splitFunctionCall(s)
	if !ok {
		return lpg.PropertyValue{}, false, nil
	}
	parse, ok := temporalLiteralParser(strings.ToLower(fn))
	if !ok {
		return lpg.PropertyValue{}, false, nil
	}
	if !isQuotedString(body) {
		return lpg.PropertyValue{}, true, errTemporalNotString
	}
	v, err := parse(unquote(body))
	if err != nil {
		return lpg.PropertyValue{}, true, err
	}
	return temporalProp(v), true, nil
}

// temporalLiteralParser returns the string parser of the temporal constructor fn.
func temporalLiteralParser(fn string) (parse func(string) (expr.Value, error), ok bool) {
	switch fn {
	case "date":
		return func(s string) (expr.Value, error) { return expr.ParseDate(s) }, true
	case "localdatetime":
		return func(s string) (expr.Value, error) { return expr.ParseLocalDateTime(s) }, true
	case "datetime":
		return func(s string) (expr.Value, error) { return expr.ParseDateTime(s) }, true
	case "localtime":
		return func(s string) (expr.Value, error) { return expr.ParseLocalTime(s) }, true
	case "time":
		return func(s string) (expr.Value, error) { return expr.ParseTime(s) }, true
	case "duration":
		return func(s string) (expr.Value, error) { return expr.ParseDuration(s) }, true
	}
	return nil, false
}

// errTemporalNotString reports a temporal constructor whose argument is no string
// literal.
var errTemporalNotString = strErr("temporal literal: the argument is not a string literal")

// strErr is a lightweight error type for static messages, avoiding the
// fmt.Errorf allocation on the hot literal-parse path.
type strErr string

func (e strErr) Error() string { return string(e) }

// splitFunctionCall returns the function name and the argument body if s has
// the shape `name(body)`. Returns ok=false when s is not a single
// function-call expression at the top level.
func splitFunctionCall(s string) (name, body string, ok bool) {
	open := strings.IndexByte(s, '(')
	if open <= 0 || !strings.HasSuffix(s, ")") {
		return "", "", false
	}
	name = strings.TrimSpace(s[:open])
	if name == "" {
		return "", "", false
	}
	// Reject names that contain non-identifier characters; this protects
	// against accidental matches like `(2+3)*5`.
	for _, r := range name {
		if r != '_' && r != '.' &&
			(r < 'a' || r > 'z') && (r < 'A' || r > 'Z') &&
			(r < '0' || r > '9') {
			return "", "", false
		}
	}
	body = strings.TrimSpace(s[open+1 : len(s)-1])
	return name, body, true
}

// temporalProp is the stored form of a temporal value: an [lpg.PropTemporal].
func temporalProp(v expr.Value) lpg.PropertyValue {
	pv, _ := temporalprop.Property(v)
	return pv
}

// isQuotedString reports whether s is enclosed in matching quotes.
func isQuotedString(s string) bool {
	if len(s) < 2 {
		return false
	}
	q := s[0]
	return (q == '\'' || q == '"') && s[len(s)-1] == q
}

// unquote returns the inner content of a quoted string. Caller must verify
// with [isQuotedString] first.
func unquote(s string) string {
	if len(s) < 2 {
		return s
	}
	return s[1 : len(s)-1]
}
