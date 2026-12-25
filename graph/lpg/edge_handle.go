package lpg

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// ErrEdgeHandleNotFound is returned by the by-handle writes of [Graph] and
// [WriteView] ([Graph.SetEdgePropertyByHandle],
// [Graph.DelEdgePropertyByHandle], [Graph.SetEdgeLabelByHandle],
// [Graph.RemoveEdgeInstanceByHandle], their id-keyed forms and their WriteView
// forms) when no relationship of the directed pair has the handle: the handle
// is 0, an endpoint is absent, or the handle names no relationship of the pair.
// The refused call changes nothing. The returned error wraps
// ErrEdgeHandleNotFound and names the handle; match it with [errors.Is]. It is
// not retryable: the same call fails again until a relationship with that
// handle exists on the pair.
var ErrEdgeHandleNotFound = errors.New("lpg: no relationship of the pair carries the edge handle")

// AnyEdgeHandlePropertyEverWritten reports whether
// [Graph.EdgePropertiesByHandle] and its variants can return anything, so a
// caller can skip a read whose only use is to discover that it is empty. A
// false result would be a proof of absence; a true result is not a proof of
// presence. The store may hold relationship properties at any time, so it
// always returns true.
//
// Safe for concurrent use.
func (g *Graph[N, W]) AnyEdgeHandlePropertyEverWritten() bool {

	return true // the store may hold relationship properties; never skip the read

}

// HasEdgeHandleLabelRecordByID reports whether the relationship with handle on
// the directed pair (srcID, dstID) exists at the newest committed state and has
// a non-empty type. It allocates no type-name slice, unlike a test of
// [Graph.EdgeLabelsByHandle]'s result.
//
// Safe for concurrent use. It is lossy: a storage failure reads as false (see
// the package documentation).
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) HasEdgeHandleLabelRecordByID(srcID, dstID graph.NodeID, handle uint64) bool {

	rel, _, found := g.bRel(nil, nil, srcID, dstID, handle, false)
	return found && rel.Type != ""

}

// HasEdgeHandleLabelRecordByIDAsOf is [Graph.HasEdgeHandleLabelRecordByID] at
// snap. A nil snap reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as false.
//
// The ids and the handle are valid only while their nodes and the relationship exist: see
// [Graph.NodeLabelsByID] and [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) HasEdgeHandleLabelRecordByIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) bool {

	rel, _, found := g.bRel(snap, nil, srcID, dstID, handle, false)
	return found && rel.Type != ""

}

// SetEdgeLabelByHandle re-asserts type name on the relationship from src to dst
// with handle. A relationship's type is fixed at creation, so the call refuses
// with an error wrapping [ErrRelTypeImmutable] when the relationship has
// another type, and is a no-op when it already has type name. It refuses with
// an error wrapping [ErrEdgeHandleNotFound], changing nothing, when no
// relationship from src to dst has handle: handle 0, an absent endpoint, or a
// handle of no relationship of the pair.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. SetEdgeLabelByHandle is safe for concurrent
// use.
func (g *Graph[N, W]) SetEdgeLabelByHandle(src, dst N, handle uint64, name string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		rel, err := bwHandle(ctx, w, src, dst, handle)
		if err != nil {
			return err
		}
		return bwSetRelLabel(rel, true, name)
	})

}

// EdgeLabelsByHandle returns the type of the relationship from src to dst with
// handle at the newest committed state, as a one-element slice; nil when the
// relationship does not exist or has an empty type. A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil (see the
// package documentation).
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgeLabelsByHandle(src, dst N, handle uint64) []string {

	rel, _, found := g.bRelKeyed(nil, nil, src, dst, handle, false)
	return relLabels(rel, found)

}

// EdgeLabelsByHandleAsOf is [Graph.EdgeLabelsByHandle] at snap. A nil snap
// reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgeLabelsByHandleAsOf(src, dst N, handle uint64, snap *Snapshot) []string {

	rel, _, found := g.bRelKeyed(snap, nil, src, dst, handle, false)
	return relLabels(rel, found)

}

// SetEdgePropertyByHandle sets property key to value on the relationship from
// src to dst with handle, and on no other. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no relationship from src to
// dst has handle: handle 0, an absent endpoint, or a handle of no relationship
// of the pair. The installed [SchemaValidator] runs before anything is written,
// and its refusal is returned. A property key longer than [MaxTokenLen] bytes
// is refused with an error wrapping [ErrTokenTooLong], and nothing is written.
//
// # How long a handle is valid
//
// A handle is the record id of its relationship, and is valid only while that
// relationship exists: some time after its deletion a new relationship gets the
// same handle. One of another pair is refused as above, but one of the SAME pair
// cannot be told from the old one, and the call then changes it. So read the
// handle and use it in one transaction ([Graph.ApplyVersioned]), and do not keep
// it longer. To find a relationship again later, give it a property of its own.
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. SetEdgePropertyByHandle is safe for concurrent
// use.
func (g *Graph[N, W]) SetEdgePropertyByHandle(src, dst N, handle uint64, key string, value PropertyValue) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.SetRelProperty(ctx, handle, key, value)
	})

}

// EdgePropertiesByHandle returns the properties of the relationship from src to
// dst with handle at the newest committed state; nil when handle is 0, an
// endpoint is absent, the pair has no relationship with handle, or the
// relationship has no properties. A transaction reads its own writes through
// [Graph.WriterViewOf].
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil (see the
// package documentation).
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgePropertiesByHandle(src, dst N, handle uint64) map[string]PropertyValue {

	_, props, _ := g.bRelKeyed(nil, nil, src, dst, handle, true)
	return props

}

// EdgePropertiesByHandleAsOf is [Graph.EdgePropertiesByHandle] at snap. A nil
// snap reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as nil.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgePropertiesByHandleAsOf(src, dst N, handle uint64, snap *Snapshot) map[string]PropertyValue {

	_, props, _ := g.bRelKeyed(snap, nil, src, dst, handle, true)
	return props

}

// EdgePropertyByHandle returns property key of the relationship from src to dst
// with handle at the newest committed state, and whether it is set: false when
// handle is 0, an endpoint is absent, the pair has no relationship with handle,
// or the relationship has no such property.
//
// Safe for concurrent use. It is lossy: a storage failure reads as not set (see
// the package documentation).
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgePropertyByHandle(src, dst N, handle uint64, key string) (PropertyValue, bool) {

	_, props, _ := g.bRelKeyed(nil, nil, src, dst, handle, true)
	v, ok := props[key]
	return v, ok

}

// EdgePropertyByHandleAsOf is [Graph.EdgePropertyByHandle] at snap. A nil snap
// reads the newest committed state.
//
// Safe for concurrent use. It is lossy: a storage failure reads as not set.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
func (g *Graph[N, W]) EdgePropertyByHandleAsOf(src, dst N, handle uint64, key string, snap *Snapshot) (PropertyValue, bool) {

	_, props, _ := g.bRelKeyed(snap, nil, src, dst, handle, true)
	v, ok := props[key]
	return v, ok

}

// DelEdgePropertyByHandle removes property key from the relationship from src
// to dst with handle, leaving its other properties and every parallel
// relationship untouched; it is a no-op when the relationship has no such
// property. It refuses with an error wrapping [ErrEdgeHandleNotFound], changing
// nothing, when no relationship from src to dst has handle: handle 0, an absent
// endpoint, or a handle of no relationship of the pair. A Cypher REMOVE r.x, or
// SET r.x = null, on one of several parallel relationships uses it.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. DelEdgePropertyByHandle is safe for concurrent
// use.
func (g *Graph[N, W]) DelEdgePropertyByHandle(src, dst N, handle uint64, key string) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return w.RemoveRelProperty(ctx, handle, key)
	})

}

// RemoveEdgeInstanceByHandle removes every property of the relationship from
// src to dst with handle; the relationship, its type and every parallel
// relationship stay. It refuses with an error wrapping [ErrEdgeHandleNotFound],
// changing nothing, when no relationship from src to dst has handle: handle 0,
// an absent endpoint, or a handle of no relationship of the pair.
//
// The handle is valid only while its relationship exists: see [Graph.SetEdgePropertyByHandle].
//
// It runs as one implicit storage transaction (see the package documentation)
// and returns the store's error. RemoveEdgeInstanceByHandle is safe for
// concurrent use.
func (g *Graph[N, W]) RemoveEdgeInstanceByHandle(src, dst N, handle uint64) error {

	return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
		if _, err := bwHandle(ctx, w, src, dst, handle); err != nil {
			return err
		}
		return bwClearRelProperties(ctx, w, handle)
	})

}
