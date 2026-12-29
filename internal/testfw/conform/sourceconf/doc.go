// Package sourceconf is the conformance suite of search.AdjacencySource, the
// adjacency every *Source algorithm of package search reads, and its asserting
// wrapper: the Go form of the Apache Lucene test framework's base test cases
// and of its asserting, read-counting wrappers (AssertingLeafReader).
//
// # Responsibility and boundaries
//
// [Run] checks one implementation through fixtures its factory builds — a
// source and the arcs it must serve, in the order the implementation
// documents (forward-CSR order for search.CSRSource, the kernel order for
// search.CursorSource):
//
//   - arcs: Out and In of every node, and of absent nodes, equal the model's
//     arcs as multisets and in the documented order, with Err nil;
//   - has: Has reports every model node and no absent one;
//   - busy: an Out or In started while an iteration is open yields nothing,
//     the open iteration still yields all its arcs, and Err then reports
//     search.ErrSourceBusy;
//   - kept: a sequence that is kept while Out and In are called for other nodes,
//     or ranged over twice, yields the arcs of its own node, with Err nil;
//     ranged over while an iteration is open it yields nothing, as in busy;
//   - break-reset: an iteration broken early, then a new one over the same
//     node, yields every arc, and a new iteration resets Err;
//   - cancel (Caps.Cancel): an iteration under a cancelled context ends with
//     an Err wrapping context.Canceled;
//   - revoke (Caps.Revoke): after the fixture's Revoke, Has fails and an
//     iteration ends with an error wrapping mvcc.ErrSnapshotTooOld.
//
// [Asserting] wraps any source: it records protocol misuse (an iteration
// started while one is open),
// counts Out and In calls and the arcs yielded, and can cancel a context after
// k arcs, for bounded-cancellation harnesses.
//
// sourceconf imports only package search, graph and the test framework, so
// any implementation's external test package can call it without an import
// cycle. It builds no source: the caller's factory does.
//
// # Concurrency contract
//
// Run must be called on the test goroutine; its rows run serially as subtests
// and use each source from one goroutine, as AdjacencySource requires. An
// AssertingSource is, like the source it wraps, owned by one goroutine.
package sourceconf
