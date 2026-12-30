// Package migrate converts a store of the previous engine (a published
// store/snapshot directory and a logical write-ahead log of frame versions 2-4)
// into a store of the paged engine, offline (sprint 382, decision D26). The
// command cmd/gograph-migrate is its only user.
//
// # Responsibility and boundaries
//
// This package owns the migration's orchestration ([Migrate]): the gate, the
// external sorts that turn the snapshot's components into the bulk builder's
// node and relationship streams, the identity map from old NodeIDs to the
// paged ids, the legacy undirected fold and its mirror-handle rebuild, the
// split of multi-typed relationships into one relationship per type, the WAL
// tail step ([ScanTail], [ReplayTail]), and the crash-safe publication. It
// does not embed the previous engine's recovery (D641): a tail only that
// recovery can replay is refused with [ErrTailNeedsOldRecovery], and the
// operator folds it into the snapshot with GoGraph v0.19.0 before migrating.
// A store of which a part is missing is refused ([ErrSourceIncomplete]), and so is, unless
// accepted, one whose log may lack its last records ([ErrTornTail]).
// It owns no record layout: snapshot
// components are decoded by store/snapshot (through internal/snapstream),
// frames and op bodies by store/recovery ([legacylog.ScanTail]); the paged
// store is written by store/bulk and graph/lpg/paged, and every replayed
// transaction is applied and made durable by the paged commit path
// (store/txn/pagedcommit). Node and relationship ids are not preserved (user
// decision of 2026-12-12): the build assigns dense ids, and every reference
// is translated. It is internal, so it adds no public API, and it retires
// with the previous engine (D16a).
//
// # The states of the publication
//
// A migration works in <dir>.migrating (staging) and keeps the old store as <dir>.v2-backup
// (backup). An empty directory in the staging store marks it: building until the end of the old
// log is in it; then complete, with a print of the original (names, sizes and times of its files),
// durable before the first rename; then published, when a rerun has found it at <dir> and makes the
// names anew. The mark goes away after the fsync that makes the name of the store durable.
//
// The name of the backup is durable before the store gets the name <dir>. So the original never
// loses the only name that it has on the disk, and a run that finds the store at <dir> need not
// touch the backup (rmp #4162).
//
//	<dir>              staging    backup     state, and what a run does
//	old store          -          -          nothing begun: migrates
//	old store          building   -          interrupted: discards the staging store, migrates
//	old store          complete   -          interrupted before the renames: does both, when the
//	                                         print is that of <dir>
//	absent or empty    complete   old store  interrupted between them, and the name of the backup
//	                                         may not be durable: gives the original its name back
//	                                         and does both, when the print is that of the backup
//	absent or empty    published  old store  a rerun was interrupted: does the second, when the
//	                                         print is that of the backup
//	absent or empty    published  -          the same, and the backup had been deleted: the second
//	marked store       -          old store  the name may not be durable: makes it anew, when the
//	                                         print is that of the backup
//	marked store       -          -          the same, and the backup has been deleted
//	store, no mark     -          any        done: ErrAlreadyMigrated
//	old store          any but complete  any but -   ErrBackupExists: move the backup away
//	anything else                            ErrInconsistentLayout or ErrStoreInTheWay, with what to do
//
// An open refuses the old store (store.ErrLegacyFormat), a marked store wherever it is
// (store.ErrMigrationUnfinished), and an absent or empty <dir> beside one of the others
// (store.ErrDataBeside). So nothing is acknowledged before a run has reported success. The operator
// runs the migration again until it does, and follows its message when it cannot go on. A mark that
// comes back after a power failure means one more run.
//
// A run deletes only what is marked as building, or was never committed. A store without a mark can
// hold commits, whatever its name is, and a complete one is all there is of a finished migration:
// for both, and for anything it does not know, the message says to move, never to delete.
//
// An fsync that failed is not repeated and trusted: it can have dropped what it had to write (rmp
// #4050). A run that finds a mark cannot know whether the fsync behind it succeeded, so it changes
// the names once more before it syncs them.
//
// # Resource bounds
//
// The streaming path is bounded by [Config.MemoryBytes]: half for the
// migration's external sorts (at most four buffers of an eighth each, spilled
// to sorted runs on the scratch directory), half for the bulk build, then for
// the staged store's page cache. Per node and per relationship pair it holds
// one entity's facts: its labels and properties, and the pair's distinct
// overflow and cell types (schema-sized), per direction when folding, and one
// handle's two arcs. The tail step holds a window of about 8 MiB of operations
// and at most one old transaction more (window.go), plus one map entry per
// relationship the tail creates and per snapshot relationship it references,
// bounded by the tail.
// One record larger than a quarter of a sort buffer, a value of some MiB, is held beside
// the budget while it passes (extsort.go).
//
// # Concurrency
//
// The functions of this package are safe to call from any goroutine, each call
// owning its own state; a migration must be the only user of its directories
// (it holds the previous engine's WAL lock), and a replay must be the only
// writer of its paged store while it runs (it raises the store's
// commit-timestamp floor, which requires that no commit be in flight).
package migrate
