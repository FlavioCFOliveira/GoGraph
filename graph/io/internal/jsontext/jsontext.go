// Package jsontext decodes the JSON text of the interchange formats without the
// one silent change of encoding/json: a lone surrogate escape.
//
// The package keeps no state; its functions are safe for concurrent use.
package jsontext

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf16"
)

// ErrLoneSurrogate reports a \uXXXX escape of half a surrogate pair. It names no
// character, so no UTF-8 string can hold it.
var ErrLoneSurrogate = errors.New("lone surrogate escape in JSON text")

// Unmarshal is [json.Unmarshal], but it refuses data holding a lone surrogate
// escape with an error wrapping [ErrLoneSurrogate]. encoding/json decodes such an
// escape as U+FFFD, which changes the string and gives two different keys one name
// (rmp #4000). data without a backslash costs one search more.
func Unmarshal(data []byte, v any) error {
	for i := bytes.IndexByte(data, '\\'); i >= 0 && i+1 < len(data); {
		n := 2
		if data[i+1] == 'u' {
			switch r := escaped(data[i:]); {
			case !utf16.IsSurrogate(r):
			case utf16.DecodeRune(r, escaped(data[i+6:])) == '\uFFFD':
				return fmt.Errorf("%w: %s", ErrLoneSurrogate, data[i:i+6])
			default:
				n = 12
			}
		}
		next := bytes.IndexByte(data[i+n:], '\\')
		if next < 0 {
			break
		}
		i += n + next
	}
	return json.Unmarshal(data, v)
}

// UnmarshalPairs decodes a JSON array of [kind, value] pairs, the form of a list
// property, and refuses an element that does not hold exactly two strings:
// decoding into a Go array drops the third string and fills in a missing one.
func UnmarshalPairs(data []byte) ([][]string, error) {
	var pairs [][]string
	if err := Unmarshal(data, &pairs); err != nil {
		return nil, err
	}
	for i, p := range pairs {
		if len(p) != 2 {
			return nil, fmt.Errorf("element %d holds %d strings, want a [kind, value] pair", i, len(p))
		}
	}
	return pairs, nil
}

// escaped returns the code unit of the \uXXXX escape at the head of b, and -1
// when b starts with none.
func escaped(b []byte) rune {
	if len(b) < 6 || b[0] != '\\' || b[1] != 'u' {
		return -1
	}
	u, err := strconv.ParseUint(string(b[2:6]), 16, 16)
	if err != nil {
		return -1 // json.Unmarshal reports the malformed escape
	}
	return rune(u)
}
