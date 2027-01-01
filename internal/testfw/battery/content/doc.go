// Package content is the battery that compares the whole content of a store, written through
// Cypher by concurrent writers, with an exact model: after a power failure, during and after a
// full disk, after a failed fsync, and in a store many times larger than its page cache.
//
// # Responsibility and boundaries
//
// Each writer owns its nodes and relationships and holds a model of them; the hubs their
// relationships lead to, and a counter in each hub, belong to all, so writers conflict. The
// content after any commit of a writer is one state of its history. A snapshot is right when
// what it shows of every writer is a state of its history and the counters of the hubs are the
// sums of these states. The load has labels, UNIQUE and other constraints, indexes of every kind
// that come and go, long values, parallel relationships and self loops, dense nodes, MERGE,
// FOREACH, DETACH DELETE, explicit and autocommit transactions, rollbacks and deadlines.
//
// Beside the comparison every check reads by an index and by a scan, counts by the counters and
// by rows, and the relationships from both ends. A store that is closed at the end passes
// storecheck at level 3.
//
//   - TestPowerLoss: the load on the simulated disk (internal/testfw/simdisk) ends in a kill, a
//     power failure, one with torn sectors, or a failed fsync of a file or a directory after
//     which the process dies or the store stops; some recoveries are cut as well, by a crash or
//     by a second failed fsync. Backups taken during the load are opened after the crash and
//     must hold a state between their begin and their end.
//   - TestNoRoom: the data files have no room for a time, while the log has. The writers go on,
//     with deadlines and with transactions larger than the page cache. The store must not stop,
//     no commit refused for lack of room may be there, and it must commit again by itself once
//     there is room.
//   - TestLargerThanCache: beside the load, a ballast many times larger than the page cache, of
//     which every version is known; long readers of both kinds, a small undo space, reopens.
//   - TestContentDetectors: each check must report an injected defect: a log fsync that lies, a
//     refused page write that reports success, a page write that is dropped.
//
// The crash battery (internal/testfw/battery/crash) covers one writer below Cypher, where the
// crash point reproduces from the seed; ioerr covers random I/O errors; endurance covers hours
// of load and growth. Here several goroutines write, so a seed fixes the draws and not the
// order in which they meet.
//
// # Layers
//
// Short: a few seconds a test. Soak: minutes, with outages of up to three minutes.
//
// It holds test files only (and this documentation): no exported API.
//
// # Concurrency contract
//
// The tests run one at a time; the goroutines of a load end before the test compares. The
// package holds no mutable package-level state.
package content
