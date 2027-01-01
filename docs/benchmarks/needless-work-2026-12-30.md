# Needless work in GoGraph

Where the engine does work that its result does not need (rmp #4170, sprint 388). Commit `b04d9901`, 30 December 2026.

**In short.** The engine fetches a whole node to answer one small question, checks it again, and forgets it. In 96
questions and 14 LDBC reads, 88 % of 28.0 million whole-node reads touched a node that the same statement had read
already. A write to an in-memory graph keeps a recovery log that nothing can ever read. A change of one property writes
the relationships of the node again.

The figures show that the work is real. They are not targets, and they do not add up: several causes overlap.

## Method

* **One round of profiles** with `gograph-bench run -prof` ([benchmark framework](../benchmark-framework.md)): CPU,
  allocation, lock and block profiles for each operation. 96 questions and 4 writes of the
  [Portal BASE catalogue](portalbase-questions.md), a mix of 8 readers, 14 LDBC reads, the Go API, Cypher writes, indexes,
  commits, Bolt round trips and a transactional load. Apple M4, macOS, data on a RAM drive.
* **Data.** The real Portal BASE files could not be fetched (HTTP 503). The synthetic generator made a graph of 1.5 million
  nodes and relationships.
* **Proof on Linux.** For each cause the work was counted, or taken out in an experimental build and timed against the
  same binary without the change, in turns. Hosts: x86-64 with 4, 6 and 8 threads, and two arm64 boards. The answers were
  equal in every compared run. The experiments drop safeguards and give an upper bound only.
* **"Time saved"** is the total over the questions, without Q076 and Q079, which ran apart, unless stated.

## Shared and critical

| Needless work | Cause | Passes through it | Evidence | Task |
|---|---|---|---|---|
| The same node is read again for each property, label and operator | A row carries a bare id, and each property read starts afresh (`cypher/paged_seam.go:284`) | Filters, projections, aggregates, sorts, expansions; 72 of 96 questions | 28.0 M reads for 3.4 M nodes; 48 % of property reads want the node read just before. A cursor that keeps its last node saves 8.1 % | #4171 |
| Every reader copies and parses the whole record | One entry point for all readers (`Visibility.Node`, `ParseNodeBody`) | Every node read | Relationships are 72 % of the bytes that a property read parses. Without their parse and the copy 13.5 %, LDBC 18.6 % | #4172, #4174 |
| Unchanged bytes are validated at each read | Nothing remembers that a page version was found right | Every record read | Without the order check of relationships 9.2 % | #4175 |
| An in-memory graph logs for a recovery that cannot happen | `lpg.New` is the durable engine without fsync | Every write in memory | 810 B and 4 records for one property. No write at commit: +22 % writes with one worker, +39 % with four; no log at all was not tried | #4176 |
| A write of one property writes the relationships of the node again | One record version holds everything | Every write on a connected node | 8,175 B of log at 150 relationships, 810 B at none | #4177 (design) |
| A relabel reads the labels of each neighbour twice | Counters for each pair of label and type, checked at commit | `SET n:L`, `REMOVE n:L` | 23 us without relationships, 16.9 ms at 10,000 | #4178 |
| The operators of a cached plan are built at each execution | The cache holds the logical plan only | Every short statement | 31 to 36 % of five short lookups | #3381 |
| Work of the Bolt session around a statement | Not yet attributed | Every request | `RETURN 1`: 77,000 instructions, of which the engine needs 24,000 | #4179 (study) |

## Quick and simple

| Needless work | Passes through it | Evidence | Task |
|---|---|---|---|
| A property read checks every relationship of the node | Every property read | 8.4 %, LDBC 13.6 % | #4172 |
| A record body is copied twice | Every read of a body outside its slot | about 3 % with a plain memory copy | #4173 |
| The engine tests that a node exists that a scan has just produced | Every node variable of every row | 10.7 M tests for 1.6 M nodes; 2.3 % | #4180 |
| Independent writers wait for the same few locks | Every write | +11 % writes with 4 workers | #4181 |
| The purge copies a page of 16 KB for a small record | Every committed write | 13 % less CPU for property writes | #4182 |
| Values that a search passes over are decoded | Every property read | 11.7 entries for each search; 4.0 % | #4185 |
| A relationship body takes four copies | Relationships with long properties | read in the code | #4183 |
| Each operator checks for cancellation on each row | Every row of every query | 36 M checks in 23 s; 1.4 % | #4184 |
| Each tree comparison works out the page layout again | Every seek | 3 to 8 % of a point lookup | #4186 |
| A key is allocated for rows of known groups | Aggregations | 1.9 M; no gain in time proved | #4187 |

With the property search, partial reads save 21.4 % over the questions and 22.7 % over the LDBC reads. On another set, 18
questions on x86-64 and 8 on arm64, reading in place without checks, visibility walk and counters saved 25.2 % and 20.5 %.
In-memory writes without the write at commit, the page copies of the purge and the shared locks went from 95,552 to 194,290
property changes a second with 4 workers.

## Looked guilty, and is not

* **System calls of the log and of Bolt, page reads of the load, and memory advice** lead the profiles on macOS. On Linux the
  write of the log takes 1.8 of 14 us, page faults 6 % of the load at most, memory advice nothing that matters.
* **A large cache of nodes** as a general cure: 1,024 nodes made LDBC 5 % and Q079 13 % slower.
* **The size of the page cache:** the default holds the whole store of the test.
* **The interpreter of expressions:** about 7 % of the samples without the property reads.
* **Garbage collection:** 1.4 % of the CPU of the mix.
* **Locks between readers:** none seen. Reads scale 3.5 to 4 times on 4 cores.
* **Count deltas in the log:** 2 %.

## What came of it

The causes were corrected in two passes: rmp #4171 to #4187 and #3381 (commits `41ee0321` to `1d671960`), then what they had left,
#4188 to #4191 (`fefb0cb5`, `e086fd56`). The old side is `b04d9901`, for both columns. Both sides did the same work, checked by counts
and digests. They ran in turns, each in a new process, 3 to 5 pairs, on Linux; a factor is the median of new divided by old, and the
figure of a group the geometric mean of its factors. The second build lacks two late corrections of `e086fd56`, in how a `RESET` behind a `LOGOFF` is
counted and in the gauge of connection slots.

| Work | After the first pass | After both |
|---|---:|---:|
| 96 Portal BASE questions, one worker: arm64, x86-64 | 0.75, 0.74 | 0.76, 0.75 |
| ... the best of them | 0.43, 0.39 | 0.43, 0.40 |
| Six short lookups, 1,500 times each (arm64) | 0.66 to 0.88 | 0.67 to 0.88 |
| 14 LDBC reads, 1 and 4 workers (arm64) | 0.75, 0.76 | 0.71, 0.71 |
| Bolt round trips, 1 and 4 connections (x86-64) | 0.74, 0.80 | 0.75, 0.78 |
| Go API, in memory, one writer: node, relationship, property, label (arm64) | 0.92, 0.94, 0.85, 0.65 | 0.78, 0.78, 0.70, 0.62 |
| ... four writers | 0.61, 0.62, 0.48, 0.65 | 0.50, 0.49, 0.32, 0.63 |
| Cypher writes on a store, 1 and 4 writers (arm64) | 0.85 to 0.99 | 0.71 (`MERGE`) to 1.01 |
| Constraints and indexes over 1.5 M elements: arm64, x86-64 | 0.89, 0.91 | 0.89, not run |
| Bulk build: arm64, x86-64 | 0.99, 0.99 | 1.00 to 1.01, 0.99 |
| Transactional load (arm64) | 0.98 | not run |
| Open after a transactional load (arm64) | no difference: 15 to 33 ms, 16 to 34 ms | not run |

The second pass made in-memory writes, LDBC reads and `MERGE` faster. It brought nothing that can be told from noise to the questions, the
short lookups and the time of a Bolt round trip, though the server uses less CPU and fewer thread switches for a request.
Q093 (PageRank, about 1 ms a run) is 1.17 on arm64 and 0.91 on x86-64. The code of the algorithm and of its matrix (`search`,
`graph/csr`) did not change in the sprint. The cause was not looked for.

The needless work that is gone, counted by tests: one read of a node for the expressions of a row; no existence read for a
scanned node; no relationship parsed for a property; 48 KB in place of 3.34 MB copied by the purge of 200 transactions; no write of the
log at the commits of an in-memory graph; one read of each neighbour at a relabel in place of two; 3,149 bytes of log in place of
5,664 for a number changed on a node with 150 relationships; no log record for an in-memory graph, where 11 MB were built for 20,000; one
read of a node that is filtered and returned; no change of goroutine for a short Bolt request, and no copy of its reply.

**What is left:**

* the operators of a cached plan are still built at each execution, because they hold its state (rmp #3381, #4191)
* the undo record still holds the whole node; the cure changes the format, and it was decided not to do it: the gain does
  not pay for the complexity ([design](../design-node-write-log.md), rmp #4177)
* a Bolt session still hands messages over during the login, inside a transaction, and behind a statement that runs longer than 1 to 2 ms, so
  that a `RESET` or the end of the client is seen (rmp #4189)

## Corrected since

The first version said that a Bolt request spends 58 us in the server's code and 3.8 us in the engine. Both times are right,
but they do not compare: the engine ran in a loop with warm caches. With a pause of 100 us before each statement, as between
requests, it takes 97 us. By instructions the session costs about twice the statement, not fifteen times (rmp #4179).

## Not measured

* a store that waits for a real disk at each commit, and a store much larger than the cache on a real disk
* the real Portal BASE data
* scaling above 6 cores on Linux
* the removal of the log as a whole, and any gain for #4177 and #4178

## What the tasks must keep

Correct working comes before any gain: same answers, atomicity, snapshot isolation, durability, detection of damage, no race
or leak, no change of the exported API or of the format on disk. Each task repeats these points and names its proof.
