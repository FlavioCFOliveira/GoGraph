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
	"io"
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
	if err := checkSurrogates(data); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// checkSurrogates refuses data holding a lone surrogate escape.
func checkSurrogates(data []byte) error {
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
	return nil
}

// EachPair calls fn with each element of a JSON array of [kind, value] pairs, the form of
// a list property, and refuses an element that does not hold exactly two strings:
// decoding into a Go array drops the third string and fills in a missing one.
//
// The elements are decoded one at a time. Decoding them into one slice first would take
// several times the memory of the text, which is a file's to choose.
func EachPair(data []byte, fn func(i int, kind, value string) error) error {
	var pair []string
	return each(data, func(dec *json.Decoder, i int) error {
		pair = nil // decoding null leaves the slice as it is
		if err := dec.Decode(&pair); err != nil {
			return err
		}
		if len(pair) != 2 {
			return fmt.Errorf("element %d holds %d strings, want a [kind, value] pair", i, len(pair))
		}
		return fn(i, pair[0], pair[1])
	})
}

// EachString calls fn with each element of a JSON array of strings, one at a time as
// [EachPair] does. Empty data, for an absent field, holds none.
func EachString(data []byte, fn func(s string) error) error {
	if len(data) == 0 {
		return nil
	}
	return each(data, func(dec *json.Decoder, _ int) error {
		var s string
		if err := dec.Decode(&s); err != nil {
			return err
		}
		return fn(s)
	})
}

// each calls elem for each element of the JSON array data; null is an empty array.
func each(data []byte, elem func(dec *json.Decoder, i int) error) error {
	if err := checkSurrogates(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	switch {
	case err != nil:
		return unexpectedEnd(err)
	case tok == nil:
	case tok != json.Delim('['):
		return fmt.Errorf("JSON text holds %v, want an array", tok)
	default:
		for i := 0; dec.More(); i++ {
			if err := elem(dec, i); err != nil {
				return unexpectedEnd(err)
			}
		}
		if _, err := dec.Token(); err != nil { // the closing bracket
			return unexpectedEnd(err)
		}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("JSON text goes on after its array")
	}
	return nil
}

// unexpectedEnd makes an end inside the array an error that no caller takes for the end
// of its input.
func unexpectedEnd(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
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
