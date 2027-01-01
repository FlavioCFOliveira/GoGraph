# Node writes without the relationships

Design for rmp #4177 (sprint 388). It changes no code. The numbers were counted on commit `9ccb306f`.

**In short.** A change of one property of a node with 150 relationships logs 5.7 KB, of which about 4.8 KB are the
relationships, twice: once as the new body (redo), once as the body before (undo). The redo half can go without any change of
format, because a log record can name ranges already. The undo half needs a change of format.

## What is written today

One version of a node holds labels, properties and up to 4 KB of relationships for each type and direction (format §8.3). A body above
the size of the slot lies in a run of a page of `props.bin`. When the new body fits the run, the write goes to the same place, and
its WRITE record holds

* one `PUT` with the whole new body,
* one `APPEND` with the undo record, whose before-image is the whole old body (§13.3), and
* the slot of the node.

When the body moves to a new run, the old run stays for older snapshots. The before-image is then 16 bytes, and the whole body
is logged once.

Bytes of log for one transaction with one change, the mean of 8, without full-page images and purge. A relationship entry has 16 bytes in this
graph; it has 24 with a weight, and the share of the relationships is then one half larger.

| Relationships | Integer property | String, other length | One relationship more |
|---:|---:|---:|---:|
| 0 | 752 | 675 | 3,995 |
| 10 | 1,113 | 1,110 | 2,214 |
| 150 | 5,664 | 5,624 | 6,142 |
| 1,000 | 704 | 683 | 1,544 |

At 1,000 the relationships lie in a tree of their own (`dense.bin`), and the node is small again. The first relationship of a node also moves
the body out of the slot.

## Options

| | Change | Format | Integer property at 0 / 10 / 150 / 1,000 |
|---|---|---|---:|
| A | none | none | 752 / 1,113 / 5,664 / 704 |
| B | the `PUT` of a rewrite in place holds only the words that changed | **none** | 692 / 876 / 3,149 / 671 (prototype) |
| C | B, and the before-image holds only the ranges that changed | undo record, log | about 700 / 750 / 750 / 700 (counted: B without the entries in the image) |
| D | relationships apart from a lower size on | threshold in the type token | about 700 from the new size on (the row of 1,000) |
| E | labels and properties in a run of their own | node slot, before-image, checker | about 760 / 760 / 760 / 710 (counted: the row of 0, and one more run reference in slot and image) |

### B: log the changed words

`PUT` has an offset and a length, and a record may hold several. `DynStore.applyRewrite` (`store/record/dynstore.go`) knows the old words: they are in the frame,
under the exclusive latch. It stores and logs each stretch of words that differ.

* **Recovery.** Redo applies a block only when the page LSN is below that of the record, so the page is in the state that the record met.
  `APPEND`, `UNITS_SET` and the slot operations of the trees rely on the same. After a checkpoint the first record of a page is a full image (§15.2), so a
  torn page is repaired before a range is applied to it.
* **Rollback.** The undo record keeps the whole old body. The restore goes through the same function and logs its changed words in the CLR, by the same argument.
* **Undo, visibility, purge, `storecheck`, partial reads:** they see the same pages as today, byte for byte.
* **Existing stores and older builds:** the records use operations that every build since the format knows. A log written by either build opens with the other.
* **Size.** A `PUT` has 5 bytes before its data and only equal words of 8 bytes separate two of them, so the operations are never larger than today.
* **Equal bytes.** A rewrite that changes no word logs a block without operations; the record codec accepts one (`store/wal/record_v5.go`).
* **Limit.** It helps when bytes keep their place. A string of another length moves everything behind it: 5,642 bytes at 150, no gain. A relationship more: 4,309
  instead of 6,142 at 150.
* **Cost.** One comparison of each word of the body that is stored anyway.

### C: ranges in the before-image

* A reader of an older version, the rollback and the purge of a version need the whole old body. They would build it from the version above and the ranges, step by step
  along the chain. Each of them reads one record today.
* Rollback may restore a node whose newer version lies in another run. The ranges are relative to a body that has to be there still.
* Purge cuts back-links in the middle of a chain (§13.3, D542). An image that depends on the version above must not lose it: a new rule for the riskiest part of
  the engine.
* An older build reads such an image as damage. It needs a new minor version, and a migration or two forms side by side.

### D: a lower limit for relationships inside the node

* Small to do: the limit exists for each type. It is stored with the type, and `store/record/tokens.go` refuses another value than the fixed one, so an older build does not open the store.
* Every traversal of a node with more than the new limit goes through a B+tree instead of one copied run. Traversal is what the engine is for; the limit of 4 KB was measured
  for it (§8.6). The gain of the writes is paid by the reads.
* Nodes written before keep their entries inside until something writes them.

### E: labels and properties in a run of their own

* Property writes would never touch relationships, and a relationship more would never touch properties: neither in redo nor in undo. Property reads would not copy relationships, which the
  tasks #4172 to #4174 get at without a change of format.
* The slot needs a second reference and a second length. Before-images need both, or say which half stayed.
* Two runs for each node mean one more page read for a reader that wants both, and up to 63 bytes more of slack for each node with relationships.
* Recovery and rollback stay as they are in kind: one record holds the slot and the runs it changes. Purge has to free two runs for each version, and the checker to prove the owner of each.
* Every store has to be migrated, or both layouts live on for good.

## Recommendation

1. **Do B.** It removes half of the needless bytes for values that keep their length, it is one function, and nothing outside it changes. The patch is about 25 lines in
   `store/record`, with a test that counts log bytes and compares a recovered page with the one in memory.
2. **Do not do C or D.** C makes every older version depend on the newer ones, for bytes only. D slows traversal.
3. **Keep E for the next change of the format of nodes,** if there is one for other reasons. It is the only option that removes the cause. By itself it does not
   justify a migration of every store.

**Decision (2026-12-30): the format of nodes stays as it is.** B is done; C, D and E are not. E would save about three quarters of
the log of a property write at 150 relationships (3,149 to an estimated 760 bytes), and cost a few bytes more at 0 and 1,000. For that it adds
a second run to undo, purge, recovery and the checker, one more page read for readers that want both parts, and a conversion of the
stores that exist. What it saves in time was not measured. Look at it again if a real workload changes many nodes with tens to
hundreds of relationships, or if the format of nodes has to change for another reason.

Not looked at: how much faster B makes a write on a real disk, and stores whose nodes hold mostly long strings.
