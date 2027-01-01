// Package pagerecord is the page and record battery of GoGraph's test
// framework: randomised, seeded tests of the byte layouts of
// docs/storage-format-v1.md §1–§10 implemented by store/pagefile and
// store/record, run from a package of their own so that their cost is
// budgeted apart from the subject packages.
//
// # Responsibility and boundaries
//
// The battery checks, with values biased to their extremes by
// internal/testfw/randgen:
//
//   - encode/decode round trips of the §4 common header, the §5 file header
//     and meta page, the §7 record header and txid layout, the §8 node slot
//     and body, the §8.5 inline adjacency block, the §9 relationship slot,
//     the §9.2 weight encodings (record.DetectWeightEncoding), the §10 chain
//     references and VE1 values, and schema definitions;
//   - that every invalid record-header field value is refused
//     (record.Header.Validate);
//   - CRC32C: every single-bit flip of random pages is detected,
//     pagefile.ComputeCRC equals hash/crc32 Castagnoli over the §4.3 byte
//     range, and the §1.8 all-zero rule;
//   - pagefile.Allocator and pagefile.IDAllocator against models: no live page
//     or id is handed out twice, reserved positions are never returned, the
//     extent and the high-water are monotone, ids are never handed out before
//     their high-water is logged;
//   - slot and run geometry: no record crosses a page boundary (§1.7);
//   - pagefile.IOMode, and DirectIO on the operating-system backend as its
//     godoc states for the running platform;
//   - decoder fuzz targets (FuzzPageHeader, FuzzRecordHeader, FuzzAdjBlock,
//     FuzzChain) fed a seed-built valid encoding XORed with fuzz bytes: no
//     panic, and invalid input is refused with an error.
//
// It holds test files only (and this documentation): no exported API.
// It does not test the transactional stores (ChainStore, DenseStore,
// Claims) that need a running paged engine.
//
// # Concurrency contract
//
// The allocator tests drive each allocator from up to stress.MaxShortLevel
// goroutines, as the allocators document is safe; every other test is
// serial. The package holds no mutable package-level state.
package pagerecord
