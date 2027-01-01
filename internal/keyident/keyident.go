// Package keyident tells which user keys name one node, for code that compares keys or keeps
// something by key outside the store.
//
// The store keeps a key in its encoded form, so two keys name one node when these forms are equal.
// For most types == says the same. It does not where a float is in the key: 0.0 == -0.0, and a NaN
// differs from itself. Such keys are compared and mapped here by their encoded form; keys of all
// other types by themselves, at the cost of one branch.
//
// The types of this package are not safe for concurrent use.
package keyident

import (
	"encoding/binary"
	"reflect"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
)

// maxKeptBuf bounds the buffer that a Keys keeps between two calls.
const maxKeptBuf = 4096

// Keys compares the keys of one store.
type Keys[N comparable] struct {
	codec codec.Codec[N] // nil where == is exact
	buf   []byte
}

// New returns the Keys of a store whose user keys c encodes. c is not used, and may be nil, when
// [Exact] is true for N.
func New[N comparable](c codec.Codec[N]) *Keys[N] {
	if Exact[N]() {
		return &Keys[N]{}
	}
	return &Keys[N]{codec: c}
}

// Exact reports whether two keys of type N that are equal in Go are the same to the last bit, so
// that every codec writes them alike.
func Exact[N comparable]() bool { return exact(reflect.TypeFor[N]()) }

func exact(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	case reflect.Array:
		return exact(t.Elem())
	case reflect.Struct:
		for i := range t.NumField() {
			if f := t.Field(i); f.Name == "_" || !exact(f.Type) { // == passes over blank fields
				return false
			}
		}
		return true
	}
	return false
}

// Same reports whether x and y name one node.
func (k *Keys[N]) Same(x, y N) bool {
	if k.codec == nil {
		return x == y
	}
	a, ok := k.encode(x)
	b, ok2 := k.encode(y)
	return ok && ok2 && a == b
}

// EqualsItself reports whether key == key: false for a key that holds a NaN.
func (k *Keys[N]) EqualsItself(key N) bool {
	if k.codec == nil {
		return true
	}
	other := key
	return key == other
}

// encode returns the encoded form of the keys, each behind its length. ok is false for a key
// that the codec refuses; the store refuses it too.
func (k *Keys[N]) encode(keys ...N) (_ string, ok bool) {
	b := k.buf[:0]
	for _, key := range keys {
		at := len(b)
		enc, err := k.codec.Encode(append(b, 0, 0, 0, 0, 0, 0, 0, 0), key)
		if err != nil {
			return "", false
		}
		b = enc
		binary.LittleEndian.PutUint64(b[at:], uint64(len(b)-at-8)) //nolint:gosec // G115: a length
	}
	if k.buf = b[:0]; cap(b) > maxKeptBuf {
		k.buf = nil
	}
	return string(b), true
}

// Map holds a value for each node named by K, one key or, as [2]N, the two of a pair. A key that
// the codec refuses names no node and is not kept.
type Map[K comparable, V any] struct {
	split func(K) (string, bool) // the encoded form, nil where == is exact
	exact map[K]V
	coded map[string]V
}

// NewMap returns an empty map by key.
func NewMap[N comparable, V any](k *Keys[N]) *Map[N, V] {
	return newMap[N, N, V](k, func(key N) (string, bool) { return k.encode(key) })
}

// NewPairMap returns an empty map by pair of keys.
func NewPairMap[N comparable, V any](k *Keys[N]) *Map[[2]N, V] {
	return newMap[N, [2]N, V](k, func(p [2]N) (string, bool) { return k.encode(p[0], p[1]) })
}

func newMap[N, K comparable, V any](k *Keys[N], split func(K) (string, bool)) *Map[K, V] {
	m := &Map[K, V]{}
	if k.codec == nil {
		m.exact = make(map[K]V)
	} else {
		m.split, m.coded = split, make(map[string]V)
	}
	return m
}

// Get returns the value of key.
func (m *Map[K, V]) Get(key K) (v V, ok bool) {
	if m.split == nil {
		v, ok = m.exact[key]
		return v, ok
	}
	if s, named := m.split(key); named {
		v, ok = m.coded[s]
	}
	return v, ok
}

// Set sets the value of key.
func (m *Map[K, V]) Set(key K, v V) {
	if m.split == nil {
		m.exact[key] = v
	} else if s, ok := m.split(key); ok {
		m.coded[s] = v
	}
}

// Delete removes key.
func (m *Map[K, V]) Delete(key K) {
	if m.split == nil {
		delete(m.exact, key)
	} else if s, ok := m.split(key); ok {
		delete(m.coded, s)
	}
}

// Len returns the number of keys.
func (m *Map[K, V]) Len() int { return len(m.exact) + len(m.coded) }

// Clear removes every key and keeps the memory.
func (m *Map[K, V]) Clear() {
	clear(m.exact)
	clear(m.coded)
}
