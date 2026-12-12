// Package index is the paged engine's token index and property indexes
// (sprint 382 tasks 3437 and 3438, catalogue needs N54 and N55;
// docs/storage-format-v1.md §12.5, §12.6, §13.3, §15.5, §15.6; decisions D9a,
// D10a, D21), stored as B+trees of index.bin through store/btree. It is built
// beside the current engine's in-memory indexes (graph/index/label,
// graph/index/hash, graph/index/btree), which it does not change (D16a).
//
// # Responsibility
//
// index owns:
//
//   - the token index ([TokenIndex]): LABEL_INDEX and RELTYPE_INDEX (trees 6
//     and 7), key (token<<32 | stripe 0, id>>6), value a 64-bit bitset of
//     candidate ids; label and relationship-type scans ([TokenIndex.Scan]);
//   - the property indexes ([PropIndex]): one SLOTTED BYTES user tree per
//     index, key enc(value) ‖ entity id, with enc the order-preserving
//     encoding of §12.6 ([AppendKey], [AppendEntryKey]) and the oversize
//     prefix-and-hash form of D21; one tree kind serves the hash and range
//     index kinds (D10a): equality seeks ([PropIndex.SeekEqual]) and range
//     seeks ([PropIndex.SeekRange]) under openCypher equality and ordering;
//   - the D9a recheck of every candidate against the version the reader's
//     snapshot sees (store/record.Visibility);
//   - the index writes of a transaction with their IDXBIT and IDXINS undo
//     records ([TokenIndex.Add], [PropIndex.Insert]), the rollback of those
//     records ([Indexes.UndoBit], [Indexes.UndoInsert]) and the purge of
//     stale entries ([Purger]).
//
// # Boundaries
//
// index does not own the B+tree pages or their structure modifications
// (store/btree), the record layouts and version chains (store/record,
// store/undo), the WAL (store/wal), the schema records that define indexes or
// the allocation and creation of their trees (store/record.SchemaStore and the
// schema layer, which register each index with [Indexes.Register]), the
// decision of which index entries a write needs (index maintenance, task
// 3444), the rollback walk that emits CLR records (task 3427), relationship
// LOOKUP and statistics built on the scans, BSI (task 3440), constraints
// (task 3441), or the Cypher operators (task 3455).
//
// # Candidates (D9a)
//
// Entries are unversioned candidates. A writer adds the entry of every label,
// type and indexed value its record version carries; it never removes one.
// A token bit is cleared and a property entry deleted only by purge, once no
// version any snapshot may still read justifies it, or by the rollback of the
// write that created it (an IDXBIT is logged only on a 0 → 1 flip and an
// IDXINS only for an absent entry, FINDING 4274, so a rollback never removes
// what another version needs). Every scan and seek rechecks each candidate:
// the entity must exist at the reader's snapshot, carry the index's label or
// type, and, for a property index, hold a value whose key form is the
// entry's. Purge runs in front of the record purger, so an entry keyed by an
// id is removed before that id is released and reused.
//
// # Write-before-index protocol and stripes
//
// Every change of an entry of entity id — a writer's add, purge's removal, a
// rollback — runs under the stripe of (entity kind, id>>6), a mutex taken
// while no page latch is held and kept until the change's record is logged
// (the B+tree offers no compare-and-swap write; store/record/freeids.go uses
// the same pattern). A writer first writes its record version, then calls
// Add or Insert; purge takes the stripe, walks the entity's versions from the
// head down to the purged version and removes only entries none of them
// justifies. So either purge's walk sees the writer's version, or the
// writer's add runs after the removal and re-creates the entry: no live
// version is ever left without its entries. The stripe index follows the
// token bitset (64 ids) and the per-stream id extents, so concurrent writers
// of distinct extents rarely share a stripe.
//
// # Concurrency
//
// [Indexes], [TokenIndex] and [PropIndex] are safe for concurrent use by any
// number of goroutines. Scans and seeks take no lock: the B+tree cursors read
// optimistically, and rechecks resolve versions without latching (store/record
// visibility). Writes latch one leaf (the undo tail after it, §15.1) under the
// entity's stripe. The registry of property indexes is an immutable snapshot
// behind an atomic pointer. Cursors and the [Writer] are owned by one
// goroutine; [Purger] by the purge goroutine.
//
// # WAL records
//
// An add or insert is one WRITE record (§14.5): the leaf change and the undo
// tail APPEND of its IDXBIT or IDXINS record, prepared through
// btree.ValueFiller while the leaf's exclusive latch is held (DECISION 543).
// A purge removal is one PURGE REMOVE record (txid of the purged transaction)
// per entry. A rollback's change is logged through the rollback's CLR logger.
// WAL credits are taken before any latch (3390 C8).
//
// # Security and bounds
//
// Every key and value read from a tree, an undo record or a record version is
// checked before use; a failed check is a corruption error wrapping
// store/record.ErrCorrupt (and so pagefile.ErrCorrupt). Seeks hold at most two
// key ranges; the purge walk is bounded by store/record.MaxSupersedeWalk
// versions; pooled scratch larger than 64 KiB is released after use. Values of
// any size are accepted: an encoding longer than [MaxInlineValueBytes] is
// stored in the D21 form and its candidates are confirmed on the full value.
package index
