// Package record owns the record-level byte layouts of the paged storage
// engine (docs/storage-format-v1.md §7–§10) and the property store built on
// them.
//
// # Responsibility
//
// The package implements, exactly as the storage format fixes them:
//
//   - the property value encoding VE1 (§10.4): [AppendValue], [DecodeValue],
//     one on-disk kind tag per [lpg.PropertyKind] ([Kind]);
//   - the property block (§8.4) shared by node and relationship records:
//     [EncodeProps] writes it, spilling every value whose VE1 encoding exceeds
//     [BigValueBytes] to an overflow chain; [PropIter], [FindProp] and
//     [DecodeProps] read it, the first two without allocating;
//   - overflow chains in props.bin (§10.3): [ChainStore] writes a chain once,
//     copy-on-write, through the page allocator and the page logger, reads it
//     back with every page validated, and walks its pages for purge and
//     rollback;
//   - the PagePtr form of every page reference (§1.6, [PagePtr]) and the
//     16-byte chain reference ([ChainRef]).
//
// Later tasks of sprint 382 add to this package, beside the property store:
// the node record (§8.2, §8.3), the inline adjacency group (§8.5), the
// relationship record (§9) and record visibility through the record header
// (§7). They build on the block codec and the chain store exported here.
//
// # Boundaries
//
// The package does not own the common page header, the checksum, page I/O,
// the page cache, latching, the WAL record format, the space map or the page
// allocator (store/pagefile, store/pagecache, store/wal); it uses them through
// their exported APIs. It does not own undo records: the CHAINALLOC undo entry
// of a chain page is appended by the caller's [ChainUndo]. It does not decide
// when a chain is freed — purge (task 3436) and rollback do, using
// [ChainStore.WalkChain] to enumerate the pages — and it does not own the
// property-key token store.
//
// # Large values
//
// A value whose VE1 encoding exceeds [BigValueBytes] never lives inside a
// record: the record holds a 16-byte [ChainRef] to an immutable chain. An
// update writes a new chain and leaves the old one untouched, so an undo
// before-image of a record copies the reference, never the value, and
// concurrent readers of the old version keep reading a valid chain until purge
// frees it (PostgreSQL REL_18_7 TOAST, toast_save_datum,
// src/backend/access/common/toast_internals.c:120).
//
// # Decoder rules
//
// Every decoder follows §1.4: each field is read once, every offset and length
// is checked overflow-safely before use, no length read from a page sizes an
// allocation before the bytes it describes have been read and validated, loops
// are bounded by the input length or by the file's page count, and a failed
// check returns an error satisfying errors.Is(err, pagefile.ErrCorrupt).
// Decoders work on goroutine-local copies and have no side effect.
package record
