package record

import "github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"

// DecodeValuePrefix decodes the VE1 value at the head of b — its kind byte,
// then its value bytes (§10.4) — and returns the value and the number of bytes
// consumed. It serves structures that store VE1 values back to back without a
// length, such as the statistics bundle (§12.8). An out-of-line kind
// (kind | 0x80) is refused: such a structure holds only inline values. Strings
// and byte arrays are copied, so the result never aliases b. A malformed or
// truncated encoding returns an error wrapping [ErrCorrupt].
//
// DecodeValuePrefix is a pure function, safe for concurrent use.
func DecodeValuePrefix(b []byte) (value.PropertyValue, int, error) {
	if len(b) < 1 {
		return value.PropertyValue{}, 0, corrupt("missing value kind")
	}
	k := Kind(b[0])
	if !k.Valid() {
		return value.PropertyValue{}, 0, corrupt("unknown or out-of-line value kind")
	}
	v, n, err := parseValue(k, b[1:], true, true)
	if err != nil {
		return value.PropertyValue{}, 0, err
	}
	return v, 1 + n, nil
}
