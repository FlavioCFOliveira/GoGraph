// Package randgen holds the biased random generators of GoGraph's test
// framework: scalars, strings, byte slices, temporal and spatial values,
// property values, labelled property graphs and transactional workloads. It is
// modelled on the generators of the Apache Lucene test framework
// (randomizedtesting BiasedNumbers, TestUtil.randomUnicodeString and
// randomRealisticUnicodeString, LuceneTestCase.newBytesRef, GeoTestUtil,
// TestStressNRT), which find boundary defects by preferring "evil" inputs —
// exact bounds, values one step from them, zero, simple proportions, unusual
// bit patterns, mixed code-point widths, offset sub-slices — over uniform ones.
//
// # Responsibility
//
// randgen turns a *rand.Rand into test inputs. It owns the value domains and
// their biases, the shape of a random graph ([Graph]) and of a random sequence
// of transactions ([Workload]), and the dry-run model that labels each
// workload operation expected to fail ([Op.ExpectError]). It does not open a
// store, apply a graph or a workload, or check results: the store factory and
// the model-duel oracles of the framework do. It is used by test packages only.
//
// # Determinism
//
// Every generator is a pure function of its arguments and of the *rand.Rand it
// is given: the same generator state and arguments yield the same value on
// every run and platform. No generator reads the clock, the environment, a
// file or a global random source. Draw the generator from
// testfw.Env.Rand so a failure reproduces from its seed.
//
// # Preconditions
//
// A generator whose arguments violate its documented precondition (an empty
// range, a negative length, a negative count in a spec) panics with a message
// naming the argument, as math/rand does: such a call is a defect of the test
// that makes it, not a condition a test recovers from.
//
// # Concurrency contract
//
// Every function of the package is safe for concurrent use with distinct
// *rand.Rand values. A *rand.Rand is not safe for concurrent use, so one
// generator must not be shared between goroutines; give each goroutine its own
// from testfw.Env.Fork. Returned values are owned by the caller; a returned
// value never aliases another returned value or package state.
package randgen
