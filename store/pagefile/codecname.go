package pagefile

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// CodecNames are the names of the codecs of a store, recorded in every file header
// (§5.1): of the node keys, and of the relationship weights. An empty name says that the
// codec has none (graph/codec.Named). It is a plain value.
//
// Concurrency: a plain value, safe for concurrent reads when no goroutine modifies it.
type CodecNames struct{ Key, Weight string }

// Validate reports a name that a file header cannot hold: longer than
// [MaxCodecNameBytes], not UTF-8, or with a zero byte. The error wraps [ErrFormat].
func (n CodecNames) Validate() error {
	for _, s := range [2]string{n.Key, n.Weight} {
		if len(s) > MaxCodecNameBytes || !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
			return fmt.Errorf("%w: codec name %q: want at most %d bytes of UTF-8 without a zero byte", ErrFormat, s, MaxCodecNameBytes)
		}
	}
	return nil
}

// Check returns a *[CodecMismatchError] when a store created with the codecs n may not
// be opened with those of opened: the two names of a codec must be equal, and both
// empty is equal.
func (n CodecNames) Check(opened CodecNames) error {
	switch {
	case n.Key != opened.Key:
		return &CodecMismatchError{Of: "node key", Stored: n.Key, Given: opened.Key}
	case n.Weight != opened.Weight:
		return &CodecMismatchError{Of: "relationship weight", Stored: n.Weight, Given: opened.Weight}
	}
	return nil
}

// CodecMismatchError reports that a store was opened with another codec than the one it
// was created with. It satisfies errors.Is(err, [ErrFormat]) and is read-only once
// returned.
//
// Concurrency: read-only once returned, and safe for concurrent use.
type CodecMismatchError struct {
	Of            string // "node key" or "relationship weight"
	Stored, Given string // the names; empty for a codec without one
}

func (e *CodecMismatchError) Error() string {
	name := func(s string) string {
		if s == "" {
			return "a codec without a name"
		}
		return fmt.Sprintf("codec %q", s)
	}
	return fmt.Sprintf("the store was created with %s for its %ss, and is opened with %s", name(e.Stored), e.Of, name(e.Given))
}

// Is reports whether target is [ErrFormat].
func (e *CodecMismatchError) Is(target error) bool { return target == ErrFormat }

// decodeCodecNames reads the codec names of page 0; ok is false when a length or the
// padding is wrong.
func decodeCodecNames(page *[PageSize]byte) (n CodecNames, ok bool) {
	field := func(lenOff, off int) (string, bool) {
		l := int(page[lenOff])
		if l > MaxCodecNameBytes || !zeroBytes(page[off+l:off+MaxCodecNameBytes]) {
			return "", false
		}
		return string(page[off : off+l]), true
	}
	var okKey, okWeight bool
	n.Key, okKey = field(fhKeyCodecLen, fhKeyCodec)
	n.Weight, okWeight = field(fhWeightCodecLen, fhWeightCodec)
	return n, okKey && okWeight && n.Validate() == nil
}
