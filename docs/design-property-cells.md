# Design: find the properties of a read node once

Status: implemented (`cypher/node_cells.go`, `cypher/node_reads.go`, `store/record/propcells.go`), not
measured yet. Task #4249, sprint 388. Section 1 describes the code at commit `35dca9aa`. Symbols are
cited as `file:symbol`, because lines move.

## 1. The needless work

A row carries a node as its id. A build keeps the nodes that it read last, with their labels and
property blocks (`cypher/node_reads.go:nodeReads`). For **each property** that an expression reads of
such a node, the engine:

1. takes the kept nodes and finds the node by its id;
2. asks the source of the statement for its snapshot, and compares it;
3. finds the token of the name among the names of the build;
4. searches the property block from its first entry.

A scan that decides a filter (`cypher/typed_constants.go:scanTest`) searches the block once more for
each comparison, before the node is kept.

| Work for one row that passes, `k` properties read above | Before | Now |
|---|---:|---:|
| Questions for the snapshot, node of a scan or a seek | `k` | 0; one for each execution of a kept tree, and one after each write of the statement |
| The same, far node of an expansion | `k` | 1, for the read of the node |
| Passes over the block, from its start | `k`, and one for each comparison in the scan | 1 |
| Questions for a token, for each execution | one for each name | 0 for names that have a token |
| Questions for a token of a name that is no key, for each row | one for each read | 0; one for each snapshot |
| Taking the kept nodes, finding the node by id | `k` | `k` |

## 2. Decision

**The cells belong to the kept node and not to the row.** The kept node has, for each property that
the plan reads, the offset of its entry in the block (`internal/readseam/propcells.go:PropCells`).

* **One pass.** The pass over the block stops at the last property that was asked for and goes on
  from there for the next one. The reads of one node together read its block once, and a single read
  costs no more than the search did.
* **Positions.** The names have fixed positions for the plan (`cypher/node_uses.go:nodeUses.keys`).
  A comparison with a constant and a column filler get the position when they are built
  (`nodeReads.bindCell`) and check it with one comparison of the name. Other expressions read
  through `expr.NodeResolver`, which passes a name; they find the position among at most 16 names.
* **Tokens.** They are resolved together and stay with the cached plan
  (`cypher/node_cells.go:cellTable`). A token never changes.
* **The scan goes first.** The test in the scan uses the same table. The cells that it found go with
  the version to the kept node (`nodeseam.Version.Cells`): offsets are right for the copy too.
* **The snapshot is known.** The snapshot of a reader never changes. That of a statement that writes
  changes only when it has written, which its source counts (`pagedStmtSource.writes`). The source of
  a kept tree counts its executions (`treeSource.uses`). For any other source, and before each read of
  the store, the source is asked as before.

### Options rejected

| Option | Why not |
|---|---|
| Cells in the row: more columns, or a value that wraps the node | Each operator that copies, joins, sorts, groups or pads rows must carry them, and `cypher/exec` can be imported: a row would mean something else there. Strings would be copied for each row that waits in a sort or a join, and the memory account would have to count them. A write would have to find the cells of its node in every row that waits. The needless steps of section 1 go without it |
| Values in the cells | A string would be copied before anybody wants it. An offset costs 4 bytes and is right for each copy of the block |
| One full pass when the node is read | A node with many properties, of which an early one is read, would cost more than the search did |
| Binding the position into the boxed evaluator | A new method between `cypher/expr` and the engine, to save the comparison of a few names |

What stays is the first and the last line of the work: the kept nodes are taken with one atomic
exchange, and the node is found by its id among at most four, for each property.

## 3. Which expressions take part

* **All that read a property of a node by its name** through the reads of the build: typed filters by
  rows, boxed expressions over a lazy node (`n.k`, `n['k']`), partial nodes
  (`cypher/paged_seam.go:partialNode`), and the fillers of a columnar projection or aggregation.
* The names come from the filters, projections, groupings, sorts and lists of the plan. A name that
  only an updating clause, or a build that knows no plan, reads takes a position at its first read.
* **Not:** a property beyond the 16th name, a build that keeps no nodes, and a reader that finds the
  kept nodes in use by another goroutine. These search the block as before. Relationships have no
  cells. `properties(n)` and a whole node iterate over the block. A columnar chain over a bare scan
  has its own copy of the properties in the chunk (`cypher/exec/kept_props.go`); it only no longer
  asks for the snapshot of a reader.

## 4. Why no cell is stale or wrong

Three rules hold everywhere:

1. **A cell is asked only after the kept node was accepted** for the id of the row and the snapshot of
   the statement (`pagedRead.onNode`).
2. **Every change of the block empties the cells.** `keptNode.drop` comes before each read into the
   cursor and before each version that is taken over. A release clears the whole place.
3. **Offsets count for one list of tokens.** The cells hold the identity of the list; another table
   begins another pass.

| Case | Why it cannot go wrong |
|---|---|
| Value of another row | The row holds an id, and rule 1 compares it. Two rows with one id at one snapshot have the same properties |
| Value of an earlier execution | A new build has new node reads. A kept tree gives its nodes back when it is closed, and its source counts one execution more, so the snapshot is asked for again |
| Value from before a write of the statement | Every write calls `pagedStmtSource.wrote`. The count has moved, the source gives a new command id, and the kept node of the old one does not answer |
| A write to another node | The same: all kept nodes are read again. No list of written nodes is needed |
| A key that the statement itself creates | That a name has no token counts for one snapshot. The write moves the snapshot, and the token store is asked again. A key of another transaction stands on no node that the snapshot sees |
| A damaged block | The pass reports what the search reported, for the same property. It does not go on behind the damage |
| A revoked reader | What is kept was read before, or that read failed. Each row is checked before it leaves the statement (`cypher/stmt_life.go:check`) |

By operator. None of them knows of cells, because a row has none:

| Operator | What it carries | What happens above it |
|---|---|---|
| Filter, projection, `WITH`, `LIMIT`, `SKIP` | the row that is under way | its node is still kept |
| Expansion, `UNWIND`, inner side of an apply | the outer row again | the outer node is kept while its rows follow each other |
| `OPTIONAL MATCH` without a match | null | null is no id, and no node is asked for |
| Sort, top | rows that wait, with their computed keys | keys are computed on arrival. A property read after the sort finds another node kept, and reads the node of the row |
| Aggregation, `DISTINCT` | values, ids | arguments are computed on arrival; a node of a group is read again |
| Joins | rows of one side that wait | the node of a waiting row is read again when an expression asks |
| Updating clauses | the row that is under way | reads after the write ask for the new snapshot |

A node that is read again gets new cells from its own block.

## 5. Memory

The cells are 104 bytes for each kept node, of which a build has four at most, inside the objects
that were there. They hold no value, so the memory account has nothing to count for them. The table
of a plan has at most 16 names and tokens. It lives as long as the cached plan. An execution adds no
name that is no property key, so a statement that computes names cannot fill the table with them.

## 6. What importers see

Nothing. `cypher/exec` has no new name, and rows and chunks are as before. The functions between
`store/record`, `store/kernel` and `cypher` go through `internal/readseam`.

## 7. Tests

* `store/record/propcells_4249_test.go`: the pass, in any order of questions, against `FindProp`,
  with damaged blocks.
* `cypher/node_cells_4249_test.go`: counts for a scan, a seek, an expansion, a sort and an
  aggregation; statements that write; random plans with and without kept nodes; keys that a
  statement creates; more properties than positions; kept trees over changing data.
