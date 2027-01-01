# Corrections of the engine profile: result

What the corrections of the causes in [`engine-profile-2026-12-30.md`](engine-profile-2026-12-30.md) changed (sprint 388, rmp #4144, #4146, #4193 to #4211).
Old: `70f51273`. New: the end of the sprint.

**In short.** The causes of all 18 tasks are corrected, within the limits named in [What stays](#what-stays). With the same data one measured operation is slower: `PropGet` of the Go API by 2.6 %, 40 ns. A durable commit takes half of its time, a crash recovery a
fifteenth, a lookup by index about half, and the LDBC reads a quarter less.

## Method

* `gograph-bench run`, old and new in turns (ABBA), a new process each, 5 pairs; the median of the five ratios. 1 worker, then 4; 8 for durable commits.
* `wg80`: i5-10310U, 4 cores, 8 threads, data in memory unless stated. `pi516`: arm64, 4 cores. Both have an NVMe disk with ext4.
* All code was written first; one joint test round and its repetitions followed; then the measurements.

## Time for one operation, new against old

| Operation | 1 worker | more workers | Cause removed |
|---|---:|---:|---|
| Durable commit, `pi516`, disk | -52 % (5.8 to 2.9 ms) | -54 % (8) | log grows with each commit (#4209) |
| Durable commit, `wg80`, disk | -31 % (2.0 to 1.4 ms) | -48 % (8) | the same |
| `store/txn` commit, no fsync wait | -53 % | -41 % | one version for each call (#4196), page copies (#4197), purge (#4200) |
| Write that changes nothing, `pi516`, disk | 6.0 to 0.04 ms | | logged and synced (#4201) |
| Close without a write, `pi516`, disk | 52 to 0.5 ms | | needless checkpoint (#4206) |
| Open of a clean store of 20,000 nodes, `pi516`, disk | 9.7 to 4.8 ms | | obsolete log read twice (#4205) |
| Recovery of 20,000 transactions | 3.43 to 0.23 s | | page copied four times for each record (#4199) |
| Checkpoint, same number of commits | -41 % | | purge and tree pages (#4197, #4200) |
| Lookup by index, one row | -46 % | -45 % | operators built again (#4194) |
| Lookup by index, one hop | -34 % | -34 % | the same |
| `RETURN 1` | -54 % | | the same, finalizer (#4204) |
| Lookup by name without an index, with hops or paths | -36 to -39 % | | interpreted filter (#4193), node read again (#4144) |
| Filter on both ends of a relationship | -40 % | | the same |
| `NOT` pattern in `WHERE` | -15 % | | existence reads (#4203) |
| LDBC short and complex reads | -22 % | -27 % | several |
| Bolt: rows of a scan | -32 % | -35 % | row by row (#4195) |
| Bolt: large result | -33 % | -32 % | the same |
| Bolt: `RETURN 1`, read in a transaction, connection | -9, -13, -11 % | -5, -11, -14 % | #4194, #4204 |
| Cypher `CREATE` | -15 % | -10 % | page copies, purge |
| Cypher `SET`, `DELETE`, explicit transaction | -23 to -26 % | -27 to -28 % | filter, node read again |
| Go API: node, relationship | -29, -22 % | -25, -24 % | keys (#4202), page copies, purge |
| Go API: change of a label | -18 % | -19 % | recount (#4207) |
| Write with indexes (`pi516`) | -26 % | -44 % | page copies, purge |

Allocations of a repeated statement: `RETURN 1` 15 to 5, lookup by string 26 to 9, lookup by number 51 to 26, one hop 33 to 12.

**The same as before**, within the spread: counts, groupings, scans that ran in chunks already, shortest paths, seeks and snapshot reads of the Go API, a triangle query (-3 %), bulk
load and interchange of files.

## Slower at first, and why

| Seen | Cause | Now |
|---|---|---|
| Variable-length paths with 4 workers, +24 to +48 % in windows of 0.7 s | Two things. A weak pointer of #4204: the runtime makes whoever follows one wait until a running collection has marked everything, so all statements stood still for up to 90 ms. And the window of the tool, which holds a collection of the memory of the tool or not | The weak pointer is gone. In windows of 6 s, and without the collector, old and new are equal |
| Lookup with three hops, +8 % with 4 workers | A hash table for the verdicts of label tests (#4146) | Bits after 32 nodes; equal |
| Small statements that keep no tree, +3 % | Room for four kept nodes in each statement (#4144) | Made only when the plan needs it; equal |
| `MERGE`, +15 to +24 % | The benchmark: more nodes were created in the same time, and `MERGE` scans them | With 12,000 nodes: equal |
| Checkpoint, verification, +10 to +30 % | The same: twice the commits in the store | With 30,000 commits: -41 %, equal |

## What stays

* **#4146:** when every far node carries the label, each is still read once. Only a label in the slot of the node or a version in the index would save that read: a
  change of the format on disk.
* **#4194:** functions, `LIMIT`, `count(*)`, `IN`, and a lookup beside other conditions in one `WHERE` are still built at each execution
  ([design](../design-plan-reuse.md), step 4). The split into plan and cursor (step 5) would change the architecture.
* **#4144:** the first rows of `ORDER BY ... LIMIT` and intersections of two indexes read a node twice.
* **#4200:** one log record still ends the purge of one transaction; the order of purge asks for it.
* Damage that leaves only zeros at the end of the log is no longer reported ([storage format § 14.8](../storage-format-v1.md), U1).

## Tests

* The full TCK, all shards of `./cypher`, and the packages of `store`, `graph/lpg`, `bolt` and the batteries of `internal/testfw`; `-race` on all changed packages: no data race.
  The crash battery: 7 of 7 groups.
* Four independent reviews (storage, writes, reads, kept operators) read the code: no lost commit, no wrong row. They found defects of limits, memory and documents, and one of wrong data (#4210, keys that Go takes for
  equal and the store does not), which the old code had too, as the migration did (#4211). All are corrected.
* `TestHandover_NoneForARequest` (`bolt/server`) fails now and then beside other tests, on the old code too.
