// Package graphconf holds the conformance suites of the core graph contracts
// of package graph, the Go form of the Apache Lucene test framework's
// Base*TestCase classes: an implementation proves it honours a contract by
// calling the suite from one of its tests.
//
// # Responsibility and boundaries
//
// graphconf owns three suites, each over int64 keys and float64 weights:
//
//   - RunGraph checks graph.Graph: random sequences of AddNode, AddEdge
//     (parallel edges and self-loops included) and RemoveEdge against a
//     multiset model — Order, Size (parallel edges count separately), HasEdge
//     and Neighbours compared as multisets with bit-exact weights, nothing for
//     an unknown node — and, when GraphCaps declares a bounded resource, that
//     an AddEdge refused with the bound's error publishes no edge.
//   - RunGraphV2 checks graph.GraphV2: the same sequences through the fallible
//     point reads and views, a View pinned at open unchanged by later writes,
//     and Order and Size honouring a cancelled or expired context.
//   - RunView checks graph.View: contents equal to the model, Nodes in
//     ascending NodeID order, isolation from later writes, early-stopped
//     iterators, ErrViewClosed after Close (idempotent), cancellation recorded
//     in a sticky Err, and, when ViewCaps declares it, identical answers to
//     concurrent readers while a writer runs.
//
// It imports only package graph and the test framework, so any
// implementation's external test package can call it without an import cycle.
// It does not construct implementations: the caller's factory does, with its
// own configuration (for example engcfg's randomised engine options).
//
// Every failure names the operation index, the operation, the observed and
// expected values and the last operations applied; the testfw REPRODUCE line
// replays the same sequence.
//
// # Concurrency contract
//
// The Run functions must be called on the test goroutine and run their
// contract tests serially, as subtests. The factories are called on the
// subtest's goroutine. A graph or view handed to a suite is used by one
// goroutine, except in RunView's concurrent-readers test, which reads one view
// from eight goroutines while a ninth writes to the graph, as ViewCaps
// declares the implementation allows.
package graphconf
