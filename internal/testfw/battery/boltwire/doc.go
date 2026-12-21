// Package boltwire is the PackStream and Bolt protocol battery of GoGraph's
// test framework: test-only checks of bolt/packstream, bolt/proto and the
// bolt/server state machine against the official Bolt and PackStream
// specifications (neo4j/docs-bolt). It has no production surface; everything
// lives in its test files.
//
// # Responsibility
//
// The battery owns the wire-level properties of the code that decodes
// untrusted network bytes:
//
//   - PackStream round-trip identity of every value kind at the marker
//     boundaries (tiny int −16..127, INT_8/16/32/64 bounds, floats bit-exact
//     with NaN payloads, ±Inf and −0, strings, byte arrays, lists and maps of
//     0, 15, 16, 255, 256, 65 535 and 65 536 elements, structures of 0–15
//     fields), and the exact marker bytes, checked against a reference encoder
//     written from the specification's marker table.
//   - Malformed-input rejection: truncated values, reserved markers, length
//     prefixes beyond the input, over-deep nesting and decoded-memory
//     amplification are rejected with their typed errors, never a panic;
//     FuzzPackStreamDecode explores the rest, including the engine-wide
//     packstream.InboundBudget.
//   - Pooled encoders and decoders used from 8 goroutines.
//   - Handshake negotiation (proto.Negotiate) against a reference selector,
//     chunk framing at every chunk-size boundary with NOOP chunks, and the
//     round trip of every message of every supported Bolt version.
//   - The server state machine (READY, STREAMING, TX_READY, TX_STREAMING,
//     FAILED, AUTHENTICATION, NEGOTIATION, DEFUNCT), driven over loopback TCP
//     against a real bolt/server.Server.
//
// Assertions follow the specification. Where GoGraph diverges, the assertion is
// kept and gated with testfw.AwaitsFix, so it runs with
// GOGRAPH_TEST_AWAITSFIX=1.
//
// # Concurrency contract
//
// The tests are not parallel. The pool test owns its 8 goroutines; each state
// machine test owns its server and connections and stops them before it ends.
package boltwire
