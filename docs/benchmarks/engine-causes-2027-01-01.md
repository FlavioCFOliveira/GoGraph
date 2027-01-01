# Causes of the engine audit: result of the sprint

What sprint 388 changed in total. Old: `b04d9901`, the commit before the sprint. New: `14420b96`. The third part of the sprint corrected
the causes of the audit rmp #4214 (#4212, #4215 to #4257). The first two parts are in
[`needless-work-2026-12-30.md`](needless-work-2026-12-30.md) and [`engine-corrections-2026-12-31.md`](engine-corrections-2026-12-31.md).

**In short.** The 14 LDBC reads take 0.29 of their time, 93 Portal BASE questions 0.59, and the writes of the Go API in memory 0.42 or less.
One loss of time is proved: a statement whose plan is not in the cache takes 12 % longer.

## Method

* **Micro layer:** 130 benchmarks, one or more for each cause and its neighbours, 6 rounds. **Framework:** `gograph-bench`, LDBC reads, Portal
  BASE questions (synthetic data), Go API, indexes and commits, 4 rounds. Old and new in turns, a new process each; medians, `p` of `benchstat`.
* Apple M4, macOS, data on a RAM drive, no other load. 1 and 8 workers.
* The micro benchmarks were chosen for the causes that were corrected. Their mean (0.26 of the time) says nothing about a real load.
* The old side ran with four files of the benchmark tasks of the new side, so that both did the same work.

## Framework

| Operation | 1 worker | 8 workers |
|---|---:|---:|
| 14 LDBC complex reads, each | -64 to -78 % | -64 to -79 % |
| 93 Portal BASE questions, mean; best `Q023` | 0.59; 0.28 | 0.60; 0.27 |
| Create a node | 15.4 to 4.1 us | 8.07 to 2.00 us |
| Create a relationship | 15.8 to 5.8 us | 7.75 to 2.18 us |
| Set a property | 5.39 to 1.78 us | 3.47 to 0.76 us |
| Add and remove a label | 6,799 to 2.3 us | 154 to 1.1 us |
| Read a property | 837 to 671 ns | 247 to 190 ns |
| Read of a snapshot | 704 to 544 ns | 145 to 106 ns |
| Commit of 8 operations, `fsync` on the RAM drive | 120 to 101 us | 38.5 to 25.0 us |
| Checkpoint | -12 % | -5 % |
| Write with indexes | 9.99 to 4.83 us | 4.55 to 3.13 us |
| Index seek, equality | -25 % | -28 % |
| Index seek, range of nodes | -40 % | -44 % |

## Micro layer, a selection

| Operation | Old | New | Task |
|---|---:|---:|---|
| `IN` with 2 string keys | 4,282 us | 5.0 us | #4215 |
| Index seek inside an `AND` | 4,350 us | 6.6 us | #4212, #4256 |
| Join of a batch of 100 string keys | 12.3 ms | 0.10 ms | #4216 |
| Join of 20,000 integer keys | 29.3 ms | 8.6 ms | #4216 |
| Scan with a string condition | 10.6 ms | 2.7 ms | #4217 |
| Scan that lets nearly all rows pass | 6.7 ms | 4.4 ms | #4218 |
| `ORDER BY` over a scan | 30.2 ms | 11.2 ms | #4249 |
| `CREATE` with a new literal | 30.0 us | 4.0 us | #4248 |
| Change of a label at 20,000 relationships | 8,981 us | 2.2 us | #4247 |
| Label scan, small page cache | 71.9 ms | 29.0 ms | #4227 |
| Expansion, small page cache | 30.9 ms | 14.8 ms | #4228 |
| Open after 20,000 transactions | 675 ms | 68 ms | #4229 |
| Export to GraphML | 63.3 ms | 42.7 ms | #4234 |
| Parse of a statement | 38.7 us | 35.8 us | #4255 |

The same within 3 %: bulk load (+1.5 %), first plan of a statement over relationships, transaction of 5,000 operations.

## What is slower or larger

Of 626 values of the micro layer, 589 are better and 18 worse (a change above 3 % with `p` <= 0.05).

| Seen | Cause | State |
|---|---|---|
| **Statement without a cached plan, 29.1 to 32.7 us** (CPU +31 %) | About 5 % is work of the planner, which asks the index for more counts (24 pages for 19). The rest is the garbage collector: 54 MB are live in place of 41 | **Stays** (rmp #4258) |
| First `db.schema.visualization()` after a commit that changes relationships or labels: about 4 us to 13.3 ms; the next calls are fast | It reads the relationships; before, each write paid for exact counters (#4247) | Stays, by design |
| `LIMIT 1` on a label scan, memory +3.3 to +3.8 %; time -12 % | Larger operators | Stays |
| `SET` with a cached plan, memory +3.5 %; time -54 % | The same | Stays |
| More objects for an index seek in an `AND` (+14), a projection (+3), a projection of one property (+1); time -37 % or better | State of the seek and of kept nodes | Stays |
| More pages read by a first plan over relationships (1 to 53, 4 to 182); time equal | A sample of relationships replaces exact counters (#4247) | Stays, by design |

No question of Portal BASE is slower (worst 1.01, not significant). An index range over relationships and a label scan of the index are the same within the
spread. Peak memory of the processes is 3 to 16 % higher, and in no family significant.

Publication of a commit on the clock alone with 8 workers: 292 to 306 ns, not significant (`p` = 0.065).

Two figures of the tables looked like losses and are not:

* **One write on a quiet store, 8.6 to 30.6 us.** The benchmark waits for the end of purge before each write, and purge now waits for more
  work, so the processor had been idle for longer. With the same pause on both sides (0.2, 5 and 50 ms) the new code takes 58 to 65 % less time.
* **Commit with a simulated disk, +11 and +5 %.** Both sides wait 800 times for 3.0 ms on average. `time.Sleep` takes 3.26 ms in the old process and
  3.66 ms in the new one, which is the whole difference. On real disks a durable commit became 31 to 54 % faster
  ([second part](engine-corrections-2026-12-31.md)).

## Tests

* `make ci`: all stages passed. One test failed at first, because two exported types did not state their concurrency contract; it passes after
  a change of two comments, and only it, `vet`, `lint` of that package and the last stage ran again.
* The full TCK, the crash battery (`make test-crashinject`), and `-race` on all changed packages.
* An independent review of the commit path and of recovery found one defect before the commit: a page image could look like the begin of a transaction
  (#4252). It is corrected, with a test.

## Not measured

* the third part of the sprint on Linux and on a real disk
* the framework families for Cypher writes, Bolt and bulk load at the end of the sprint
* more than 8 workers
