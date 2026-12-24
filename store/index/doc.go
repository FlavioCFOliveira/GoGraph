// Package index is the paged engine's token index, property indexes,
// relationship indexes, bit-sliced-index serving and constraints (sprint 382
// tasks 3437–3441, catalogue needs N54–N58; docs/storage-format-v1.md §12.3,
// §12.5, §12.6, §13.3, §15.5, §15.6; decisions D9a, D10a, D21), stored as B+trees
// of index.bin through store/btree.
//
// # Responsibility
//
// index owns:
//
//   - the token index ([TokenIndex]): LABEL_INDEX and RELTYPE_INDEX (trees 6
//     and 7), key (token<<32 | stripe 0, id>>6), value a 64-bit bitset of
//     candidate ids; label and relationship-type scans ([TokenIndex.Scan]);
//     the relationship-type tree is also the relationship LOOKUP index
//     ([Indexes.RelTypes], [RelCursor.Lookup]);
//   - the property indexes ([PropIndex]): one SLOTTED BYTES user tree per
//     index, key enc(value) ‖ entity id, with enc the order-preserving
//     encoding of §12.6 ([AppendKey], [AppendEntryKey]) and the oversize
//     prefix-and-hash form of D21; one tree kind serves the hash and range
//     index kinds (D10a): equality seeks ([PropIndex.SeekEqual]) and range
//     seeks ([PropIndex.SeekRange]) under openCypher equality and ordering;
//     the same type serves relationship property indexes (entity [EntityRel],
//     read through [RelCursor]) and an index still being built, which writers
//     maintain and readers skip ([Indexes.RegisterPopulating],
//     [Indexes.MarkOnline], [PropIndex.UsableAt]);
//   - the serving of BSI indexes by range scans of an ordered property index
//     (no bit plane is stored): [PropIndex.CountRange], [PropIndex.HasNonInt]
//     and the exact integer aggregation [PropIndex.IntAggregate] with its
//     overflow-safe [IntSums];
//   - the constraint catalogue and its enforcement ([Constraints]): UNIQUE
//     inserts ([Constraints.InsertUnique]), NOT NULL and property-type checks
//     ([Constraints.CheckSet], [Constraints.CheckEntity]) and the typed
//     violation ([ConstraintError]), plus the folded equality key the bulk
//     builder sorts on ([AppendFoldedKey]);
//   - the D9a recheck of every candidate against the version the reader's
//     snapshot sees (store/record.Visibility);
//   - the index writes of a transaction with their IDXBIT and IDXINS undo
//     records ([TokenIndex.Add], [PropIndex.Insert]), the rollback of those
//     records ([Indexes.UndoBit], [Indexes.UndoInsert]) and the purge of
//     stale entries ([Purger]), including the re-check of a rolled-back
//     transaction's no-flip records.
//
// # Boundaries
//
// index does not own the B+tree pages or their structure modifications
// (store/btree), the record layouts and version chains (store/record,
// store/undo), the WAL (store/wal), the schema records that define indexes and
// constraints (store/record.SchemaStore), the creation, population and drop of
// their trees, or the schema layer that registers each index with
// [Indexes.Register] and each constraint with [Constraints.Add], the decision
// of which index entries a write needs (index maintenance in graph/lpg/paged),
// the rollback walk that emits CLR records (store/undo), the validation of
// data that exists when a constraint is created, the planner statistics
// (store/record.StatsStore, graph/index/stats), or the Cypher operators (cypher).
//
// # Candidates (D9a)
//
// Entries are unversioned candidates. A writer adds the entry of every label,
// type and indexed value its record version carries; it never removes one.
// A token bit is cleared and a property entry deleted only by purge, once no
// version any snapshot may still read justifies it, or by the rollback of the
// write that created it (FINDING 4274: a rollback removes only a bit flipped
// 0 → 1 or an entry that was absent, never what another version needs). A
// write over a bit or entry already present logs a no-flip IDXBIT or IDXINS
// record instead, which its rollback ignores and purge of the rolled-back
// transaction re-checks, so an entry kept for an uncommitted version that
// then rolled back is not left for ever (rmp #3739). Every scan and seek
// rechecks each candidate:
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
// version is ever left without its entries. Purge does not read a version again
// that an earlier walk read: it keeps which entries the committed versions hold,
// and reads the ones written since and those of a writer in flight. history.go
// states the condition for a removal and proves it. The stripe index follows the
// token bitset (64 ids) and the per-stream id extents, so concurrent writers
// of distinct extents rarely share a stripe.
//
// # Concurrency
//
// [Indexes], [TokenIndex], [PropIndex] and [Constraints] are safe for concurrent
// use by any number of goroutines. Scans and seeks take no lock: the B+tree cursors read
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
// btree.ValueFiller while the leaf's exclusive latch is held (DECISION 543);
// over a bit or entry already present, the WRITE record holds only the undo
// tail APPEND of the no-flip record.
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
