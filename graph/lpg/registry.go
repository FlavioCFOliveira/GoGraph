package lpg

import (
	"sync"
	"sync/atomic"
)

// registry.go — the label and property-key intern tables used by the schema
// package (graph/lpg/schema). They are standalone values: a Graph holds none.

// labelNames is an immutable id→name table published by
// [LabelRegistry] via copy-on-write. Once stored into the registry's
// atomic pointer it is never mutated; a new interning allocates a fresh
// table. Readers load the pointer once with zero synchronisation and
// index into the slice, so the read path (Resolve) is fully lock-free.
type labelNames struct {
	names []string
}

// forwardLabelName is the immutable name→id table published by
// [LabelRegistry] via copy-on-write. Once stored it is never mutated;
// interning a previously unseen name allocates a fresh map. Readers
// (Lookup) load the pointer once with zero synchronisation, so the name→id
// read path is fully lock-free — matching the id→name Resolve path.
type forwardLabelName struct {
	m map[string]LabelID
}

// LabelRegistry interns label names and assigns sequential LabelIDs.
// It is safe for concurrent use.
//
// Both read paths are fully lock-free: [LabelRegistry.Lookup] (name→id)
// loads the immutable forward table through an [atomic.Pointer] and
// [LabelRegistry.Resolve] (id→name) loads the immutable id→name snapshot,
// neither taking any lock. The write path ([LabelRegistry.Intern] of a
// previously unseen name — a rare event) serialises under a mutex, builds
// fresh immutable tables extended by one entry, and publishes them — the
// id→name snapshot before the name→id table — so any reader that observes
// an id from Lookup can already Resolve it, and any reader that observes an
// id in a bag observes (by release/acquire ordering through that bag's own
// publication) tables at least as new as the ones Intern published. Lookup
// and Resolve therefore never miss a live id.
type LabelRegistry struct {
	// fwd holds the immutable name→id table. Loaded lock-free by Lookup;
	// swapped under mu by Intern.
	fwd atomic.Pointer[forwardLabelName]
	// snap holds the immutable id→name table. Loaded lock-free by
	// Resolve; swapped under mu by Intern.
	snap atomic.Pointer[labelNames]
	// mu serialises Intern (the write path) only; the read paths never take
	// it. The steady-state label vocabulary is small and stable, so Intern
	// is contended only while the vocabulary is first built up.
	mu sync.Mutex
}

// NewLabelRegistry returns an empty registry.
func NewLabelRegistry() *LabelRegistry {
	r := &LabelRegistry{}
	r.snap.Store(&labelNames{})
	r.fwd.Store(&forwardLabelName{m: make(map[string]LabelID)})
	return r
}

// Intern returns a stable LabelID for name, allocating one on first
// encounter. It runs on the write path only (label assignment). A
// lock-free fast path returns an already-interned id without taking the
// mutex; only the first interning of a previously unseen name serialises
// under mu to publish the extended tables. The steady-state label
// vocabulary is small and stable.
//
// It refuses a name longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], allocating nothing (rmp #2748). This is a breaking change:
// Intern used to return the id alone and accept a name of any length.
func (r *LabelRegistry) Intern(name string) (LabelID, error) {
	if err := CheckToken("label", name); err != nil {
		return 0, err
	}
	return r.intern(name), nil
}

// intern is [LabelRegistry.Intern] without the length check, for the callers
// in this package that have already run [CheckToken] on name at their own
// entry, before changing any state.
func (r *LabelRegistry) intern(name string) LabelID {
	if id, ok := r.fwd.Load().m[name]; ok {
		return id
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.fwd.Load()
	if id, ok := cur.m[name]; ok { // re-check under the lock
		return id
	}
	names := r.snap.Load()
	id := LabelID(len(names.names))
	nextNames := &labelNames{names: make([]string, len(names.names)+1)}
	copy(nextNames.names, names.names)
	nextNames.names[id] = name
	nextFwd := &forwardLabelName{m: make(map[string]LabelID, len(cur.m)+1)}
	for k, v := range cur.m {
		nextFwd.m[k] = v
	}
	nextFwd.m[name] = id
	// Publish id→name before name→id so a reader that observes the new id
	// via Lookup can already Resolve it.
	r.snap.Store(nextNames)
	r.fwd.Store(nextFwd)
	return id
}

// Lookup returns the LabelID for name and true, or 0 and false when name
// has not been interned. It is lock-free: it loads the immutable name→id
// table once and reads it, so concurrent per-row label-predicate lookups
// never serialise nor bounce a shared reader-count cache line.
func (r *LabelRegistry) Lookup(name string) (LabelID, bool) {
	id, ok := r.fwd.Load().m[name]
	return id, ok
}

// Resolve returns the name interned under id, or the empty string and
// false when id is unknown. It is lock-free: it loads the immutable
// id→name snapshot once and indexes into it.
func (r *LabelRegistry) Resolve(id LabelID) (string, bool) {
	s := r.snap.Load()
	if uint64(id) >= uint64(len(s.names)) {
		return "", false
	}
	return s.names[id], true
}

// propertyKeyNames is an immutable id→name table published by
// [PropertyKeyRegistry] via copy-on-write. Once stored it is never
// mutated; a new interning allocates a fresh table. Readers load the
// pointer once with zero synchronisation, so the read path (Resolve) is
// fully lock-free.
type propertyKeyNames struct {
	names []string
}

// forwardKeyName is the immutable name→id table published by
// [PropertyKeyRegistry] via copy-on-write. Once stored it is never
// mutated; interning a previously unseen name allocates a fresh map.
// Readers (Lookup) load the pointer once with zero synchronisation, so the
// name→id read path is fully lock-free — matching the id→name Resolve path.
type forwardKeyName struct {
	m map[string]PropertyKeyID
}

// PropertyKeyRegistry interns property names and assigns sequential
// PropertyKeyIDs. It is safe for concurrent use.
//
// Both read paths are fully lock-free: [PropertyKeyRegistry.Lookup]
// (name→id) loads the immutable forward table through an [atomic.Pointer]
// and [PropertyKeyRegistry.Resolve] (id→name) loads the immutable id→name
// snapshot, neither taking any lock. The write path
// ([PropertyKeyRegistry.Intern] of a previously unseen name) serialises
// under a mutex, builds fresh immutable tables extended by one entry, and
// publishes them — the id→name snapshot first, then the name→id table — so
// any reader that observes an id from Lookup can already Resolve it, and
// any reader that observes id in a property bag observes (by
// release/acquire ordering through that bag's own publication) tables at
// least as new as the ones Intern published. Lookup/Resolve therefore
// never miss a live id. Per-row property predicates hit Lookup once per
// access per reader; making it lock-free removes the RWMutex reader-count
// atomic that otherwise bounces across cores under concurrent scans. The
// O(n) copy on intern is a deliberate trade: the property-key vocabulary
// is append-mostly schema, interned at warm-up and read billions of times.
type PropertyKeyRegistry struct {
	// fwd holds the immutable name→id table. Loaded lock-free by Lookup;
	// swapped under mu by Intern.
	fwd atomic.Pointer[forwardKeyName]
	// snap holds the immutable id→name table. Loaded lock-free by
	// Resolve; swapped under mu by Intern.
	snap atomic.Pointer[propertyKeyNames]
	// mu serialises Intern (the write path) only; the read paths never take
	// it. The steady-state property vocabulary is small and stable, so
	// Intern is contended only while the vocabulary is first built up.
	mu sync.Mutex
}

// NewPropertyKeyRegistry returns an empty registry.
func NewPropertyKeyRegistry() *PropertyKeyRegistry {
	r := &PropertyKeyRegistry{}
	r.snap.Store(&propertyKeyNames{})
	r.fwd.Store(&forwardKeyName{m: make(map[string]PropertyKeyID)})
	return r
}

// Intern returns a stable PropertyKeyID for name. It runs on the write
// path only (property assignment). A lock-free fast path returns an
// already-interned id without taking the mutex; only the first interning
// of a previously unseen name serialises under mu to publish the extended
// tables. The steady-state property vocabulary is small and stable.
//
// It refuses a name longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], allocating nothing (rmp #2748). This is a breaking change:
// Intern used to return the id alone and accept a name of any length.
func (r *PropertyKeyRegistry) Intern(name string) (PropertyKeyID, error) {
	if err := CheckToken("property key", name); err != nil {
		return 0, err
	}
	return r.intern(name), nil
}

// intern is [PropertyKeyRegistry.Intern] without the length check, for the
// callers in this package that have already run [CheckToken] on name at their
// own entry, before changing any state.
func (r *PropertyKeyRegistry) intern(name string) PropertyKeyID {
	if id, ok := r.fwd.Load().m[name]; ok {
		return id
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.fwd.Load()
	if id, ok := cur.m[name]; ok { // re-check under the lock
		return id
	}
	names := r.snap.Load()
	id := PropertyKeyID(len(names.names))
	nextNames := &propertyKeyNames{names: make([]string, len(names.names)+1)}
	copy(nextNames.names, names.names)
	nextNames.names[id] = name
	nextFwd := &forwardKeyName{m: make(map[string]PropertyKeyID, len(cur.m)+1)}
	for k, v := range cur.m {
		nextFwd.m[k] = v
	}
	nextFwd.m[name] = id
	// Publish id→name before name→id so a reader that observes the new id
	// via Lookup can already Resolve it.
	r.snap.Store(nextNames)
	r.fwd.Store(nextFwd)
	return id
}

// Lookup returns the PropertyKeyID for name and true when known. It is
// lock-free: it loads the immutable name→id table once and reads it, so
// concurrent per-row property-predicate lookups never serialise nor bounce
// a shared reader-count cache line.
func (r *PropertyKeyRegistry) Lookup(name string) (PropertyKeyID, bool) {
	id, ok := r.fwd.Load().m[name]
	return id, ok
}

// Resolve returns the name interned under id. It is lock-free: it loads
// the immutable id→name snapshot once and indexes into it.
func (r *PropertyKeyRegistry) Resolve(id PropertyKeyID) (string, bool) {
	s := r.snap.Load()
	if uint64(id) >= uint64(len(s.names)) {
		return "", false
	}
	return s.names[id], true
}
