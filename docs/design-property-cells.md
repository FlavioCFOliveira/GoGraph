# Design: find the properties of a read node without needless work

Status: implemented (`cypher/node_keys.go`, `cypher/node_reads.go`, `cypher/typed_constants.go`,
`store/record/propblock.go:findProp`). Tasks #4249, #4218 and #4235, sprint 388. Symbols are cited as
`file:symbol`, because lines move.

## 1. The needless work

A row carries a node as its id. A build keeps the nodes that it read last, with their labels and
property blocks (`cypher/node_reads.go:nodeReads`). For **each property** that an expression read of
such a node, the engine:

1. took the kept nodes and found the node by its id;
2. asked the source of the statement for its snapshot, and compared it;
3. found the token of the name among the names of the build;
4. searched the property block from its first entry.

A scan that decided a filter (`cypher/typed_constants.go:scanTest`) searched the block for each
comparison, and the filter above it then decided every row that came through once more.

| Work for one row that passes, `k` properties read above | Before | Now |
|---|---:|---:|
| Questions for the snapshot, node of a scan or a seek | `k` | 0; one for each execution of a kept tree, and one after each write of the statement |
| The same, far node of an expansion | `k` | 0, but for one in 256 nodes read by a reader, which then learns that it was revoked |
| Questions for a token, for each execution | one for each name | 0 for names that have a token |
| Questions for a token of a name that is no key, for each row | one for each read | 0; one for each snapshot |
| Searches of the block | from its start | from where the last one stopped, for a property that lies there or behind |
| Evaluations of a filter that the scan has decided | 2 | 1 |
| Taking the kept nodes, finding the node by id | `k` | `k` |

## 2. Decision

* **Tokens stay with the plan.** The names have fixed positions for the plan
  (`cypher/node_uses.go:nodeUses.keys`), at most 16. A comparison with a constant and a column filler
  get the position when they are built (`nodeReads.bindKey`) and check it with one comparison of the
  name. Other expressions read through `expr.NodeResolver`, which passes a name; they find the
  position among the names. The table (`cypher/node_keys.go:keyTable`) stays with the cached plan. A
  token never changes.
* **A search goes on where the last one stopped.** The cursor on a block remembers that place
  (`internal/readseam/propplace.go:PropPlace`, 8 bytes): the offset of an entry and its token. A
  search for that token or a later one begins there, and any other one at the start of the block.
  Properties that are read in the order of their tokens read the block once together. The scan test
  and the chunks of a columnar scan (`cypher/exec/kept_props.go`) use the same search.
* **The snapshot is known.** The snapshot of a reader never changes. That of a statement that writes
  changes only when it has written, which its source counts (`pagedStmtSource.writes`). The source of
  a kept tree counts its executions (`treeSource.uses`). For any other source, and before each read of
  the store, the source is asked as before.
* **The filter believes the scan** (`scanTest.decided`) about a row when the comparisons of the test
  are its whole predicate, every one was TRUE, and the statement has not written since the first row
  of the scan. It believes it once, for the row that the scan has just emitted. The filter stays in
  the plan, and `PROFILE` counts its rows as before.
* **What is long is filled in place.** An entry of a block, and a version of a node, are written field
  by field. Returned by value they were copied in wide words right after that, and the processor waits
  in such a copy until each field has left the store buffer. The time depended on where the memory
  lay, so equal processes differed by up to 30 %. The functions now fill the memory of their caller.
* **An `IN` over nine constants or more** looks the stored integer or string up in a set
  (`cypher/typed_constants.go:constSet`), also when the list is a parameter. It compared each row with
  each constant before. The three truth values stay those of the comparisons one after the other.
* **Relationships** are compared with constants on the stored bytes too (`cypher/typed_rels.go`),
  without a value and without a map.

### Options rejected

| Option | Why not |
|---|---|
| The offsets of 16 properties beside each kept node (the first form of #4249) | 104 bytes to empty, fill and hand on for each node, and each property was parsed twice. A row of an expansion paid about 40 ns more, and no measured operation gained |
| Cells in the row: more columns, or a value that wraps the node | Each operator that copies, joins, sorts, groups or pads rows must carry them, strings would be copied for each row that waits, and a write would have to find the cells of its node in every row that waits |
| Values beside the kept node | A string would be copied before anybody wants it |
| One full pass when the node is read | A node with many properties, of which an early one is read, would cost more than the search did |
| Taking the filter out of the plan | The scan leaves rows undecided, and `PROFILE` would show another plan |

## 3. Which expressions take part

* **All that read a property of a node by its name** through the reads of the build: typed filters by
  rows, boxed expressions over a lazy node (`n.k`, `n['k']`), partial nodes
  (`cypher/paged_seam.go:partialNode`), and the fillers of a columnar projection or aggregation.
* The names come from the filters, projections, groupings, sorts and lists of the plan. A name that
  only an updating clause, or a build that knows no plan, reads takes a position at its first read.
* **Not:** a property beyond the 16th name, a build that keeps no nodes, and a reader that finds the
  kept nodes in use by another goroutine. These ask the token store for each read.

## 4. Why no answer is stale or wrong

1. **A place belongs to one block.** The cursor forgets it whenever it is positioned, and the scan test
   and the chunk begin each node at the start.
2. **A search from the place answers as one from the start.** What lies before the place was passed
   over and checked by an earlier search of the same block, and holds smaller tokens only. Damage is
   reported by each search that meets it.
3. **A kept node is accepted first**, for the id of the row and the snapshot of the statement
   (`pagedRead.onNode`).

| Case | Why it cannot go wrong |
|---|---|
| Value of another row | The row holds an id, and rule 3 compares it. Two rows with one id at one snapshot have the same properties |
| Value of an earlier execution | A new build has new node reads. A kept tree gives its nodes back when it is closed, and its source counts one execution more, so the snapshot is asked for again |
| Value from before a write of the statement | Every write calls `pagedStmtSource.wrote`. The count has moved, the source gives a new command id, and the kept node of the old one does not answer. The filter does not believe the scan any more, and decides at the new snapshot |
| A key that the statement itself creates | That a name has no token counts for one snapshot. The write moves the snapshot, and the token store is asked again. A key of another transaction stands on no node that the snapshot sees |
| A revoked reader | What is kept was read before, or that read failed. Each row is checked before it leaves the statement (`cypher/stmt_life.go:check`) |
| A relationship that the statement deleted, a null, a value of a projection | The typed comparison leaves the row to the boxed evaluation |

## 5. What importers see

Nothing. The functions between `store/record`, `store/kernel`, `cypher/exec` and `cypher` go through
`internal/readseam` and `internal/nodeseam`.

## 6. Tests

* `store/record/propplace_4249_test.go`: searches from a place, in any order of the keys, against
  `FindProp`, with damaged blocks.
* `cypher/node_keys_4249_test.go`: counts for a scan, a seek, an expansion, a sort and an
  aggregation; statements that write; random plans with and without kept nodes; keys that a
  statement creates; more properties than positions; kept trees over changing data.
* `cypher/typed_constants_4218_test.go`: when the filter believes the scan.
* `cypher/typed_rels_4235_test.go`: random filters over relationships, typed and boxed.
