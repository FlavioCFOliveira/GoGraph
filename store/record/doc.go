// Package record owns the record-level byte layouts of the paged storage
// engine (docs/storage-format-v1.md §7–§10), the stores built on them — node,
// relationship, dense adjacency, property, token, schema, statistics and
// user-key stores — and the record side of visibility, claims, rollback and
// purge.
//
// # Responsibility
//
// The package implements, exactly as the storage format fixes them:
//
//   - the property value encoding VE1 (§10.4): [AppendValue], [DecodeValue],
//     one on-disk kind tag per [value.PropertyKind] ([Kind]);
//   - the property block (§8.4) shared by node and relationship records:
//     [EncodeProps] writes it, spilling every value whose VE1 encoding exceeds
//     [BigValueBytes] to an overflow chain; [PropIter], [FindProp] and
//     [DecodeProps] read it, the first two without allocating;
//   - overflow chains in props.bin (§10.3): [ChainStore] writes a chain once,
//     copy-on-write, through the page allocator and the page logger, reads it
//     back with every page validated, and walks its pages for purge and
//     rollback;
//   - the PagePtr form of every page reference (§1.6, [PagePtr]) and the
//     16-byte chain reference ([ChainRef]);
//   - the record header shared by every versioned record (§7.1, [Header]);
//   - the node record (§8.1–§8.3): slot and body codecs ([DecodeNodeSlot],
//     [AppendNodeBody], [ParseNodeBody]), the node before-image of an UPDATE
//     undo record ([AppendNodeImage], [DecodeNodeImage]), and [NodeStore],
//     which reads a node as an optimistic copy and writes one node version as
//     one WAL WRITE record with its undo record;
//   - the inline adjacency groups of a node body (§8.5, §8.6): [AdjBlock] and
//     [AdjGroup] views, lookups, and the copy-on-write mutators
//     [InsertAdjEntry], [RemoveAdjEntry], [RemoveAdjGroup], [SetAdjWeight];
//   - the dynamic runs of props.bin (§10.1, §10.2) that hold bodies larger
//     than their slot: [DynStore] reads runs, places new runs (one home page
//     per undo stream, OPEN pages adopted from the space map, fresh pages
//     allocated inside the WRITE record), and applies run and space-class
//     changes ([DynStore.FreeRun], [DynStore.SetSpaceClass]);
//   - the relationship record (§9): [RelStore] reads and writes the slots of
//     rels.bin, and [RelWriter] applies the changes that span a relationship
//     and the adjacency entries of its endpoints ([RelWriter.Create],
//     [RelWriter.Delete], [RelWriter.SetWeight]);
//   - the dense adjacency of high-degree nodes (§12.10): [DenseStore];
//   - the stores of index.bin that hold no graph element: the token store
//     ([TokenStore], §12.2: labels, relationship types and property keys as
//     tokens, created by redo-only records that are never undone), the schema
//     store ([SchemaStore], §12.3: versioned index and constraint
//     definitions, undone with their DDL transaction), the planner statistics
//     by generation swap ([StatsStore], §12.8), the user-key mapping
//     ([UserKeyStore], [UserKeys], §12.4) and the durable high-water of
//     synthetic node keys ([SynthKeyCounter]);
//   - the free-id trees and the log of the dense id allocators ([FreeIDs],
//     [IDLog], §12.9) and the id epochs ([NextEpoch], §7.5);
//   - record visibility at a snapshot ([Visibility], §7.2) and one
//     transaction's write claims ([Claims]);
//   - the record side of rollback and purge: [RollbackRouter] (an
//     undo.Restorer that routes each undo record to the store owning its
//     target), [SlotPurger], [DensePurger] and [SchemaPurger] (undo.RecordPurger
//     implementations) and [PageReclaimer] (deferred freeing of B+tree pages).
//
// # Boundaries
//
// The package does not own the common page header, the checksum, page I/O,
// the page cache, latching, the WAL record format, the space map or the page
// allocator (store/pagefile, store/pagecache, store/wal); it uses them through
// their exported APIs. It does not own undo records or the order of rollback
// and purge: store/undo writes and walks them and calls back into the
// restorer and purgers above, and the CHAINALLOC undo entry of a chain page is
// appended by the caller's [ChainUndo]. It does not decide when a chain is
// freed: purge does, using [ChainStore.WalkChain] to enumerate the pages. It
// does not own the B+tree (store/btree) or the token, property and schema
// indexes built on it (store/index). It does not decide whether a
// transaction may write a record — [Claims] applies the transaction's
// mvcc.Claimant, which belongs to graph/mvcc — nor allocate commit
// timestamps or choose the purge horizon (graph/mvcc, store/undo).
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
// In a store of format 1.1 such a chain is packed (§10.5, task 3524): the
// bytes that do not fill a whole chain page — all of them for a value under
// one page — go to a head run of owner kind [OwnerChain] in a dynamic page
// shared with other records, and the [ChainRef] names that run
// ([ChainRef.Packed]). A record version references at most [MaxPackedChains]
// packed chains, so purge frees their head runs with the record's body runs
// in one PURGE REMOVE record.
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
