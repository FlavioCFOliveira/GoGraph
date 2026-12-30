# Engine profile of 30 December 2026

Where GoGraph does work that its results do not need, found by a profile from a clean slate (rmp #4192, sprint 388, commit `57894eb7`).
No code was changed.

**In short.** Four habits of the design cause most of the needless work, and many operations share them:

1. **What is known is not handed on.** A row carries only the id of a node, so the next operator reads the node again.
2. **What is constant is built again.** Each execution of a cached statement builds its operators from the logical plan.
3. **The unit of a write is a call or a page, not the change.** One node is written several times, and a page of 16 KB is copied for one entry.
4. **A commit waits for more than its data.** The log file grows with each commit, and the disk must record the new size.

The percentages below show that the work is real. They are upper bounds from experiments that drop safeguards, they overlap, and they are not targets.

## Method

* `gograph-bench run -prof` ([framework](../benchmark-framework.md), § 6.1) with ten workloads: 28 forms of Cypher query, 9 lookups with an index, 14 LDBC
  reads, the Go API, Cypher writes, storage (commit, checkpoint, open, recovery), indexes, Bolt, 1 to 8 workers, and bulk load. CPU, allocation, mutex and block profiles.
* The profiles come from Linux x86-64 (i5-10310U, 4 cores, 8 threads), data in memory. **CPU profiles from macOS were thrown away**: they put 77 % of the samples
  into `madvise`, while the times of the operations did not change.
* For each cause the work was counted. Then it was taken out in an experimental build and compared with the base in turns, 5 or 6 pairs, each run in a new process.
  Exceptions are marked. Results were compared by row counts and digests. Hosts: x86-64 with 8, 6 and 4 threads, and arm64 with an NVMe disk.
* **Independence.** The four investigations opened no earlier report, script or task of this kind; their tool calls were checked for that. The author of this page had
  read the [earlier report](needless-work-2026-12-30.md) before the round. The workloads were written new, and every cause rests on counts and experiments of this round. One tool,
  which sums CPU profiles, came from the earlier round.

## Critical and shared

| Needless work | Cause | Passes through it | Evidence | Task |
|---|---|---|---|---|
| A node just read is read again | A row carries an id; the read that confirms an index entry is thrown away; a statement keeps one node | Scans row by row, index seeks, filters on two variables | 10,000 reads for 5,000 nodes in a lookup by name; 80,000 for 5,000 with two variables. Without the read that confirms the label, such a lookup takes 21 % less time | #4144 |
| The operators of a cached statement are built again | The plan cache holds the logical plan only, and operators capture the state of one execution | Every read statement, short ones most | About half of the time of a point lookup; 26 allocations, 9 without the build | #4194 (design) |
| Simple filters are interpreted | The typed filter for rows refuses the paged engine, which is the only one, since `371c502e` | Every filter that is not in a chunk | 0 typed evaluations. With it the LDBC reads give 22 % more queries a second | #4193 |
| The far node is read for its label | Labels lie in the node body | Each `-->(f:Label)`, `OPTIONAL MATCH`, several hops | Without the test 13 to 64 % less time on three forms | #4146 |
| A streamed result reads each node twice | It asks for one row at a time and leaves the chunk path | Autocommit reads over Bolt, `RunStreamed` | 10,000 reads for 5,000 rows; 6.9 ms in place of 3.4 ms (10 runs a side) | #4195 |
| One node is written several times | The Go API writes a version for each call, also when all calls are known at commit | `store/txn` commits, transactional loads | 7 log records in place of 4, 1,752 bytes in place of 1,041 | #4196 |
| A tree page is copied twice for one entry | The edit works on a private image of the whole page | New nodes and relationships, labels, indexes | 3 page edits for a new node. In place, 18 % less time for a node, 33 % for a relationship on a dense node | #4197 |
| A commit waits for the growth of the log file | Log segments grow by append | Every acknowledged write on a disk | One NVMe disk with ext4: 172 commits a second, 350 with a file written beforehand; 688 and 1,494 with 8 workers | #4198 (design) |
| Purge runs for every two or three commits | Each commit wakes it | Every write transaction | 30 to 49 % less CPU with one worker. With 4 workers on a store the time does not change beyond noise | #4200 |
| Recovery moves a page four times for each log record | Redo works on a private copy | Every open after a crash | 282,000 blocks: 2.70 s, 0.43 s in place | #4199 |

## Quick and simple

#4193 belongs here too: it is the only cause that is both widespread and small to correct. The first two of this table are the next best.

| Needless work | Passes through it | Evidence | Task |
|---|---|---|---|
| A transaction that changed nothing is logged and synced | `SET` of the same value, a label that is there, `MERGE` that changes nothing | 1 sync and 6 ms, 0.06 to 0.09 ms without (one run) | #4201 |
| A pattern asks three times whether a scanned node exists | Patterns in `WHERE` | 20 % less time without | #4203 |
| `WriteView` looks up the same key three times | Building nodes by the Go API | 9 tree descents, 5 with one call | #4202 |
| Each result sets a finalizer under a lock of the process | Every statement; felt by very short ones | `RETURN 1`: 11 % less time, 24 % with 6 workers; lookups 0 to 5 % | #4204 |
| An open decodes obsolete log, twice | Every open | 52 ms, 5 ms from the redo point | #4205 |
| `Close` runs a checkpoint with nothing to write | Programs that only read | 55 ms, 0.5 ms without | #4206 |
| A label change counts the other labels again | Label changes on nodes with relationships | 16,001 changes of counters, 4 of them with an effect | #4207 |

## Looked guilty, and is not

* **Garbage collection.** Most of what the profiles show belongs to the benchmark tool, which holds long lists of queries. An open spends 6.7 % of its samples in the engine.
* **Locks between workers.** 23 to 41 ms of waiting in 2 s with 8 writers in memory. Shared counters and the plan cache are within noise, too.
* **Reads that scale badly.** On 6 real cores lookups reach 4.6 to 4.9 times one worker; a loop without memory reaches 5.5.
* **Checks for damage.** 3 to 6 % of a read. The number of reads costs, not the check.
* **Group commit.** It groups: 4.2 commits for each sync with 8 workers.
* **Relabelling at 3.8 ms.** The workload gives 16 nodes thousands of relationships first.
* **Page misses that do not scale** on the arm64 host: plain reads of the file stop at the same rate.

## Not measured

* the corrections themselves: no experiment passed the tests of the project
* why small durable writes with an index gain only 1.5 times with 8 workers; waits for the log and for commit order explain about 18 % of the time
* an expansion that copies a whole group of relationships for one search (365,000 copies in a triangle query): counted, no experiment
* CSV export: 43 % of its samples look up the key of the target of each relationship; no experiment
* the builder of write statements, explicit transactions over Bolt, `perf` counters of the processor
* the gain of a log of fixed size on other disks and file systems

## Repeat it

The scripts are plain `.bench` files. Two traps cost time in this round. `CypherQueries` a second time in one script is ignored without an error (#4208), so put
`ResetSystem` between two of them. A tool that sums profiles must keep goroutines with labels: purge has them, and an earlier tool left it out.
