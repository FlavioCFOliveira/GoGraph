// Package datasets gives GoGraph tests the benchmark framework's datasets
// through one access API with layer gating, caching and explicit offline
// behaviour (sprint 384, task 3642).
//
// # Responsibility
//
// datasets owns the test-time access to datasets: the catalogue (Catalogue,
// Lookup), the gate a test passes before using one (Require), the loaders
// that turn a dataset into dense-id arcs (Arcs), a CSR (CSR) or a paged store
// (BuildStore), a seeded induced subsample (Subsample), and the LDBC
// Graphalytics reference parameters, outputs and comparison rules (Params,
// Reference, ExactMatch, EquivalenceMatch, EpsilonMatch and the output
// conversion helpers), ported from bench/perf/tasks/quality/graphalytics.go.
//
// It reads data through the loaders that already exist and never changes
// them: internal/shapegen for the Graphalytics and SNAP downloads, and the
// bench generators (csrfix, bench/rmat, bench/dimacs9, the SNB-like fixture
// of bench/perf/fixture, bench/ldbc, bench/perf/tasks/portalbase). Because
// those bench packages import the engine, this package is imported only by
// external test packages and by the framework's algorithm and battery
// packages.
//
// # Environment
//
//   - GOGRAPH_TEST_DATASETS selects what happens when a downloadable dataset
//     is not on disk: "offline" (the default) skips the test as an
//     environment precondition, "fetch" downloads it through shapegen (or
//     portalbase.Fetch), "require" fails the test. Any other value fails the
//     test naming the variable.
//   - GOGRAPH_TEST_DATASET_CACHE is the directory of the parsed-CSR cache;
//     default os.UserCacheDir()/gograph-testfw-datasets.
//   - The download caches stay where their loaders keep them:
//     GOGRAPH_GRAPHALYTICS_DIR, GOGRAPH_SNAP_DIR (shapegen), and
//     /Volumes/DataAUX/datasets/portalbase/raw for Portal BASE.
//
// # Caching
//
// CSR caches the CSR of a downloaded dataset (Graphalytics, SNAP) as a
// csrfile named after the dataset, the loader version and the source
// checksum; it is written to a unique temporary name in the cache directory
// and renamed into place, so concurrent writers and readers see either no
// file or a whole one. Synthetic datasets are regenerated on every call:
// their generators live in bench/ and may change without any key changing.
//
// # Concurrency contract
//
// Catalogue, Lookup, Params, Reference, the comparators, the conversion
// helpers, Arcs, CSR and BuildStore are safe for concurrent use, also by
// several processes sharing one cache directory (distinct BuildStore calls
// need distinct directories). Require and Subsample use the test's Env and
// must be called on the test goroutine, like the Env itself. An ArcSet is
// immutable once returned and safe for concurrent reads.
package datasets
