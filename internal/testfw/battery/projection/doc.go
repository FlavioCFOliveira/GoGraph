// Package projection is the out-of-core and projection battery of GoGraph's
// test framework: randomised, model-checked tests of the read paths every
// store-backed whole-graph algorithm goes through — the Tier 2 CSR file
// (store/csrfile), the budgeted CSR projection of the paged store
// (graph/csr/storecsr), the store-backed algorithm runner behind every
// <Algo>Store entry point (search/internal/storeproj, reached through those
// entry points) and the refcounted generation publisher (graph/generation) —
// modelled on the Apache Lucene test framework (BaseDirectoryTestCase
// round trips, back-compat fixtures, header fuzzing, concurrent close).
//
// # Responsibility and boundaries
//
//   - csrfile (TestCSRFileRoundTrip, TestCSRFileExport, TestCSRFileFrozenFixture,
//     TestCSRFileReaderClose, FuzzCSRFileHeader): WriteToFile then Open
//     returns the CSR for every weight kind, through the operating system and
//     through the in-memory simdisk seam (WriteToFileWith, OpenWith);
//     ExportFromStore writes the file WriteToFile writes for the storecsr
//     projection of the same snapshot and filter, byte for byte; the frozen
//     testdata/v1 fixture still reads with its frozen header; Read after Close
//     returns ErrReaderClosed and Close waits for an in-flight Read; no header
//     makes Open or DecodeHeader panic, and every refusal is a typed error.
//   - storecsr (TestStoreCSRDuel, TestStoreCSRBudget, TestStoreCSRRevoked): the
//     projection holds, per store node id, exactly the model's outgoing arcs
//     (target, relationship id, weight), ghost slots for ids the snapshot does
//     not see, under random label and type filters; every budget below the
//     projection's cost is refused with memtrack.ErrPoolExhausted and leaves
//     the account balance where it was; a revoked snapshot fails with
//     mvcc.ErrSnapshotTooOld.
//   - storeproj (TestStoreProjections): KatzStore — whose walk counts see
//     every parallel arc — returns, bit for bit, Katz over P, P.BuildReverse()
//     and P.BuildSymmetric() for the Outgoing, Incoming and Undirected
//     projections, P being the storecsr projection checked against the model;
//     reciprocal relationships are parallel arcs of the undirected projection;
//     a nil account returns search.ErrNoBudget, an undeclared projection
//     search.ErrProjection, a refused budget memtrack.ErrPoolExhausted.
//   - generation (TestGenerationStress, TestGenerationErrors): readers,
//     publishers and a closer at once never observe a refcount below one on a
//     held generation; PublishWithDrain past its timeout returns
//     ErrDrainTimeout; a pinned/unpinned mismatch returns ErrPinMismatch;
//     Publish after Close returns ErrClosed.
//
// It holds test files only (and this documentation): no exported API.
//
// # Lucene mapping
//
//   - BaseDirectoryTestCase write/read round trips → the csrfile round trips
//     over two filesystems.
//   - TestBackwardsCompatibility frozen indexes → testdata/v1/sample.csr.
//   - The CorruptIndexException tests and fuzzed codec headers →
//     FuzzCSRFileHeader.
//   - TestIndexReaderClose / NRT reader refcounting → the generation stress and
//     the reader close row.
//
// Deviations, each for a GoGraph reason: search/internal/storeproj is an
// internal package of search, which the Go toolchain lets only search/...
// import, so its three projections are observed through KatzStore, the public
// entry point that takes the projection and whose result depends on arc
// multiplicity; csrfile's mmap path is exercised on the operating-system
// backend only, simdisk having no file to map.
//
// # Concurrency contract
//
// Tests run sequentially; the generation and reader-close rows drive one
// value from several goroutines, as those types document. The package holds
// no mutable package-level state.
package projection
