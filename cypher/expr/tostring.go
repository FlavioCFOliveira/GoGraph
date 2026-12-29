package expr

import (
	"math"
	"strconv"
)

// ToStringValue converts v to the STRING the Cypher toString() function
// returns for it. ok is false for null and for every kind toString() does not
// accept (list, map, node, relationship, path, point); the caller decides what
// that means for it: toString() returns null or a type error, and STRING + v
// returns null for null and an error for the rest.
//
// It is the single conversion shared by toString() (cypher/funcs) and the
// STRING + non-STRING concatenation in [evalArith] (rmp #3365), so toString(v)
// equals the empty STRING + v for every kind toString() supports.
//
// ToStringValue is a pure function and is safe for concurrent use.
func ToStringValue(v Value) (s StringValue, ok bool) {
	switch x := v.(type) {
	case StringValue:
		return x, true
	case IntegerValue:
		return StringValue(strconv.FormatInt(int64(x), 10)), true
	case FloatValue:
		return StringValue(formatFloat(float64(x))), true
	case BoolValue:
		if x {
			return "true", true
		}
		return "false", true
	// Temporal kinds render their canonical ISO-8601 form.
	case DateValue:
		return StringValue(x.String()), true
	case LocalDateTimeValue:
		return StringValue(x.String()), true
	case DateTimeValue:
		return StringValue(x.String()), true
	case LocalTimeValue:
		return StringValue(x.String()), true
	case TimeValue:
		return StringValue(x.String()), true
	case DurationValue:
		return StringValue(x.String()), true
	}
	return "", false
}

// formatFloat renders a FLOAT for toString() so its FLOAT-ness survives: an
// integer-valued finite float keeps an explicit ".0" suffix ("1.0", not "1"),
// matching openCypher/Neo4j (toString(1.0)='1.0') and the engine's own TCK
// comparison formatter. Non-integer floats and NaN/±Inf use the shortest
// fixed-point form (#1764), whatever the magnitude (rmp #4110).
func formatFloat(f float64) string {
	if !math.IsInf(f, 0) && !math.IsNaN(f) && f == math.Trunc(f) {
		if math.Abs(f) < 1e21 {
			return strconv.FormatFloat(f, 'f', 1, 64)
		}
		// The shortest digits that name f, filled with zeros, not all of its digits.
		return strconv.FormatFloat(f, 'f', -1, 64) + ".0"
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}
