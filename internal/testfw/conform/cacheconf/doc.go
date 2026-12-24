// Package cacheconf is the conformance suite of GoGraph's page cache
// (store/pagecache), the Go form of an Apache Lucene Base*TestCase: the page
// cache proves it honours its contract by calling Run from its own
// conform_test.go, with a factory that builds the cache under test.
//
// # Responsibility and boundaries
//
// cacheconf owns the contract tests of the bounded page cache made of an
// Arena, a FrameTable, a PageTable, an Evictor, a Pager and, optionally,
// a Prefetcher, over data files on the crash-simulating disk
// (internal/testfw/simdisk) behind the fault-injecting wrapper
// (internal/testfw/faultfs). Every row draws its cache configuration from the
// test seed (frame count down to one frame, reserve, write-back workers, I/O
// slots) and checks:
//
//   - model: random latch-and-write, read, pin, unpin, write-back and flush
//     sequences against a byte model of every page, read back through the
//     cache and, after a flush, from the file bytes (checksum verified); every
//     pin holds its frame against eviction, and no pin survives the row;
//   - write-back-on-eviction: more dirty pages than frames, every one read back
//     intact, so dirty victims were written back before reuse;
//   - exhaustion: with every frame pinned a fault fails with
//     pagecache.ErrCacheExhausted, within two seconds and without deadlock, and
//     succeeds again once the pins are released;
//   - random-victim (Caps.RandomVictim): the same seeded script run under the
//     default CLOCK policy and under a random victim choice observes identical
//     page contents;
//   - prefetch: pages read through a BulkRead ring after prefetch hints equal
//     the pages written;
//   - write-ahead: at least 1 000 page write-backs, each checked to carry a
//     page LSN the WAL gate had made durable before the page write began
//     (storage format §15.1), with the faultfs ordered log showing a WAL
//     fsync before every data-page write;
//   - concurrent: up to stress.MaxShortLevel goroutines incrementing and
//     reading overlapping pages lose no update and never read a torn page;
//   - racing-write-backs: two write-backs of one frame with a change between
//     their copies never leave the frame clean over a stale file page; gated
//     by testfw.AwaitsFix while the defect it found is open;
//   - validate: FrameTable.Validate accepts an optimistic section across
//     pins, shared latches and CLOCK touches, and refuses it across an
//     exclusive latch.
//
// The write-ahead check runs in every row: a recording layer beneath faultfs
// compares the page LSN of every page-sized write with the gate's durable LSN
// at that instant, because faultfs operations carry no payload.
//
// It does not construct the cache: the caller's Factory does, so a test can
// hand it a deliberately broken composition. It owns the files, the WAL gate,
// the evictor and prefetcher life cycle, and the close order of storage
// format §15.8.
//
// # Concurrency contract
//
// Run must be called on the test goroutine; its rows run serially as
// subtests and call the factory on the subtest's goroutine. The concurrent row
// drives the cache from up to stress.MaxShortLevel goroutines, which the page
// cache documents as safe. The package holds no mutable package-level state.
package cacheconf
