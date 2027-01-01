// Package synthkey defines the keys the engine gives the nodes that have no key of
// their caller: the nodes that Cypher's CREATE and MERGE make. It exists because the packages
// that must agree on them cannot import one another, and an export from any would enlarge the
// module's public API for a convention that is internal to the engine.
//
// # Two forms
//
// A derived key ([Derived]) is stored nowhere: the store builds it from the identity of the store,
// the id of the node and the epoch of its record when somebody asks for it (docs/design-derived-node-keys.md).
//
// A minted key is Prefix, an operator infix (empty for CREATE, "merge_" for MERGE) and a
// hexadecimal value of the graph's lpg.KeySequence. Earlier versions stored one for each node that
// Cypher made. Such stores, and the files exported from them, still have them; they are ordinary
// stored keys ([Value]).
//
// No key has both forms: the character after Prefix is 'n' in a derived key, and 'm' or a
// hexadecimal digit in a minted one.
//
// Everything here is immutable and safe for concurrent use.
package synthkey

import (
	"encoding/binary"
	"encoding/hex"
	"strconv"
	"strings"
)

// Prefix is the fixed prefix of every key of both forms.
const Prefix = "__cx_"

// Is reports whether k begins as the keys of both forms do.
func Is(k string) bool { return strings.HasPrefix(k, Prefix) }

// MergeInfix is the operator infix of the keys minted for MERGE.
const MergeInfix = "merge_"

// Value returns the sequence value of minted key k: the hexadecimal
// suffix after Prefix and an optional MergeInfix. ok is false when k is not
// a minted key or its suffix is not a hexadecimal uint64.
func Value(k string) (v uint64, ok bool) {
	suffix, found := strings.CutPrefix(k, Prefix)
	if !found {
		return 0, false
	}
	suffix = strings.TrimPrefix(suffix, MergeInfix)
	if suffix == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(suffix, 16, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// Generated reports whether k has the form of a key that the engine made, derived or minted.
func Generated(k string) bool {
	if _, ok := Value(k); ok {
		return true
	}
	_, ok := ParseDerived(k)
	return ok
}

// Derived is what the key of a node without a stored key says: the life of the node id ID that
// has epoch Epoch in the store Store.
//
// It is a plain comparable value.
type Derived struct {
	Store uint64
	ID    uint64 // below 2^56
	Epoch uint32 // below 2^24
}

// The layout of a derived key: derivedPrefix, the store in 16 digits, '_', the id in 14 digits,
// '_', the epoch in 6 digits. All digits are lower-case hexadecimal, so each Derived has exactly
// one key and all keys of one store begin alike ([DerivedPrefix]).
const (
	derivedPrefix = Prefix + "n"
	storeAt       = len(derivedPrefix)
	idAt          = storeAt + 16 + 1
	epochAt       = idAt + 14 + 1

	// DerivedLen is the length of every derived key.
	DerivedLen = epochAt + 6
)

// String returns the key of d.
func (d Derived) String() string {
	var b [DerivedLen]byte
	copy(b[:], derivedPrefix)
	var w [8]byte
	binary.BigEndian.PutUint64(w[:], d.Store)
	hex.Encode(b[storeAt:], w[:])
	b[idAt-1] = '_'
	binary.BigEndian.PutUint64(w[:], d.ID)
	hex.Encode(b[idAt:], w[1:])
	b[epochAt-1] = '_'
	binary.BigEndian.PutUint32(w[:], d.Epoch)
	hex.Encode(b[epochAt:], w[1:4])
	return string(b[:])
}

// DerivedPrefix returns the beginning that all derived keys of store have, and no other key of
// the length of one.
func DerivedPrefix(store uint64) string {
	return Derived{Store: store}.String()[:idAt]
}

// ParseDerived returns what the derived key k says. ok is false when k is none: only the exact
// text of [Derived.String] is one.
func ParseDerived(k string) (d Derived, ok bool) {
	if len(k) != DerivedLen || !strings.HasPrefix(k, derivedPrefix) || k[idAt-1] != '_' || k[epochAt-1] != '_' {
		return Derived{}, false
	}
	store, ok1 := parseHex(k[storeAt : idAt-1])
	id, ok2 := parseHex(k[idAt : epochAt-1])
	epoch, ok3 := parseHex(k[epochAt:])
	if !ok1 || !ok2 || !ok3 {
		return Derived{}, false
	}
	return Derived{Store: store, ID: id, Epoch: uint32(epoch)}, true //nolint:gosec // G115: six digits
}

// parseHex returns the value of s, at most 16 lower-case hexadecimal digits.
func parseHex(s string) (v uint64, ok bool) {
	for i := range len(s) {
		c := s[i]
		switch {
		case '0' <= c && c <= '9':
			c -= '0'
		case 'a' <= c && c <= 'f':
			c -= 'a' - 10
		default:
			return 0, false
		}
		v = v<<4 | uint64(c)
	}
	return v, true
}
