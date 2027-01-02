# Cypher Reference — GoGraph

GoGraph embeds a Cypher execution engine that is wire-compatible with
`neo4j-go-driver` v5 via the Bolt v5 protocol. The engine parses and executes
an openCypher-compatible dialect; it is not a full Neo4j replacement, but it
covers the core read/write/schema surface that most application workloads
require.

## Quick start

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func main() {
	if err := run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	// Cypher has no edge weights; see "Graph configuration" below.
	g, err := lpg.New[string, float64](lpg.Config{Weightless: true}, codec.String(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = g.Close() }() // stops the engine and deletes its files
	eng := cypher.NewEngine(g)

	res, err := eng.RunInTx(ctx,
		"CREATE (n:Person {name: $name}) RETURN n.name AS name",
		map[string]expr.Value{"name": expr.StringValue("Alice")},
	)
	if err != nil {
		return err
	}
	defer func() { _ = res.Close() }()
	for res.Next() {
		fmt.Println(res.Record()["name"]) // Record returns a map[string]expr.Value
	}
	return res.Err() // an error that ended the rows early
}
```

It prints `"Alice"`. The graph of `lpg.New` is gone when it is closed. For a
graph on disk, open a store and build the engine with
`cypher.NewEngineWithOpened`
([persistence.md §3](persistence.md#3-opening-a-store)).

Write queries must use `RunInTx`; read queries may use `Run` directly.

A single `Engine` is safe for concurrent use by any number of readers and writers.
Every statement reads one snapshot and never sees part of another transaction.
Writers do not wait for one another: a write to an item that a concurrent
transaction has written is refused at that statement with a serialization error,
and the caller runs its transaction again
([persistence.md §5.3](persistence.md#53-conflicts-and-waits)). The returned
`Result` is not safe for concurrent use.

To classify a query as read or write without running it (for example, to route
writers to `RunInTx`), call `cypher.QueryHasWritingClause(query)`; this is the
same textual heuristic `RunAny`/`RunInTxAny` use to dispatch.

### Graph configuration

Every graph is a directed multigraph, which is openCypher's data model, so no
`lpg.Config` field is needed for openCypher semantics: every relationship has
one stored direction, and two `CREATE` statements between the same ordered pair
yield two relationships. Undirected patterns are resolved by the engine:

- `MATCH (a)-[r]-(b)` matches each relationship in either direction.
- `CREATE` refuses an undirected relationship at compile time.
- `MERGE (a)-[r:T]-(b)` matches a relationship in either direction and, when none
  exists, creates one from `a` to `b`.

`Weightless: true`, with a nil weight codec, is an optimisation. Cypher has no
edge-weight concept: the engine records the zero weight for every relationship,
so a stored weight carries no information. `lpg.New` refuses `Weightless` with a
weight codec, and a nil codec without it (`lpg.ErrInvalidConfig`). For a store on
disk, a nil `store.Options.WeightCodec` at creation has the same effect; it is
fixed for the life of the store.

Do not set it on a graph you also intend to query with a weight-consuming
`search/` algorithm (Dijkstra, A\*, Bellman-Ford, and the rest), which would then
see every edge as weight 0.

---

## Reading data

### MATCH

Finds nodes (and, with an expand pattern, relationships) that satisfy a pattern.

```cypher
MATCH (n) RETURN n

MATCH (n:Person) RETURN n

MATCH (n:Person {name: 'Alice'}) RETURN n

MATCH (a)-[:KNOWS]->(b) RETURN a, b

MATCH (a)-[r:KNOWS]->(b) RETURN r
```

`MATCH` without a relationship pattern performs a node scan. With a
relationship pattern it drives a `PagedExpand` operator from a bound start node.

**Bound destinations use a seek, shown as `ExpandInto`.** When a hop's destination
variable is *already* bound — a pattern that closes a cycle, a triangle, or detects
a mutual relationship — the operator does not enumerate the source's neighbours and
discard the ones that miss. The relationships of a node are ordered by type and then
by neighbour, so it seeks the bound destination and walks only the matching
relationships: `O(log d + r)` for multiplicity `r`, instead of `Θ(d)`.

```cypher
MATCH (a:Person)-[:KNOWS]->(b:Person)-[:KNOWS]->(a) RETURN a, b
```

`EXPLAIN` renders such a hop as `PagedExpand [ExpandInto seek]`, distinguishing it from
an ordinary `PagedExpand`. The name is what openCypher implementations conventionally
call this access path; it appears as the operator's *detail* rather than its name
because a rendered physical name is the concrete operator type and must stay
incapable of disagreeing with the operator that ran.

**Cyclic patterns can fuse two hops into one `ExpandIntersect` (opt-in).** A
directed cycle's last two hops — the open middle expand and the closing seek —
together compute `N_out(b) ∩ N_in(a)`, but by materialising the left operand in full
first. `exec.ExpandIntersect` computes the same set directly with a sorted-set
intersection over the destination-ordered runs, so a candidate that does not close the
cycle is never built into a row. `EXPLAIN` renders it as
`ExpandIntersect [mid=<type> close=<type>]`.

```cypher
// Fuses: the closing hop sits directly on the open middle hop.
MATCH (a)-[:KNOWS]->(b)-[:KNOWS]->(c)-[:KNOWS]->(a) RETURN count(*)
```

It is **opt-in** via `EngineOptions.EnableCyclicIntersect`, which has *positive*
polarity — unlike every `Disable*` option — so the zero value leaves it off. Two
limitations are worth knowing before enabling it:

- **A node-label predicate prevents the fusion.** Labels interpose a `Selection`
  between the two hops, so `(a:Person)-[:KNOWS]->(b:Person)-…` correctly declines and
  runs today's plan. Where the relationship type already constrains the endpoints,
  dropping the labels is often semantically equivalent and lets the operator engage.
- **Only the last hop of a cycle fuses.** A square or a longer cycle gains the same
  single intersection as a triangle, not one per hop, because every simple cycle has
  exactly one vertex with two already-bound neighbours.

Undirected legs, variable-length legs and patterns under `PROFILE` all decline. The
operator is result- and order-identical when it engages: it yields candidates in
ascending order and walks each leg's contiguous handle run in position order, so the
emitted sequence matches the two hops it replaces exactly. Measurements and the
default-flip recommendation are in
[`benchmarks/cyclic-join-2026-07-30.md`](benchmarks/cyclic-join-2026-07-30.md);
the design and its semantic obligations are in
[`design-wcoj-cyclic-patterns.md`](design-wcoj-cyclic-patterns.md).

The seek emits exactly the rows the enumerate-and-filter path did, **in the same
order** — the slots sharing a destination are contiguous, so the block it seeks to
is precisely the subsequence the filter would have emitted. It also preserves
per-relationship-instance identity across parallel edges: one row per relationship,
each with its own identity, never one row per neighbour. Where the bound cell cannot
be resolved to a node — a `NULL` from an `OPTIONAL MATCH`, for instance — the
operator falls back to the full range, so the result is never narrowed by a seek that
could not decide. Variable-length expands, `shortestPath` and `allShortestPaths` take
their own operators and are unaffected.

**Variable-length patterns** (`[:*1..3]`) are supported via the
`VarLengthExpand` operator:

```cypher
MATCH (a)-[:KNOWS*1..3]->(b)
RETURN a, b
```

A relationship-type disjunction matches an edge of any listed type, in any
traversal direction:

```cypher
MATCH (a)-[:KNOWS|FOLLOWS*1..3]-(b)
RETURN b
```

When the relationship variable is already bound to a list of relationships, the
pattern matches only the path that list spells, in order. The `PagedRelListWalk`
operator reads each relationship of the list once. A null, a list holding a null, and
a list holding a relationship twice match nothing.

**Shortest paths.** `shortestPath(...)` returns one minimum-hop path (an
arbitrary one when several are tied); `allShortestPaths(...)` returns every
minimum-hop path. Both wrap a single relationship pattern between two node
patterns and bind the result to a path variable. The endpoints are normally
already bound by a preceding clause:

```cypher
MATCH (a:Person {id: 1}), (b:Person {id: 2})
MATCH p = shortestPath((a)-[:KNOWS*]-(b))
RETURN length(p), [r IN relationships(p) | type(r)]

MATCH (a:Person {id: 1}), (b:Person {id: 2})
MATCH p = allShortestPaths((a)-[*]-(b))
RETURN p
```

A condition of the `MATCH` that reads the path or its list of relationships, in the
`WHERE` or in the property map of the pattern, is part of the search: the result is the
shortest path that satisfies it. The `WHERE` of a later `WITH` filters the paths found.
`all(…)` and `none(…)` over `nodes(p)` or `relationships(p)`, with a condition that reads neither the path nor its list,
end the search at the elements they refuse. Any other condition is tested on whole paths, one after the other; when it
holds for none of the first ones on a dense graph, the statement ends with `variable-length expand safety cap exceeded`.

From a node to itself, as in `(a)-[*1..]->(a)`, the result is a shortest cycle through the node, which uses no
relationship twice, also in a pattern without a direction. With a lower bound of 0 it is the path
without a relationship, unless a condition refuses that one.

The variable of the relationships must be new: `shortestPath` does not match a list that is bound already.

Both stand wherever a `MATCH` does, in `CALL { … }`, `EXISTS { … }`, `COUNT { … }`, `COLLECT { … }` and
`UNION` too, and in the pattern of `EXISTS { p = shortestPath(…) }` and `COUNT { … }`. `CREATE`, `MERGE`, a pattern
comprehension and an expression do not take them. The two words are not reserved.

The hop count is the only metric (unweighted). The lower hop bound must be
`0` or `1`. When no path exists, `MATCH` produces no row and `OPTIONAL MATCH`
produces one row with the path variable set to `null`. Over a multigraph,
each relationship in the returned path reports its own type and properties
(parallel edges of different types are not collapsed).

A relationship is bound at most once in one `MATCH`: every relationship pattern of the
clause, in all its comma-separated paths and including variable-length ones, binds a
different relationship. Separate `MATCH` clauses are independent. The relationships of a
`shortestPath()` or `allShortestPaths()` pattern do not take part.

### WHERE

Filters rows produced by the preceding clause.

```cypher
MATCH (n:Person)
WHERE n.age > 30 AND n.active = true
RETURN n
```

Supported predicates:

| Operator | Example |
|---|---|
| `=` | `n.name = 'Alice'` |
| `<>` | `n.status <> 'inactive'` |
| `<`, `>`, `<=`, `>=` | `n.age >= 18` |
| `IS NULL` | `n.email IS NULL` |
| `IS NOT NULL` | `n.email IS NOT NULL` |
| `IN` | `n.status IN ['new', 'open']` |
| `STARTS WITH`, `ENDS WITH`, `CONTAINS` | `n.name STARTS WITH 'Al'` |
| `=~` (anchored regex match) | `n.name =~ '[A-Z][a-z]+'` |
| `AND`, `OR`, `XOR`, `NOT` | `n.a = 1 AND NOT n.b IS NULL` |
| A label predicate | `n:Person` |
| `EXISTS { MATCH … }` | `WHERE EXISTS { MATCH (n)-[:KNOWS]->(m) }` |
| `exists(…)` | `exists(n.email)`, `exists((n)-[:KNOWS]->())` |
| `COUNT { … }` | `WHERE COUNT { (n)-[:KNOWS]->() } > 2` |
| `COLLECT { … }` | `WHERE size(COLLECT { MATCH (n)-[:KNOWS]->(m) RETURN m }) > 2` |

From the loosest to the tightest, the operators are `OR`; `XOR`; `AND`; `NOT`; the comparisons `=`, `<>`, `<`, `>`,
`<=`, `>=`; the predicates `IS NULL`, `IS NOT NULL`, `IN`, `STARTS WITH`, `ENDS WITH`, `CONTAINS`, `=~`; `+`, `-`,
`||`; `*`, `/`, `%`; `^`; the sign `-`, `+`; and `.name`, `[…]`, `:Label`: `a + b IS NULL` is `(a + b) IS NULL`.

A predicate is true, false or null, and null keeps no row. Any other value, as in `WHERE n.name` over a string,
raises `InvalidArgumentType`: in a `WHERE`, wherever it stands, in `any(x IN list WHERE …)` and its kin, and after
the `WHEN` of a `CASE` without a subject. Neo4j takes a list for true when it is not empty.

An operator over a value of a type it is not defined for raises `InvalidArgumentType`, and an invalid
pattern of `=~` is an error. A null operand gives null, and so do `=~`, `CONTAINS`, `STARTS WITH` and
`ENDS WITH` with a left operand that is no string. An error does not hide a result that another operand
decides: `error OR true` is true, and `error AND false` is false.

**A condition is evaluated only for the nodes that the plan reads.** An index that serves one condition of an `AND`
gives fewer nodes than a label scan, and the other conditions never see the rest. With an index on `k`,
`n.k > 5 AND 1/n.v > 2` does not fail for a node that has no `k` and a `v` of 0; without the index it does, because
`null AND error` is an error. The rows are the same in both plans when no error occurs. openCypher 9 permits this
(*MATCH*: conditions "can be evaluated before pattern matching, during pattern matching, or after finding matches"),
and Neo4j does the same. To exclude such a node on every plan, state a condition that is false for it:
`n.v <> 0 AND 1/n.v > 2`.

A slice `list[from..to]` needs a list and Integer bounds. `'abc'[0..1]` and `[1, 2][0.5..2]` raise
`InvalidArgumentType`, before the statement runs when the text shows the type. A null list and a null bound give null.

The engine pushes predicates through the plan tree; a filter on a labelled
property that has an index is converted automatically into an index access path
— `NodeByIndexSeek` for an equality, `NodeByIndexSeekSet` for a key set, and
`NodeByIndexRangeScan` for a range or a `STARTS WITH` prefix. There is no
operator named `IndexScan`; use `Engine.Explain` to see which of the three a
query gets.

#### The exists() function

`exists()` is the openCypher 9 predicate function. It returns `true` or `false`,
never `null`, and is usable wherever an expression is. It takes one of two
arguments; the engine compiles each to the equivalent form, with the same plan:

| Argument | Equivalent | True when |
|---|---|---|
| A property of a variable that holds a node, a relationship or a map | `n.email IS NOT NULL` | the property exists; a map entry that is `null` does not count |
| A relationship pattern | `EXISTS { (n)-[:KNOWS]->() }` | at least one match exists |

A pattern in `exists()` introduces no variable: every name in it must be bound
already. Any other argument, `DISTINCT`, or another number of arguments is
refused at compile time.

#### Subquery expression bodies

`EXISTS { … }` and `COUNT { … }` accept three body forms:

| Body | Example |
|---|---|
| A bare pattern | `EXISTS { (n)-[:KNOWS]->(m) }` |
| Reading clauses without a `RETURN` | `EXISTS { MATCH (n)-[:KNOWS]->(m) }` |
| A full query with a `RETURN` | `EXISTS { MATCH (n)-[:KNOWS]->(m) RETURN m }` |

The `RETURN` is optional because the openCypher grammar makes the trailing
result statement optional. A body may chain several reading clauses
(`MATCH`, `UNWIND`, `CALL`), and an inner `WHERE` is applied in every form:

```cypher
MATCH (n:Person)
WHERE EXISTS { MATCH (n)-[:KNOWS]->(m) WHERE m.age > 30 }
RETURN n.name
```

That includes the **bare-pattern** body, where the `WHERE` follows the pattern
directly, and it applies to `COUNT { … }` on the same terms as `EXISTS { … }`:

```cypher
MATCH (n:Person)
RETURN n.name, COUNT { (n)-[:KNOWS]->(m) WHERE m.age > 30 } AS olderFriends
```

`EXISTS { … }` and `COUNT { … }` are read-only: an updating clause anywhere in
the body, including inside a nested `CALL { … }`, is rejected at compile time
with `InvalidClauseComposition`.

#### COLLECT { … }

`COLLECT { … }` evaluates to a list: one element per row its body returns, in
the body's row order.

```cypher
MATCH (p:Person)
RETURN p.name, COLLECT { MATCH (p)-[:KNOWS]->(f) RETURN f.name ORDER BY f.name } AS friends
```

- The body must end with a `RETURN` of exactly one column; `RETURN *` is
  refused. It may use `WITH`, `WHERE`, `ORDER BY`, `UNION` and `UNION ALL`, and
  nested subqueries.
- Outer variables are visible in the body without an import; the body's own
  variables are not visible outside it.
- `null` elements are kept, unlike the `collect()` aggregate. A body that
  returns no row gives `[]`.
- An updating clause anywhere in the body, including inside a nested
  `CALL { … }`, is rejected at compile time with `InvalidClauseComposition`.
- The list is bounded by `EngineOptions.MaxCollectItems`, as `collect()` is.

### RETURN

Projects columns from the current row set.

```cypher
MATCH (n:Person)
RETURN n, n.name AS name, n.age
```

Aliases rename output columns. `RETURN *` returns all bound variables.

### WITH

Pipes the result of one query segment into the next, optionally with
aggregation or filtering.

```cypher
MATCH (n:Person)
WITH n.name AS name, count(n) AS total
WHERE total > 1
RETURN name, total
```

`WITH` is the only way to introduce aggregation in a multi-step query (see
[Aggregation](#aggregation)).

### ORDER BY / LIMIT / SKIP

```cypher
MATCH (n:Person)
RETURN n.name
ORDER BY n.name ASC
SKIP  10
LIMIT 5
```

`ORDER BY` accepts multiple expressions. `ASC` is the default; `DESC` reverses
the order. `NULL` values sort last in ascending order and first in descending
order.

A key is evaluated for every row that reaches the clause, also with `LIMIT 0`, and an error in it ends
the statement. A key that is null without an error, such as a missing property, sorts as `NULL`.

`LIMIT` is fused with `ORDER BY` into a `Top` operator (O(M log N) heap)
when both appear on the same projection, which avoids materialising all M rows.

`SKIP` discards the first N rows from the child operator's output.

`SKIP` and `LIMIT` are evaluated once, so their expression reads no variable of the row, wherever it stands: `LIMIT n.v`
and `LIMIT CASE WHEN n.v IS NULL THEN 1 ELSE 2 END` are refused with `SyntaxError.InvalidArgumentType`. The same holds
for the percentile of `percentileCont()` and `percentileDisc()`, which is refused with `ArgumentError.NumberOutOfRange`.

### DISTINCT

Eliminates duplicate rows from the result.

```cypher
MATCH (n:Person)
RETURN DISTINCT n.name
```

`DISTINCT` may appear on `RETURN` or `WITH`.

A node or relationship is never equal or equivalent to a number, its own `id()` included, so
`DISTINCT` and grouping keep `n` and `id(n)` apart.

### OPTIONAL MATCH

Performs a left outer join: rows without a matching relationship pattern are
emitted with `NULL` in the unbound variables.

```cypher
MATCH    (n:Person)
OPTIONAL MATCH (n)-[:LIVES_IN]->(c:City)
RETURN   n.name, c.name
```

`OPTIONAL MATCH` supports both single-hop and multi-hop relationship patterns:
the optional segment is planned as an `OptionalApply` operator that drives the
inner pattern per outer row and NULL-extends the unbound variables when no match
is found.

### CALL { … } subqueries

`CALL { … }` runs its body once for every incoming row.

```cypher
MATCH (p:Person)
CALL {
  WITH p
  MATCH (p)-[:KNOWS]->(f)
  RETURN count(f) AS friends
}
RETURN p.name, friends
```

- **Importing.** The body sees an outer variable only when its first clause is
  an importing `WITH` that names it: `WITH a, b`, bare variables only. An
  importing `WITH` takes no `DISTINCT`, `ORDER BY`, `WHERE`, `SKIP` or `LIMIT`;
  filter in a second `WITH`. A body without an importing `WITH` sees no outer
  variable, and may bind an outer variable's name afresh.
- **Returning subquery.** A body ending in `RETURN` appends its columns to the
  incoming row, one output row per body row. An incoming row for which the body
  returns no row is dropped. An aggregation in the body runs per incoming row.
  Every returned expression must be aliased, and a returned name must not
  already exist in the outer scope.
- **Unit subquery.** A body without `RETURN` runs for its writes, and every
  incoming row passes through unchanged.
- **UNION.** The body may be a `UNION` or `UNION ALL` of returning branches;
  each branch imports for itself.
- **Writes.** A body may write. The writes belong to the statement's own
  transaction, so they commit or roll back with it, and each run of the body
  sees the writes of the runs before it. `Engine.Run` refuses a statement whose
  body writes; use `RunInTx`.
- `CALL { … }` is a reading clause: like `MATCH`, it cannot directly follow an
  updating clause without a `WITH`.
- **Concluding a statement.** A statement may end with a unit subquery; it then
  returns no row and no column. A subquery that returns columns must be
  followed by `RETURN`, as in Neo4j.

```cypher
UNWIND [1, 2, 3] AS i
CALL {
  WITH i
  CREATE (:Tag {n: i})
}
```


#### CALL { … } IN TRANSACTIONS

`CALL { … } IN TRANSACTIONS [OF n ROWS]` runs the body over batches of `n`
incoming rows and commits each batch in a transaction of its own.

```cypher
UNWIND range(1, 10) AS i
CALL {
  WITH i
  CREATE (:Item {n: i})
} IN TRANSACTIONS OF 4 ROWS
RETURN count(*) AS items
```

- **Batches.** `n` is a positive integer literal or a parameter (`OF $n ROWS`);
  `ROW` is accepted for `ROWS`. Without `OF`, a batch holds 1000 rows.
- **Each batch commits on its own.** Batch `k` is durable and visible to other
  readers as soon as it commits, before batch `k + 1` starts, and every batch
  sees the batches before it.
- **The statement is not atomic.** A failure in batch `k` rolls batch `k` back
  and stops the statement; batches `1` to `k - 1` stay committed. The error is
  a `*cypher.InTransactionsError` whose `Batch` and `CommittedBatches` fields
  say which batch failed and how many committed; `errors.Is` reaches the cause.
  Over Bolt the failure is reported as
  `Neo.DatabaseError.Statement.ExecutionFailed`, never as a transient error, so
  a driver does not retry a statement whose earlier batches are committed.
- **Schema changes.** A `DROP INDEX` or `DROP CONSTRAINT` of another client can
  take effect between two batches; it does not wait for the statement. Each
  batch runs and commits under the schema of its own time.
- **Autocommit only.** The statement runs through `RunInTx`, `RunAny`, the
  `Session` forms of both, or a Bolt autocommit `RUN`. `Run` and every
  statement of an explicit transaction (`BeginTx`, `BeginReadTx`, Bolt
  `BEGIN`) refuse it with `cypher.ErrInTransactionsNotAutocommit` (over Bolt:
  `Neo.ClientError.Transaction.ForbiddenDueToTransactionType`), and nothing is
  executed.
- **Placement.** At most one per statement, as a clause of the statement
  itself: not inside another `CALL { … }`, a subquery expression or a `UNION`.
  The statement may write only inside the body. It may end with the `CALL`
  when the body has no `RETURN`; it then returns no row, and the batches' rows
  are not kept.
- **What each part reads.** The clauses before the `CALL` read one snapshot,
  taken when the statement starts; a value they pass into the body is the
  value at that instant. A node, a relationship or a path is no such copy, also
  inside a list or a map: each batch reads it again, once for the batch, so a
  large list costs that read in every batch. The body reads, in each batch, the
  graph as of that batch, which includes the earlier batches. The clauses after the `CALL` read
  the graph after the last batch, so a node the body created or a property it
  set is visible there. The rows the batches return are kept until the
  statement ends and count against `MaxResultRows` and `MaxResultBytes`.
- **Not supported.** Neo4j's `CONCURRENT`, `ON ERROR` and `REPORT STATUS`
  options, and `EXPLAIN` or `PROFILE` of the statement.

### Aggregation

The engine supports all standard Cypher aggregate functions inside `RETURN`
and `WITH`:

| Function | Description |
|---|---|
| `count(expr)` | Number of non-null values; `count(*)` counts all rows |
| `sum(expr)` | Sum of numbers or of durations; 0 without a value |
| `avg(expr)` | Average of numbers or of durations; null without a value |
| `min(expr)` | Minimum value |
| `max(expr)` | Maximum value |
| `collect(expr)` | List of all non-null values |
| `stDev(expr)` | Sample standard deviation (N−1 denominator); 0.0 for one value, null without a value |
| `stDevP(expr)` | Population standard deviation (N denominator); 0.0 for one value, null without a value |
| `percentileCont(expr, p)` | Continuous (interpolated) percentile, `p` in `[0, 1]` |
| `percentileDisc(expr, p)` | Discrete percentile — an actual value from the input |

Those ten names are the whole set: `cypher/ir/aggregation.go` recognises
`count`, `sum`, `avg`, `min`, `max`, `collect`, `stDev`, `stDevP`,
`percentileCont` and `percentileDisc`, case-insensitively, and any other
function is planned as a scalar.

`DISTINCT` in a call is accepted only for these aggregates. In the call of any other function,
functions of the host included, the statement is refused at compile time with
`SyntaxError.InvalidAggregation`: `Invalid use of DISTINCT with function 'size'`.

Each aggregate takes the arguments of the table, no fewer and no more: `max(x, 0)`, `count()` and
`percentileDisc(x, 0.5, 9)` are refused at compile time with `SyntaxError.InvalidNumberOfArguments`.
For the largest of two values write `CASE WHEN x > 0 THEN x ELSE 0 END`.

Every aggregate skips null. `sum()` and `avg()` accept numbers or durations, not both
in one group; `stDev()`, `stDevP()`, `percentileCont()` and `percentileDisc()` accept
numbers. Any other value ends the statement with `InvalidArgumentType`. `count()`,
`min()`, `max()` and `collect()` accept values of every type.

The result of `sum()` over numbers depends on the values and not on the order of the rows:

- only Integers: the exact Integer total. A total outside Int64 ends the statement with
  `ArithmeticOverflow`; a total that fits is returned, however large the sum is on the way.
  Neo4j returns a Float in both cases.
- at least one Float: a Float, and never an overflow. For `sum(DISTINCT x)` a Float counts also
  when it equals an Integer, as `1.0` and `1`. The last bits of a sum of Floats can depend on the
  order of the rows, because floating-point addition is not associative.

A sum of durations fails only when the total is [out of range](#temporal-values), not when a sum on the way is.

```cypher
MATCH (n:Person)
RETURN n.city AS city, count(n) AS residents
ORDER BY residents DESC
LIMIT 10
```

The `EagerAggregation` operator is a pipeline breaker: it consumes all upstream
rows before emitting any output. The number of distinct groups is bounded by
`DefaultMaxGroups` (1 000 000). Exceeding this limit returns
`ErrAggMemoryExceeded`.

---

### Function results

- `ceil()`, `floor()` and `round()` return a Float, also for an Integer argument. Use
  `toInteger(ceil(x))` where an Integer is required, as in `LIMIT`.
- `sign()` returns the Integer -1, 0 or 1 for Integers and Floats; `sign(NaN)` is 0.
- `left()`, `right()` and `substring()` return null for a null string. A null or negative length or
  start is an error, as openCypher 9 requires; Neo4j returns null for a null one.
- `trim()`, `lTrim()` and `rTrim()` remove Unicode whitespace.
- `keys()` returns the keys in ascending byte order.
- `percentileDisc()` returns the chosen element unchanged: an Integer stays an exact Integer.
- `duration.between(a, b)` counts the whole months from `a`, then the days from the shifted date, in
  both directions. `duration.between`, `inMonths`, `inDays` and `inSeconds` return null for a null
  argument and raise a type error for any other non-temporal one.
- `duration.between` of two DateTimes counts months and days on the calendar of the first value's
  zone; the remainder is elapsed time. `a + duration.between(a, b)` is `b`.
- Adding or subtracting months keeps the day of the month, or takes the last day of a shorter month:
  `date('2018-01-31') + duration('P1M')` is `2018-02-28`.
- `percentileDisc()` and `percentileCont()` rank NaN above every number, as `ORDER BY`, `min()` and
  `max()` do.
- `ORDER BY` places maps with fewer entries first, then orders by the smallest key that differs.
  Maps equal up to Integer or Float representation share one position.
- `all`, `any`, `none` and `single` are written `any(x IN list WHERE predicate)`. As a function of a
  list, `any([x IN list | x > 5])`, they are refused with `SyntaxError.UnknownFunction`, unless the host
  has a function of that name.
- `reduce(s = 0, x IN list | s + x)` has no `WHERE`: filter the list,
  `reduce(s = 0, x IN [x IN list WHERE x > 1] | s + x)`.
- `nodes()` and `relationships()` take a path; a list, as any other value, is a type error.
- `toString()` of a Float writes all its digits, without an exponent, and ends a whole number with `.0`, whatever its
  size: `toString(1e21)` is `1000000000000000000000.0`. Neo4j writes `1.0E21`.

### Functions of the host

A program can give the engine functions of its own: an `expr.FunctionRegistry` in
`EngineOptions.Registry`, or as an argument of `NewEngineWithRegistry`. The engine evaluates such a function once for
each row, where the query writes it. A registry that implements `expr.PureFunctionRegistry` names
the functions that have no effect and give the same value for the same arguments; the planner may
move those, or evaluate them twice.

A host function should have no side effects. When a page of the store cannot be read, a function can
still be called with a stand-in for the value that was not read, before the statement is refused with
the error of the read. The result of that call is never given out or stored, but what the function did
elsewhere is not undone. Neither is it undone when a transaction rolls back.

A host function must not write through the engine that calls it. The write is a transaction of its own. When it
is called by a writing statement and a schema change waits for that statement to end, the inner write waits
behind the schema change, and the statement waits for the function: nothing goes on until a context ends.

## Writing data

Write queries must be executed through `Engine.RunInTx` (or via an explicit
Bolt transaction when using the server). Writes inside `Run` return an error.

**Clause-at-a-time evaluation.** A statement is evaluated clause by clause: a
reading clause sees the graph as the earlier updating clauses left it after all
of their rows, and an updating clause never changes what an earlier reading
clause matched. Over six nodes, `UNWIND range(1, 3) AS x MATCH () CREATE ()`
therefore produces 18 rows and creates 18 nodes. Where a read and a write of one
statement could otherwise observe each other, the planner inserts an `Eager`
operator that materialises the rows between them; it appears in
`Engine.Explain` and `Engine.ExplainLogical`. `Eager` is bounded by the row and
byte caps of the other pipeline breakers (`exec.ErrEagerMemoryExceeded`).

A `WITH`, `RETURN` or `UNWIND` reads the properties and labels of the entities its
rows carry after every row of the preceding updating clauses: over two `:P` nodes,
`UNWIND [1, 2, 3] AS x MATCH (a:P) SET a.c = x RETURN a.c` returns 3 on every row
(rmp #3738). No `Eager` is planned when each row reads only an entity it wrote
itself, so `MATCH (n:P) SET n.x = 1 RETURN n` streams. An inserted `Eager` does not
change the error a statement fails with.

**Values that read the graph.** The same holds for the values of an updating clause. A
value that holds a pattern or a subquery (`EXISTS`, `COUNT`, `COLLECT`, a pattern
comprehension, a pattern predicate) is computed for every row before the clause writes
anything (rmp #4139). Over three `:A` nodes without a property `c`,
`MATCH (n:A) SET n.c = COUNT { (m:A) WHERE m.c IS NULL }` stores 3 on each, and
`CREATE (a:A)-[:R]->(b:A {c: COUNT { (:A) }})` in an empty graph stores 0. In a statement
where the clause can change what the value reads, the plan shows an `Unwind` that computes
the value and an `Eager` above it. This applies to:

- the property values of `CREATE`, each on its own;
- the values, the computed targets and the computed keys of `SET` and `REMOVE`, and the
  targets of `DELETE`. Such a value does not see what another item of the clause writes:
  `SET n.a = 1, n.b = COUNT { (m:A) WHERE m.a = 1 }` counts the nodes that had `a = 1` before;
- the list of a `FOREACH`.

The value is taken as a whole, so in `SET n.a = 1, n.b = n.a + COUNT { (m:A) WHERE m.a = 1 }`
both reads precede the write. A value of a `CREATE` that names an element of the same
`CREATE` cannot be: its parts that do not name one are taken before the clause, and the rest is
computed when the element that holds it is created.

These read what the rows and items before wrote:

- a value without a pattern or a subquery: `SET n.a = 1, n.b = n.a` stores 1 in both;
- every value of a `MERGE`, `ON CREATE SET` and `ON MATCH SET` included;
- the clauses in the body of a `FOREACH`, which run for one element after the other: the first
  clause for an element reads what all clauses left for the elements before it. Within one
  element, each clause follows the rule above;
- the body of a `CALL`, which runs for one row after the other, in the same way.

Neo4j 2025.12.1 does the same for `CREATE`, `REMOVE` and `DELETE`, `MERGE`, and `FOREACH`. Its `SET` differs: it
computes each value while it writes, so the first example stores 3, 2 and 1 there, in the
order of the rows.

### CREATE

Creates one or more nodes or relationships.

```cypher
// bare node
CREATE (n:Person)

// node with properties
CREATE (n:Person {name: 'Alice', age: 30})

// relationship between already-matched nodes
MATCH  (a:Person {name: 'Alice'}), (b:Person {name: 'Bob'})
CREATE (a)-[:KNOWS]->(b)
```

`CREATE` always produces a new element; it never reuses an existing one.

A parameter may hold the whole property map: `CREATE (n:Person $props)`, and the
same in a relationship pattern. **A `null` parameter there is an empty map**: the
element is created with its labels or its type and no property, as if each of its
properties were `null`. This is a deliberate divergence from Neo4j (rmp #2036). A
caller that must not create an empty element checks the parameter first. A
parameter that is not passed raises `ParameterMissing`, and a value that is
neither a map nor `null` a `TypeError`.
`MATCH` and `MERGE` accept no parameter as a whole property map; write
`MERGE (n:Person {id: $props.id})`.

A relationship at a node that is null, as one an `OPTIONAL MATCH` did not find is, ends the
statement with an `ArgumentError`, in `CREATE` and in `MERGE`.

### MERGE

Finds an element matching the pattern; creates it if it does not exist.

```cypher
MERGE (n:Person {email: 'alice@example.com'})
```

`MERGE` is atomic with respect to the current transaction. It is equivalent to
"find or create" and is safe to retry.

`MERGE` matches as `MATCH` does: two node patterns may bind the same node, so an existing
self-loop matches. A list of numbers on an indexed key is matched by a label scan, because no
index seek answers it.

`ON CREATE SET` runs for a row for which the pattern was created, `ON MATCH SET` for each match. Their
items are those of [`SET`](#set), with every target, value, error and counter it has: `ON MATCH SET
n[$key] = 1, l[0].seen = true, n += {a: 1}, n:Known`. They may write any variable in scope, the ones of
earlier clauses too, and read the path the `MERGE` names. All matches of a row are written before the
row goes on, and the next row finds what they wrote.

### SET

Sets node properties or adds a label.

```cypher
// set a property
MATCH (n:Person {name: 'Alice'})
SET   n.age = 31

// add a label
MATCH (n {name: 'Alice'})
SET   n:Employee
```

A node has at most 65,535 labels. A `CREATE` or `SET` that would give it more fails with
`lpg.ErrTooManyLabels`, whose text names the limit, and changes nothing.

The target of a property `SET` is any expression that evaluates to a node or
a relationship, followed by a property lookup, as openCypher's
`<set property item>` allows — for example `SET l[0].age = 31` or
`SET m.person.age = 31`. A target that evaluates to `null` makes the item a
no-op; any other non-entity value raises `InvalidArgumentType`.

**Dynamic property keys** (a Neo4j 5.24 extension, not openCypher): a target
ending in a subscript sets the property whose name the subscript computes per
row. The key must evaluate to a `STRING`; any other value, `null` included,
raises `InvalidArgumentType`. Setting a dynamic key to `null` removes that
property.

```cypher
MATCH (n:Person {name: 'Alice'})
SET   n['nick' + 'name'] = 'Al'

WITH  'age' AS key
MATCH (n:Person {name: 'Alice'})
SET   n[key] = 32
```

The key may be any expression, a parameter included: `SET n[$key] = $value`.

### REMOVE

Removes a property or a label from a node.

```cypher
// remove a property
MATCH (n:Person {name: 'Alice'})
REMOVE n.age

// remove a label
MATCH (n:Employee {name: 'Alice'})
REMOVE n:Employee
```

As with `SET`, the target of a property `REMOVE` may be any expression that
evaluates to a node or a relationship, followed by a property lookup
(`REMOVE l[0].age`), and a dynamic key removes the property it names
(`REMOVE n['age']`, Neo4j 5.24 extension). The key must evaluate to a
`STRING`; a `null` target makes the item a no-op.

Within one statement, a read after a write sees the write, including through
a node value held in a list or a map: after `SET l[0].age = 32`, `l[0].age`
and `[x IN l | x.age]` return the new value.

### DELETE / DETACH DELETE

`DELETE` removes a node or relationship. A node with existing relationships
cannot be deleted unless `DETACH DELETE` is used. The relationships are looked for
when all rows have passed the `DELETE` clause; in the body of a `FOREACH` or a `CALL`, all rows of one
run of the body. Neo4j looks when the transaction ends.

`DELETE` and `DETACH DELETE` clauses that name variables and follow one another directly run together, so
a later one may still remove the relationships: `MATCH (n) DELETE n DETACH DELETE n` and
`MATCH (n)-[r]->() DELETE n DELETE r` succeed, as in Neo4j. With another clause between the two, the
statement can fail where Neo4j's succeeds: delete the relationships first.

```cypher
// delete a relationship
MATCH (a)-[r:KNOWS]->(b)
DELETE r

// delete a node and all its relationships
MATCH (n:Person {name: 'Alice'})
DETACH DELETE n
```

Expressions evaluated before the clause see the graph as it was before any row was deleted.
`DETACH DELETE r` on a relationship deletes only that relationship.

openCypher 9 leaves the reads of a deleted entity undefined, except those the TCK fixes. GoGraph
answers them as follows, `x` being the deleted entity, wherever it is held: in a variable, a list, a map
or a path.

| Read | Deleted node | Deleted relationship |
|---|---|---|
| `id(x)`, `x = y`, `x IS NULL` | answers | answers |
| `x:A` | `false` for every label, as in Neo4j | tests its type |
| `labels(x)` | error | |
| `x` itself in a result | its id, no labels and no properties | its id, type and endpoints, no properties |
| `type(x)`, `startNode(x)`, `endNode(x)` | | answers |
| `x.p`, `x['p']`, `x {.p}`, `x {.*}`, `properties(x)`, `keys(x)` | error | error |
| `x.p IS NULL`, `x.p IS NOT NULL`, `exists(x.p)` | error | error |
| `x` in a pattern, also in `EXISTS`, `COUNT` or `COLLECT` | finds nothing | finds nothing |

The error is `EntityNotFound: DeletedEntityAccess`.

A pattern finds no deleted node in any form: `MATCH (x)`, a path of length zero such as
`(x)-[*0..1]->(y)`, `shortestPath((x)-[*0..]-(y))`, and a pattern with a property map such as
`(x {i: 2})-->(y)` give no row, and `OPTIONAL MATCH` gives nulls (rmp #4139). Only what an earlier
clause deleted counts: `MATCH (n)-[*0..1]-(m) DETACH DELETE m` deletes on every row the pattern
finds in the graph before the clause.

A property or label write to an entity that the statement deleted does nothing. A copy of all
properties from one (`SET a = b`, `SET a += b`) raises `EntityNotFound: DeletedEntityAccess`, and a
relationship cannot be created at a deleted node.

The same holds in `CALL { … } IN TRANSACTIONS` for an entity of the outer query that an earlier batch, or
another transaction, deleted before the batch or the clause that reads it. Neo4j treats an entity that
another transaction deleted otherwise: its properties are `null` and its labels an empty list, without an
error.

### FOREACH

`FOREACH (x IN list | <updating clauses>)` binds `x` to each element of a
list in turn and runs the body's updating clauses as side-effects. It does
**not** change the surrounding query's row cardinality: the outer row is
forwarded unchanged after the body has run once per list element.

The body accepts the updating clauses `CREATE`, `MERGE`, `SET`, `REMOVE`,
`DELETE`, and a nested `FOREACH`. The list may be a literal, a bound list
variable, or any list-valued expression.

```cypher
// create a chain of nodes from a literal list
FOREACH (name IN ['Alice', 'Bob', 'Carol'] |
  CREATE (:Person {name: name})
)
```

```cypher
// update every node bound along a matched path
MATCH p = (start:Person {name: 'Alice'})-[:KNOWS*]->(dest:Person)
FOREACH (n IN nodes(p) |
  SET n.visited = true
)
```

The variable `x` is scoped to the `FOREACH` body and is not visible after
the clause. A `FOREACH` may appear on its own or after a `WITH`, where it
keeps its document order among the surrounding clauses.

---

## Bulk operations

### UNWIND

Expands a list into individual rows. Used to batch-insert or iterate over
values.

```cypher
UNWIND ['Alice', 'Bob', 'Carol'] AS name
CREATE (:Person {name: name})
```

```cypher
UNWIND $items AS item
MERGE  (p:Product {sku: item.sku})
SET    p.price = item.price
```

---

## Schema

### CREATE INDEX

Creates a property index on a label. The index name is optional; when omitted
it is derived as `<label>_<property>_<type>`. The name, the label and the property of a schema
statement have at most 4,096 bytes each; a longer one is refused before anything runs.

```cypher
// named
CREATE INDEX person_email FOR (n:Person) ON (n.email)

// unnamed (name derived automatically)
CREATE INDEX FOR (n:Person) ON (n.email)

// idempotent
CREATE INDEX IF NOT EXISTS person_email FOR (n:Person) ON (n.email)
```

The words of a schema statement may be separated by any whitespace or comments. One `;` may end the
statement; any other text after it is an error.

By default a hash index is created. A BTree index is selected with an `OPTIONS`
clause:

```cypher
CREATE INDEX person_age FOR (n:Person) ON (n.age) OPTIONS {indexType: 'btree'}
```

Which predicates each kind accelerates depends on the **type** of the property
value, because the two kinds are keyed differently:

| Predicate | String value | Numeric value (integer or float) |
|---|---|---|
| `=` | `hash` | either kind |
| `<` `>` `<=` `>=` | `btree` | either kind |
| `STARTS WITH` | `btree` | — |
| `ENDS WITH`, `CONTAINS` | never indexed | — |

A hash index is keyed on strings, so of the string predicates it accelerates
equality only; a string range needs a BTree index.

**A prefix is a range.** `n.p STARTS WITH 'abc'` selects exactly the keys in the
half-open interval `['abc', 'abd')`, so on a BTree index it is served by the same
range seek as `>=` / `<`, under the same cost gate. Only the prefix form
qualifies: `ENDS WITH` and `CONTAINS` do not describe an interval of the key
order — with `"ax" < "b" < "bx"` the outer two match a suffix the middle one does
not — so the narrowest sound interval for them is the whole index, which carries
no selectivity and is never worth seeking. Serving those would need a different
structure (a suffix or n-gram index), which GoGraph does not have.

A prefix the cost gate declines — a broad prefix, or the empty one — is answered by
the label scan with the column-wise `ColumnarFilter`, which decides `STARTS WITH`
on the stored string without materialising a value per row (rmp #2246).

**A range keeps the index whatever its number of conditions.** The planner reads
every comparison on the property in the `AND` chain and seeks the tightest
interval they state: `n.p >= 'a' AND n.p < 'b' AND n.p <> 'ax'` seeks `['a', 'b']`
and applies the whole predicate to the rows it returns (rmp #2245). A chain that
contains a `NOT`, `OR` or `XOR`, or range comparisons on two different properties, is
served by the two rules for conjunctions below instead.

The rewrite applies to `n.p STARTS WITH <literal>` only. A negated prefix
(`NOT n.p STARTS WITH 'abc'`) selects the *complement* of the interval and is
answered by a scan, as is a disjunction of prefixes, a prefix operand supplied as
a parameter, and the mirrored form `'abc' STARTS WITH n.p` — which asks a
different question, whether the literal begins with the property's value.

**Numeric properties are served by either kind.** Every index — hash or BTree —
carries an internal numeric companion keyed on a unified `float64` order, so a
numeric equality and a numeric range both reach an index whichever kind you
created. Equality is served as the degenerate closed range `[v, v]`. It is
matched across the integer/float boundary as openCypher requires (`5` matches a
stored `5.0`), and remains exact above 2<sup>53</sup>, where distinct integers
share a floating-point image.

That means the default `CREATE INDEX` is the right choice for a numeric
property; `OPTIONS {indexType: 'btree'}` is needed only for a **string** range.
Before this was so, a default index on a numeric property could hold no entries
at all while still reporting `state: "ONLINE"`, and the query silently scanned.

Index use is a cost decision, not a guarantee, and **the gates differ by access
path** — a single figure quoted for all of them would be wrong for the commonest
one. On the **range** path and the **key-set** path the engine seeks only when the
label holds at least **64** nodes and the predicate matches at most 10 % of them,
and it scans otherwise; that floor is `rangeSeekMinLabelPopulation` in
`cypher/range_seek_plan.go`. It was 1024 until rmp #2367 measured its own boundary
and found the premise behind it false by more than an order of magnitude — a label
of 1023 nodes cost 68.7 µs on the scan against 5.5 µs for the seek one node
higher. The **single-key equality hash seek** carries **neither** gate: no
population floor and no selectivity gate, because one probe of a hash index costs
the same whatever the label's size. The **index nested-loop join**, which seeks
once per outer row, has a floor of its own — `indexNestedLoopMinPopulation`, 64,
in `cypher/index_nested_loop_plan.go`. Use `Engine.Explain` to see which access
path a query gets, rather than deriving it from the gates.

A cached query plan remembers, per filter, that **no** index covers the label and
properties it reads, so later executions skip the index lookups (rmp #3099). The
memory is tied to the index catalog's epoch (`index.Manager.CatalogEpoch`), which
advances on every `CREATE INDEX`, `DROP INDEX` and completed index build, so an
index created or dropped between executions is seen by the next one. Only the
negative verdict is remembered: a filter an index covers runs the full index choice
on every execution.

**Which key forms reach the index.** The key may be written inline or bound by a
preceding `WITH`, provided its value is the same on every row:

```cypher
// all three seek
MATCH (a:Person {email: 'a@example.com'}) RETURN a

MATCH (a:Person {email: $email})          RETURN a

WITH $email AS k MATCH (a:Person {email: k}) RETURN a
```

A key **set** also seeks, with one probe per distinct key merged into a single
result. It is an `IN` over a list literal or a list parameter, an `OR` of
equalities on one property, or an `UNWIND` of a list literal:

```cypher
MATCH (a:Person) WHERE a.email IN $emails                      RETURN a

MATCH (a:Person) WHERE a.age IN [30, 40]                       RETURN a

MATCH (a:Person) WHERE a.age = 30 OR a.age = 40                RETURN a

UNWIND ['a@example.com', 'b@example.com'] AS k MATCH (a:Person {email: k}) RETURN a
```

The keys may be of any kind, and of different kinds in one set. Duplicate keys
cost nothing extra — they are deduplicated before probing — and a `null` contributes
no rows rather than disabling the seek. A key that the index cannot seek (a list
that holds a number, a `DateTime` or a `Time`, a list in a list, a map) leaves the
whole set to a scan.

A key bound to something that varies per row does not reach the access paths
above, because their elements cannot be enumerated when the plan is built:
a key drawn from the graph (`MATCH (q:Q) WITH q.email AS k …`), or a key list
supplied at runtime (`UNWIND $keys AS k …`).

**Such a key can still be sought, once per row.** The index nested-loop join seeks
the index for each outer row, whatever the kind of the key, when the label has at
least 64 nodes and the number of outer rows is known or can be estimated. When that number,
the length of a list or all nodes of another label, is more than a fifth of the number of nodes, one
read of the label under a `HashJoin` costs less and is the plan. Without an
index on the property, or when the index holds only lists, the plan is a label scan
under a `HashJoin`.

`MERGE` of a node finds its match through an index on one of its properties, for
numbers and for strings, also when the transaction has written to that index
before. Without an index it reads every node of the label once per row.

The seek is chosen for the same reasons in all cases, so it can also decline.
There are three reasons it does:

- **The key is one the index cannot serve**, a list that holds a number for
  example. The plan falls back to a scan carrying the original
  predicate as the filter, and returns the rows openCypher requires either way.
- **A key set covers too much of the label.** The key-set path is additionally
  cost-gated on the index entries of its keys: a set covering more than 10 % of
  the label is answered by a scan, because probing that many keys costs more than
  the scan it would replace.
- **The caller turned it off.** `EngineOptions.DisableIndexSeek` disables the
  equality seek and the search of `MERGE`. It changes the access path and never the
  answer (`TestPendingIndexDelta_DisableIndexSeekOption`).

A multi-label pattern combined with a property equality — `MATCH (a:A:B {p: v})`,
its `WHERE` form, or an `UNWIND` key set — reaches the **property** index (rmp
#2207). The seek probes a label of the pattern that has an index on `p` — the
scanned label first, then the others in written order — and keeps a posting only when the node carries **every** label of
the pattern, so the seek alone answers the pattern. When no pattern label has an
index on `p`, the labels are served set-at-a-time (see below) and the property
equality remains a filter.

**One indexed condition of a conjunction is enough.** `WHERE n.k = $x AND n.v > 3` finds
its nodes through the index on `k`, and the whole condition stays as the filter above the
seek, whatever the order in which it is written. The condition for the index can be an equality, a key set or a
range; of several, the one with the fewest index entries is taken, and it must clear the cost
gate of a range seek. The other conditions can be of any form, also of one that can fail, such as
`1/n.v > 0`: they are evaluated for the nodes of the seek only, so an error of such a condition can
depend on the plan (see [WHERE](#where)). A condition that can answer differently each time keeps the label scan for a text
equality, a key set and a prefix: `rand()`, `randomUUID()`, `datetime.realtime()` and its kin, a function of the host that
is not declared pure, and a subquery that calls a procedure. `date()` and the other clocks of the statement do not, as in `n.s = $x AND n.due < date()`. A single
numeric equality or range is sought beside some of these, as in `n.k = $x AND rand() < 0.5`, but not beside one that compares
a property with them, such as `n.due < date.realtime()`.

**Conjunctions of indexed properties compose.** `WHERE n.a > 1 AND n.b < 9` uses
**both** indexes: each conjunct's index yields a bitmap and the planner intersects
them, so only the rows satisfying both are materialised. This is what other engines
need a dedicated *composite index* type for; GoGraph composes **any two ordinary
single-property indexes** — including across kinds, a numeric index with a string
one — so nothing has to be declared in advance for a particular pair of properties.

Each conjunct must independently clear the same cost gate a lone range predicate
does, so a conjunct matching most of the label is left as a filter rather than
probed; and because a range index yields a *superset*, the original predicate is
still applied to every surviving row. A conjunct on an unindexed property, a
disjunction, and a negation are never composed.

**Multi-label patterns are answered as set intersections.**
`MATCH (n:A:B)` is a set intersection, and GoGraph answers it as one. Labels are
stored as Roaring bitmaps, so the conjunction is a single k-way AND of those
bitmaps rather than a scan of one label with the rest re-checked on every row.

The plan renders as a `NodeByLabelScan` whose detail names the intersected labels
in the order they are ANDed — `[Small∩Big]` — which is ascending cardinality,
because the smallest bitmap is the cheapest to copy.

Two consequences worth knowing:

- **No residual label filter.** The intersected bitmap already encodes the
  conjunction, and the label index is maintained on delete and on relabel, so the
  rows it yields are exactly the matching live nodes. Any *other* predicate in the
  pattern (a property, a `WHERE`) is of course still applied.
- **The conjunction is decided atomically.** The AND runs under a single read-lock
  over the label index, so the whole conjunction reflects one consistent image
  rather than each label being checked at a different moment.

It is a cost decision like every other access path. The intersection is used when
it scans **strictly fewer** rows than the smallest single label would; when one
label is entirely contained in the others there are no rows left to remove, so the
engine keeps the ordinary plan. A label with no members short-circuits the whole
conjunction to an empty scan. Use `Engine.Explain` to see which applies.

All of this is a transparent optimisation: a query using an index returns
exactly the same rows as the same query with no index (a residual filter refines
any over-returned superset). An index never changes ordering — it is not used to
satisfy `ORDER BY`, which is always evaluated by a separate sort operator.

**Dialect and scope.** GoGraph's node index kinds are `hash` (equality), `btree`
(range) and `bsi` (a bit-sliced index over one integer property, which also
answers `sum`, `avg`, `min`, `max` and `count` over a label), selected via
`OPTIONS {indexType: …}`; this differs from Neo4j, whose index types are
`RANGE`/`TEXT`/`POINT`/`LOOKUP`/`FULLTEXT`/`VECTOR`. A node index covers a single
property (`FOR (n:Label) ON (n.prop)`). A relationship-property index covers a
single property of one relationship type (`FOR ()-[r:T]-() ON (r.prop)`, `hash`
or `btree`), and `CREATE LOOKUP INDEX … FOR ()-[r]-() ON EACH type(r)` indexes
relationships by type. Composite (multi-property) indexes are not supported and
are rejected with an error.

**Composite indexes are deliberately absent, not missing.** A conjunction over two
indexed properties is answered by intersecting the two single-property indexes'
bitmaps (above), which covers what a composite index is normally declared for —
without asking the user to predict which pairs of properties will be queried
together, and without a second index type to build, maintain and recover. The
trade is that a composite index can also serve an ordered prefix scan over the
combined key, which an intersection cannot; GoGraph does not use indexes to satisfy
`ORDER BY` at all, so that capability would have nothing to attach to today.

These are deliberate scope boundaries: the openCypher
TCK does not cover index DDL, so the dialect does not affect conformance.

If the index already exists, the engine returns
`Neo.ClientError.Schema.IndexAlreadyExists` (via the Bolt protocol).

### DROP INDEX

```cypher gate:fixture=schema
DROP INDEX person_email

DROP INDEX person_email IF EXISTS
```

`IF EXISTS` suppresses the error when the index does not exist.

### CREATE CONSTRAINT

Two constraint types are supported, both node-scoped on a single property:
`UNIQUE` (at most one node with a given label has a given property value) and
`NOT NULL` (every node with the label has the property present and non-null).

The modern `FOR … REQUIRE` grammar is the primary form; the legacy
`ON … ASSERT` grammar (removed in Neo4j 5) is accepted as an alias.

```cypher
// uniqueness constraint (modern form)
CREATE CONSTRAINT person_email_unique
    FOR (n:Person) REQUIRE n.email IS UNIQUE

// not-null constraint, idempotent create
CREATE CONSTRAINT person_name_notnull IF NOT EXISTS
    FOR (n:Person) REQUIRE n.name IS NOT NULL
```

The legacy spelling declares exactly the same constraint as the first statement
above:

```cypher gate:fixture=empty
CREATE CONSTRAINT person_email_unique
    ON (n:Person) ASSERT n.email IS UNIQUE
```

Both types enforce the constraint on every future write, also on one that does not go
through Cypher: `lpg.Graph`, `store/txn`, `paged.Graph` and the `ImportStore` functions.
`NOT NULL` is checked at the commit, on what the transaction leaves. `CREATE CONSTRAINT`
also validates the **existing** data: it fails (rejecting the constraint, with
nothing registered) if a `UNIQUE` property already has duplicate values, or if a
`NOT NULL` property is already absent on some node carrying the label.

Constraint names must be unique across the database: creating a constraint whose
name is already in use by a different constraint is rejected, as is re-declaring
an already-existing constraint without `IF NOT EXISTS`.
With `IF NOT EXISTS` a name in use by a different constraint is rejected too, and so is
a type constraint on a property that has one for another type. While another engine over
the same store still creates the constraint or index of that name, `CREATE` waits for the
end of it, bounded by its context: `IF NOT EXISTS` succeeds only when the definition is in force.

> **Cost note.** `CREATE CONSTRAINT` validates and back-fills a bound index over
> every node carrying the label, so its cost is **O(N)** in the number of such
> nodes (`CREATE INDEX` is likewise O(N); `DROP` of either is cheap). A repeated
> `CREATE`/`DROP` cycle on a heavily-populated label therefore consumes CPU
> proportional to the labelled dataset on each iteration. This work is bounded by
> the graph size and requires an authenticated client holding write (DDL) access,
> and it is proportional to data that client can already scan — so it is an
> operational cost characteristic, not a privilege-escalation vector. If DDL is
> ever exposed to lower-trust clients, add a rate or size consideration around
> schema mutation.

Node property-type constraints are supported:
`CREATE CONSTRAINT … FOR (n:Label) REQUIRE n.prop IS :: <TYPE>` (also spelled
`IS TYPED <TYPE>`, or with the legacy `ON … ASSERT` form). They are enforced at
commit, and `SHOW CONSTRAINTS` reports the type in its `propertyType` column.

The following forms are **not supported** and are rejected with a specific
error: relationship constraints (`FOR ()-[r:T]-() REQUIRE …`), composite
(multi-property) constraints, and `NODE KEY` / relationship key.

A schema statement is about one label or relationship type and one property of
the variable that its pattern declares. Every other form is a syntax error that
names its place: a label expression (`n:A|B`, `n:!A`), several labels, a
property map, a path (`n.a.b`), an undeclared variable, an unknown option, text
after the end. A name is written as in a query; one with other characters than
letters, digits and `_` needs backticks, also after `DROP`.

> **Constraints of earlier versions.** v0.19.0 accepted such forms, reported
> success, and protected nothing: `FOR (n:A|B)` made a constraint on a label
> with the name `A|B`, and `REQUIRE n.a.b` one on the property `b`. A store keeps
> what it has. Find a constraint on such a label with
> `SHOW CONSTRAINTS YIELD name, labelsOrTypes, properties WHERE any(l IN labelsOrTypes WHERE l =~ '.*[^\\p{L}\\p{N}_].*')`,
> compare the `properties` of the others with what you declared, drop the wrong
> ones (`` DROP CONSTRAINT `a|b_i_unique` ``) and declare one constraint for each
> label. `SHOW INDEXES` shows the same for indexes.

### DROP CONSTRAINT

`DROP CONSTRAINT` removes a constraint by its declared name (the name shown in
`db.constraints()`). `IF EXISTS` suppresses the error when no such constraint
exists.

```cypher gate:fixture=schema
DROP CONSTRAINT person_email_unique

DROP CONSTRAINT person_email_unique IF EXISTS
```

### SHOW CONSTRAINTS / SHOW INDEXES

`SHOW CONSTRAINTS` and `SHOW INDEXES` list the registered schema. They are the
modern replacements for the `db.constraints()` / `db.indexes()` procedures
(deprecated in Neo4j 4.3, removed in 5.0) and are what a modern Neo4j client
issues to introspect the schema. Both are **pure reads**: they emit a result
set (named columns and rows), mutate nothing, and may be run standalone, on a
read-only transaction (`BeginReadTx`), or inside an explicit write transaction.

```cypher
SHOW CONSTRAINTS

SHOW INDEXES
```

The singular aliases `SHOW CONSTRAINT` and `SHOW INDEX` are accepted and behave
identically. A single trailing `;` is tolerated. A trailing `YIELD` / `WHERE` /
`RETURN` projection is also supported — see [Projecting and filtering
(YIELD / WHERE / RETURN)](#projecting-and-filtering-yield--where--return).

**Rows are drawn from the same enumeration as `db.constraints()` /
`db.indexes()`**, so the two views can never disagree on which constraints or
indexes exist. Output is ordered deterministically by `name`.

`SHOW CONSTRAINTS` yields, in order:

| Column | Type | Value |
|---|---|---|
| `name` | `STRING` | the declared (or auto-generated) constraint name — the name `DROP CONSTRAINT` takes |
| `type` | `STRING` | `UNIQUE`, `NOT_NULL` or `PROPERTY_TYPE` |
| `entityType` | `STRING` | always `NODE` |
| `labelsOrTypes` | `LIST<STRING>` | the single label, e.g. `["Person"]` |
| `properties` | `LIST<STRING>` | the single property, e.g. `["email"]` |
| `propertyType` | `STRING` | the declared type of a `PROPERTY_TYPE` constraint in canonical form, e.g. `INTEGER`; `null` for `UNIQUE` and `NOT_NULL` |

`SHOW INDEXES` yields, in order:

| Column | Type | Value |
|---|---|---|
| `name` | `STRING` | the index name |
| `state` | `STRING` | always `ONLINE` (indexes are built synchronously) |
| `type` | `STRING` | `hash`, `btree`, `bsi` or `lookup` |
| `entityType` | `STRING` | `NODE` or `RELATIONSHIP` |
| `labelsOrTypes` | `LIST<STRING>` | the single label or relationship type; `null` for a `lookup` index |
| `properties` | `LIST<STRING>` | the single property; `null` for a `lookup` index |

The backing index of a `UNIQUE` constraint (named `__uniq__<Label>.<prop>`) is
listed by `SHOW INDEXES`, matching `db.indexes()`; because it is not a
user-declared index its `labelsOrTypes` and `properties` are reported as empty
lists.

**Dialect alignment and deviations.** The *column names* follow modern Neo4j
(`entityType`, `labelsOrTypes`, `properties`), but the *column values* stay in
GoGraph's own vocabulary rather than being remapped to Neo4j's — this is both
faithful to what GoGraph is and consistent with `db.constraints()` /
`db.indexes()`:

- Constraint `type` is `UNIQUE` / `NOT_NULL` / `PROPERTY_TYPE`, not the
  `NODE_PROPERTY_UNIQUENESS` / `NODE_PROPERTY_EXISTENCE` / `NODE_PROPERTY_TYPE`
  values the Neo4j Cypher Manual lists.
- Index `type` is `hash`, `btree`, `bsi` or `lookup` (GoGraph's own index kinds), not Neo4j's
  `RANGE` — a hash index is equality-only and reporting it as `RANGE` would be
  incorrect.
- `state` is always `ONLINE`, because GoGraph builds every index synchronously. The
  `entityType` of a constraint is always `NODE`: relationship constraints are not
  supported.

Columns that Neo4j reports for data GoGraph does not track — `id`,
`populationPercent`, `indexProvider`, `owningConstraint`, `ownedIndex`,
`lastRead`, `readCount` — are **omitted** rather than filled with
fabricated values.

#### Projecting and filtering (YIELD / WHERE / RETURN)

Modern clients issue the SHOW commands with a trailing `YIELD` / `WHERE` /
`RETURN` clause. The supported grammar is:

```
SHOW CONSTRAINTS | SHOW INDEXES
  [ YIELD { * | column [AS alias] [, …] } ]
  [ WHERE <predicate> ]
  [ RETURN { * | item [AS alias] [, …] } ]
```

- **`YIELD *`** projects every default column, in the default order — the form a
  modern client (Browser `:schema`, driver tooling) emits by default. It is
  equivalent to the plain form.

  ```cypher
  SHOW CONSTRAINTS YIELD *
  ```

- **`YIELD column [AS alias] [, …]`** selects and optionally renames columns, and
  is a scope barrier: only the yielded (aliased) names are visible to the
  following `WHERE` and `RETURN`. Referencing a non-yielded column afterwards is a
  compile-time error.

  ```cypher
  SHOW INDEXES YIELD name AS index, type
  ```

- **`WHERE <predicate>`** filters rows. It may follow a `YIELD` (scope: the
  yielded columns) or stand alone without a `YIELD` (scope: every default
  column). The predicate is an ordinary Cypher expression evaluated per row with
  three-valued logic — `NULL` and `false` both drop the row — and may reference
  query parameters and list columns.

  ```cypher
  SHOW CONSTRAINTS WHERE type = 'UNIQUE'
  SHOW INDEXES YIELD name, type WHERE type = $kind
  SHOW CONSTRAINTS YIELD name, labelsOrTypes WHERE 'Person' IN labelsOrTypes
  ```

- **`RETURN item [AS alias] [, …]`** (or `RETURN *`) is a final scalar projection
  over the yielded scope. `RETURN` requires an explicit `YIELD` (Neo4j: the
  `YIELD` clause is mandatory before `RETURN`, and `YIELD *` may not be combined
  with `RETURN`).

  ```cypher
  SHOW CONSTRAINTS YIELD name, type WHERE type = 'UNIQUE' RETURN name AS cname
  ```

Output order is preserved: rows stay sorted deterministically by `name`.

**Unsupported forms.** The following are rejected with a specific error rather
than silently ignored:

- The legacy `BRIEF` / `VERBOSE` suffixes (removed in Neo4j 5.0).
- `ORDER BY`, `SKIP`, and `LIMIT` (on either `YIELD` or `RETURN`), `RETURN
  DISTINCT`, and aggregations in `RETURN` — the SHOW result set is small and
  already ordered by `name`.
- Expressions inside `YIELD` (a `YIELD` item is a column name with an optional
  `AS` alias; put any computation in `RETURN`).
- Combining SHOW with arbitrary general clauses (`SHOW … MATCH …`, `… WITH …`).

```cypher
SHOW CONSTRAINTS VERBOSE
// BRIEF/VERBOSE not supported    gate:error=unsupported clause "VERBOSE"

SHOW INDEXES YIELD name ORDER BY name
// ORDER BY not supported         gate:error=unsupported YIELD form

SHOW CONSTRAINTS YIELD name, type RETURN count(*)
// aggregation not supported      gate:error=aggregation in RETURN is not supported

SHOW CONSTRAINTS YIELD toUpper(name)
// expressions not allowed in YIELD  gate:error=unsupported YIELD form
```

---

## Built-in procedures (CALL)

Procedures are invoked with `CALL proc()` and yield one or more columns.
`YIELD` may name only columns that the procedure declares, spelled as declared: any other name is refused at
compile time with `SyntaxError.UndefinedVariable`, also when nothing reads it.

A procedure resolves identically on every entry point — `Run`, `RunAny`,
`RunInTx` and `RunInTxAny` — so a statement that mixes a write clause with a
`CALL db.*`, such as `CALL db.labels() YIELD label CREATE (:Marker {l: label})`,
is planned and executed like any other. This also means the routing decision
`RunAny` makes on your behalf can never change whether a procedure is found.

### db.indexes()

Returns all registered indexes.

```cypher
CALL db.indexes()
```

Yields: `name STRING`, `type STRING`

### db.constraints()

Returns all registered constraints.

```cypher
CALL db.constraints()
```

Yields: `name STRING`, `type STRING`, `label STRING`, `property STRING`,
`propertyType STRING`. The `name` column is the constraint's declared (or
auto-generated) name — the same name `DROP CONSTRAINT` takes. `type` is
`UNIQUE`, `NOT_NULL` or `PROPERTY_TYPE`. `propertyType` is the declared type of
a `PROPERTY_TYPE` constraint in canonical form, e.g. `INTEGER`, and `null` for
`UNIQUE` and `NOT_NULL`.

> Note: `db.constraints()` / `db.indexes()` are the legacy schema-introspection
> procedures. The modern [`SHOW CONSTRAINTS` / `SHOW INDEXES`](#show-constraints--show-indexes)
> statements list the same schema and are preferred for new code; the two views
> share a single enumeration, so they never diverge.

### db.labels()

Returns every distinct node label currently in use — that is, attached to at
least one live node. Labels are reported whether or not an index exists for
them, and a label disappears from the list once its last bearing node is
deleted. The order is unspecified.

```cypher
CALL db.labels()
```

Yields: `label STRING`

### db.relationshipTypes()

Returns every distinct relationship type currently in use — that is, attached
to at least one live relationship. The order is unspecified.

```cypher
CALL db.relationshipTypes()
```

Yields: `relationshipType STRING`

### db.propertyKeys()

Returns every distinct property key currently in use across nodes **and**
relationships. The order is unspecified.

> **Divergence from Neo4j.** Neo4j's `db.propertyKeys()` lists property-key
> tokens from the token store, which are never garbage-collected, so it keeps
> reporting a key even after the last node or relationship using it is deleted.
> GoGraph instead reports only the property keys currently in use: a key that
> no live element bears is not listed. This difference is observable but is not
> an openCypher-conformance issue — the `db.*` introspection procedures are not
> covered by the openCypher TCK.

```cypher
CALL db.propertyKeys()
```

Yields: `propertyKey STRING`

### db.schema.visualization()

Returns the schema of the data as a small graph, in one row: `nodes` holds one
virtual node for each label in use, with that label and the property `name`;
`relationships` holds one virtual relationship for each distinct combination of start
label, type and end label, between the virtual nodes of those labels. A node with several
labels counts for each of them, and one without labels appears nowhere. An empty graph
gives one row of two empty lists.

The ids are negative, start at -1 in each list, and hold for one call: no virtual entity
can be mistaken for one of the graph, and `MATCH` finds none of them.

> **Divergence from Neo4j.** Neo4j combines every start label of a type with every end
> label of it, so it can report a combination that no relationship has; GoGraph reports
> only those that exist. The properties `indexes` and `constraints` of Neo4j's nodes are
> absent: use `db.indexes()` and `db.constraints()`.

```cypher
CALL db.schema.visualization()
```

Yields: `nodes LIST`, `relationships LIST`

---

## Parameters

Use `$paramName` in a query and pass a `map[string]expr.Value` (or
`map[string]any` via `RunAny`/`RunInTxAny`) at call time.

```go gate:given=ctx,eng
res, err := eng.Run(ctx,
    "MATCH (n:Person {name: $name}) RETURN n",
    map[string]expr.Value{"name": expr.StringValue("Alice")},
)
```

Alternatively, use the convenience wrapper:

```go gate:given=ctx,eng
res, err := eng.RunAny(ctx,
    "CREATE (n:Person {name: $name, age: $age})",
    map[string]any{"name": "Alice", "age": 30},
)
```

`RunAny`/`RunInTxAny` dispatch to `Run` or `RunInTx` automatically based on
whether the query contains a writing clause.

`BindParams` converts native Go types to `expr.Value`. The supported
conversions are:

| Go value | Cypher value |
|---|---|
| `nil`, a nil pointer | `null` |
| `bool`, `string` | the same value; a string keeps its bytes, invalid UTF-8 included |
| every signed and unsigned integer width | INTEGER, the same number; an unsigned value above `math.MaxInt64` is refused |
| `float32`, `float64` | FLOAT, exact, NaN and the infinities included |
| `time.Time` | DATETIME: the instant, the offset, and the zone when it is one of the time zone database (`time.Local` and a `time.FixedZone` keep the offset only, but a zone called `GMT` at offset 0 its name); the monotonic reading is dropped |
| `time.Duration` | DURATION of seconds and nanoseconds |
| any slice or array, any map with string keys | LIST, MAP, recursively; a nil one is empty, not `null` |
| a pointer; a named type over a scalar | the value it points to; the value of its underlying type |
| an `expr.Value` | passed through unchanged |

Every other value is refused with an error that matches `cypher.ErrUnsupportedParamType` and names
the parameter and the position in it (`key "rows": list[1]: …`): bytes, a struct, a map with other
keys, a channel, a function, a complex number. Nesting beyond 32 levels is refused with
`cypher.ErrParamNestedTooDeep`.

A write refuses an `expr.DateValue` that is no day of the calendar and an `expr.LocalDateTimeValue`
whose clock is not in UTC, with `exec.ErrUnsupportedPropertyValue`: no constructor builds them, and the
store could only keep another value.

A property-vs-parameter equality (`n.prop = $p` or `$p = n.prop`, with `n`
scanned by a label) is type-checked at plan time only when a property-type
constraint fixes the property's type (`CREATE CONSTRAINT … REQUIRE n.prop IS
:: <TYPE>`). A parameter whose type cannot equal any value of that type then
returns a `*sema.ParamTypeError` before execution begins. `NULL` is always
accepted, and `INTEGER` and `FLOAT` are accepted for each other, because
openCypher numeric equality is cross-type (`5 = 5.0` is `true`). A union type
other than `INTEGER | FLOAT` gives no type, so no parameter is refused.

Without a property-type constraint no parameter is refused. The comparison
follows openCypher: a value of another type compares `false`, so the query
returns no row. An index does not type its property, because one index holds
values of every type.

The inferred types are cached with the query's plan. Creating or dropping a
constraint, through this engine or through another engine over the same store,
clears the plan cache, so the next run checks against the current schema.

---

## Explicit transactions

`RunInTx` is autocommit: each call is its own transaction. To span **several
statements** in one all-or-nothing transaction, open an explicit transaction
with `Engine.BeginTx`:

```go gate:skip=the signature of a method
func (e *Engine) BeginTx(ctx context.Context) (*cypher.ExplicitTx, error)
```

An open explicit transaction blocks neither readers nor writers: two clients may
hold open write transactions at once and both make progress. Its writes are
invisible to all others until `COMMIT`, which makes them visible at one instant; a
transaction that is rolled back leaves no trace. `CREATE INDEX` and `CREATE CONSTRAINT`
wait until every transaction that was open before them has ended, read-only ones too,
bounded by their context.

A write-write collision between two open transactions is **refused at the
conflicting statement** with a retriable serialization error (`Exec` fails), not
deferred to `COMMIT`: detection is first-updater-wins on the version chain, so the
loser is known the moment it tries to install its version. Over Bolt the error maps
to a `TransientError`, so the official driver's managed transactions retry it.

An open transaction holds back purge: no version its snapshot can still reach is
freed while it lives, and after its first write it also holds one of the store's
write admission slots. **A transaction that is never finished can therefore end in
every write being refused**, when the undo space reaches its limit
([persistence.md §5.5](persistence.md#55-undo-space-and-retention)). Always finish the
handle. Over Bolt no timeout does it by default; the server's `Options.MaxTxIdleTime`
does when it is set ([bolt.md](bolt.md#abandoned-transactions)).

If `ctx` is already cancelled or its deadline has elapsed, `BeginTx` returns
promptly, wrapping the context error.

The returned `*ExplicitTx` exposes:

| Method | Signature | Purpose |
|---|---|---|
| `Exec` | `Exec(query string, params map[string]expr.Value) (*Result, error)` | Run one statement; its writes accumulate in the transaction. |
| `ExecAny` | `ExecAny(query string, params map[string]any) (*Result, error)` | As `Exec`, converting native Go params via `BindParams`. |
| `Commit` | `Commit() error` | Make every accumulated write durable and visible, publishing the transaction's commit record at a single instant. On a poisoned transaction (a prior `Exec` failed) it rolls the transaction back and returns `cypher.ErrTxPoisoned`. |
| `Rollback` | `Rollback() error` | Unwind every accumulated write, leaving no trace of the transaction. |

The caller MUST finish the handle with exactly one `Commit` or `Rollback`.
A statement whose `Exec` fails (an `*cypher.ErrStatementPipeline`, for example
a write refused by a concurrent writer) poisons the transaction: it can no
longer commit. `Commit` on a poisoned transaction rolls it back and releases it,
then returns `cypher.ErrTxPoisoned`, so none of its writes survive and nothing
stays open even if the caller only checks the error; a `Rollback` after it is a
no-op that returns nil.
Leaving it open blocks no other transaction, but it holds undo space and a write
admission slot (above). Each `Exec` writes to the pages of the store and logs how to
undo the change; `Commit` syncs the write-ahead log **once** for the whole
transaction, before it becomes visible, and `Rollback` applies the undo records.

```go gate:given=ctx,eng
tx, err := eng.BeginTx(ctx)
if err != nil {
    // handle
}
if _, err := tx.Exec(
    "CREATE (n:Person {name: $name})",
    map[string]expr.Value{"name": expr.StringValue("Alice")},
); err != nil {
    _ = tx.Rollback()
    // handle
}
if _, err := tx.Exec(
    "CREATE (n:Person {name: $name})",
    map[string]expr.Value{"name": expr.StringValue("Bob")},
); err != nil {
    _ = tx.Rollback()
    // handle
}
if err := tx.Commit(); err != nil {
    // Both CREATEs were rolled back, unless the error wraps cypher.ErrCommitted (they are
    // stored) or cypher.ErrCommitUnknown (look for them once the store is open again).
}
```

Notes on behaviour, all enforced by the implementation:

- **DDL is rejected inside a transaction.** A `CREATE`/`DROP INDEX` or
  `CREATE`/`DROP CONSTRAINT` statement returns an error from `Exec`; schema
  changes are not transactional and must be issued outside an explicit
  transaction (autocommit).
- **Read statements are permitted** and observe the transaction's current
  state.
- A statement that raises a runtime error is returned directly from `Exec`,
  wrapped in `*cypher.ErrStatementPipeline`, and poisons the transaction: it can
  only be rolled back.
- After `Commit` or `Rollback` the handle is finished; any further `Exec`,
  `Commit`, or `Rollback` returns `cypher.ErrTxFinished`.
- If the sync of the log fails at `Commit`, its error is returned, the commit is not
  acknowledged, and the store refuses all further writes until it is opened again
  ([persistence.md §5.4](persistence.md#54-commit)). The error wraps
  `cypher.ErrCommitUnknown`: the next open finds out whether the writes are stored.
- **What an error says about the writes.** An error of `Commit`, or of an autocommit
  statement (`RunInTx` and its other forms), that wraps `cypher.ErrCommitted` was met
  after the commit: the writes are stored, and whoever repeats them writes them twice.
  One that wraps `cypher.ErrCommitUnknown` leaves it open. `*cypher.InTransactionsError`
  counts the batches that stay. After any other error nothing is stored, also when the
  context has ended.

**Concurrency contract.** An `ExplicitTx` is **not** safe for concurrent use: it
is owned by a single caller and its methods must be called in sequence. Distinct
`ExplicitTx` handles — and an `ExplicitTx` running alongside autocommit
`RunInTx` calls on the same engine — are safe to use concurrently, and do not wait
for one another. Closing a `Result` returned by `Exec` releases only that result; it
never commits or rolls the transaction back.

This API is the engine substrate for the Bolt `BEGIN` / `RUN` / `COMMIT` /
`ROLLBACK` protocol (see [docs/bolt.md](bolt.md)).

### Read-only explicit transactions

For read-only work, prefer `Engine.BeginReadTx`. It takes no write admission slot
and writes no log; it holds one snapshot for its lifetime.

```go gate:skip=the signature of a method
func (e *Engine) BeginReadTx(ctx context.Context) (*cypher.ExplicitTx, error)
```

It returns the same `*ExplicitTx` handle, with these differences from `BeginTx`:

- **Writes are rejected before execution.** A statement containing a writing
  clause, or any DDL, is rejected with `cypher.ErrWriteInReadOnlyTx` **before** it
  runs.
- **Snapshot isolation across the whole transaction.** `BeginReadTx` pins ONE
  read instant and every `Exec` on the handle executes at it, so a commit made by
  anyone else between two statements is invisible to the second. This is
  stronger than Neo4j's documented multi-statement read-transaction behaviour
  and matches Memgraph's default.
- **It holds back purge while it is open.** Undo history the transaction could
  still reach is not purged until it finishes, so a long-lived read transaction
  holds undo space; the gauge `undo.space.live_bytes` reports the live undo
  space. Finish the handle promptly; over Bolt, the idle and total transaction timeouts
  bound an abandoned one when they are set.
- **It sees every commit acknowledged before it began**, as every statement and every
  transaction does (rmp #4148): the snapshot of `Run`, `RunStreamed`, `RunInTx`, `BeginTx`
  and `BeginReadTx` holds each commit that was acknowledged to anybody before the call,
  by whatever goroutine, `Session` or Bolt connection, because no commit is
  acknowledged before it is visible. For that a commit waits until the commits before it
  have reached the disk; a reader never waits. Inside the transaction the snapshot then stays as it is.

  `Engine.NewSession()` returns a `cypher.Session`, one logical caller with the same
  guarantee; the Bolt server has one for each connection. No program needs it to see its
  own writes any more.

  ```go gate:given=ctx,eng
  if _, err := eng.RunInTx(ctx, "CREATE (:Person {name: 'ada'})", nil); err != nil {
      // handle
  }
  // Sees the write above, also while others write.
  res, err := eng.Run(ctx, "MATCH (p:Person) RETURN count(p)", nil)
  ```
- **Teardown-only finish.** The caller must still finish the handle with exactly
  one `Commit` or `Rollback`. On a read-only handle neither makes anything
  durable — but both release the transaction's read snapshot, so skipping them
  holds back purge until the graph is closed.

```go gate:given=ctx,eng
tx, err := eng.BeginReadTx(ctx)
if err != nil {
    // handle
}
defer tx.Rollback() // teardown-only no-op for a read-only handle

res, err := tx.Exec("MATCH (n:Person) RETURN n.name", nil)
if err != nil {
    // handle
}
_ = res

if _, err := tx.Exec("CREATE (:Person)", nil); errors.Is(err, cypher.ErrWriteInReadOnlyTx) {
    // expected: writes are not permitted on a read-only transaction
}
```

Over the Bolt protocol, `BEGIN` with `mode="r"` routes through `BeginReadTx`, an
auto-commit `RUN` with it through `Session.RunAnyReadStreamed`, and
`ErrWriteInReadOnlyTx` maps to `Neo.ClientError.Statement.AccessMode`
(see [docs/isolation-design.md](isolation-design.md) and [docs/bolt.md](bolt.md)).

---

## Resource budgets

To stop an unintentional whole-graph scan or Cartesian product from filling the
memory, the engine applies **finite default caps** to every result. They limit what a
statement returns and collects, not what a sort, a grouping or a join holds:
[Statement memory budget](#statement-memory-budget) does that, and it is off by
default. The caps are fields of `cypher.EngineOptions`, taken by
`cypher.NewEngineWithOptions`.

| Option | Default constant | Default value | Unbounded sentinel |
|---|---|---|---|
| `MaxResultRows` | `DefaultMaxResultRows` | `10_000_000` rows | `MaxResultRowsUnlimited` (`-1`) |
| `MaxResultBytes` | `DefaultMaxResultBytes` | `1 << 30` (1 GiB) | `MaxResultBytesUnlimited` (`-1`) |
| `MaxCollectItems` | `funcs.DefaultMaxCollectItems` | `10_000_000` items | `MaxCollectItemsUnlimited` (`-1`) |

For every option the zero value (the default) selects the corresponding finite
`Default*` cap, a positive value overrides it, and the `-1` sentinel disables
the cap entirely.

- **`MaxResultRows`** limits the number of rows a single call may materialise.
  When exceeded, `Result.Next` returns `false` and `Result.Err` reports
  `cypher.ErrResultRowsExceeded`.
- **`MaxResultBytes`** is a coarse aggregate-byte budget complementing the row
  cap: a handful of rows carrying very large values (a node with megabyte-scale
  string properties) can dwarf a high row count. In a result that is kept a value counts
  with the memory it takes ([Statement memory budget](#statement-memory-budget)). A streamed
  result (`RunStreamed`) keeps no row: the budget bounds what it gives over its whole length,
  and a value counts with its size as data, 16 bytes and the bytes of its strings, keys,
  labels and types. When the sum exceeds the budget, `Result.Err` reports
  `cypher.ErrResultBytesExceeded`.

  `MaxResultBytes` also bounds what each sort, `DISTINCT`, grouping and hash join of the
  statement keeps, counted with its memory: one that needs more ends the statement with the
  error of that operator (`... memory cap exceeded`). The rows a scan reads, and those an
  operator reads and does not keep, count for neither limit.
- **`MaxCollectItems`** bounds the number of values a single buffering
  aggregator — `collect()`, `collect(DISTINCT …)`, `percentileCont()`,
  `percentileDisc()` — retains in one group. When exceeded the aggregator
  returns `funcs.ErrCollectItemsExceeded`, surfaced through `Result.Err`.

```go gate:given=g
eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{
    MaxResultRows:   1_000_000,                  // override the default cap
    MaxResultBytes:  cypher.MaxResultBytesUnlimited, // opt out of the byte budget
    MaxCollectItems: cypher.MaxCollectItemsUnlimited, // opt out of the collect cap
})
```

A caller that needs a larger result raises the cap or opts out with `-1`, and then
bounds the memory by other means.

### Statement size

The parser refuses a statement whose size or shape could fill the goroutine stack, which
would end the host process. The error wraps `cypher.ErrStatementTooComplex` and is a
`*parser.ParseError`; no part of the statement has run, and an explicit transaction goes
on as after a syntax error.

| Bound | Default | Option |
|---|---|---|
| Text | 1 MiB | Fixed |
| Nested brackets; `CASE` keywords | 256 each | Fixed |
| Infix operators: in the text; nested | 512; 1,000 | Fixed |
| Different places the parser reads ahead more than 4 brackets deep, to tell two rules apart | 6,000, and 1 more for each 8 tokens of the text | Fixed |
| Steps: queries, clauses (two for `WITH`) and their `WHERE`, `DISTINCT`, `ORDER BY`, `SKIP` and `LIMIT`, pattern parts, relationships, items of `SET`, `REMOVE` and `DELETE`, and levels of lists and maps a projection builds | 20,000 | `MaxStatementSteps`, at most 30,000 |
| Levels of an expression: each `.name` and `[index]` of a chain is one | 2,000 | `MaxExpressionDepth`, at most 10,000 |

Zero or a negative value selects the default, and a value above the maximum selects the
maximum: neither limit can be switched off. The elements of a list, the entries of a map
and the items of a `RETURN` are not steps, so a script that creates many nodes is better
written as `UNWIND $rows AS row CREATE …`. `SHOW` commands use the defaults. The nested
operators are refused by the semantic analysis, with a `*sema.SemanticError`.

A `[`, a `(` or a `{` whose meaning only its end decides makes the parser read ahead, and
brackets inside one another are read again at each level, so the places it reads ahead bound
the time of a parse. Equal parts count once: neither a long list of nested documents, nor
lists, maps, comprehensions and parentheses nested to 256, nor the conditions of a query
builder reach the limit. Brackets of many kinds mixed some hundred levels deep do, and so do
subqueries inside subqueries: `EXISTS` with a `MATCH` and conditions at about 80 levels, `CALL`
with a `MATCH` and an `EXISTS` in it at about 20. Spaces, comments, `EXPLAIN`,
`PROFILE` and the `$` of a parameter do not count. A statement that is refused for it passes
when its data are parameters instead of literals, or when it nests fewer brackets.
The measurements behind the numbers are in [design-statement-limits.md](design-statement-limits.md).

### Regular expressions

`=~` runs in time proportional to the size of the pattern times the length of the
subject. `MaxRegexSize` bounds the size, in instructions of the compiled pattern: about
one for each letter, times the repetitions around it, so `(?:ab){100}` has 200. The
default is 20,000 and the maximum 200,000; zero or a negative value selects the default.
The text of a pattern may have at most four bytes for each instruction of the limit. A
larger pattern is an error of the expression that wraps `cypher.ErrRegexTooLarge`.
Subjects have no limit of their own: a long match ends with the context of its
statement. The compilation counts for the memory of the statement, and the process keeps
at most 1,024 compiled patterns and about 32 MiB of them.

### Time of an expression

A statement that is inside one expression ends soon after its context
does: every loop of an expression looks at the context after a fixed amount of work,
nested loops, membership tests, comparisons of lists and maps, `sort()` and regular
expressions included. One call of a string function over one string is not interrupted;
its input is at most the 1 GiB of strings an evaluation may build. Two bounds on values
belong to this. An element of a list or map holds at most 1,000 nested levels and
20,000,000 values, where a list inside two others counts twice: `WITH [a, a] AS a`
repeated 30 times names 1,000,000,000 values in a few kilobytes, and is refused. The
lists inside a list that `collect()`, `COLLECT { … }` or a pattern comprehension builds
hold at most ten times `MaxCollectItems` values together.

### Statement memory budget

`MemoryBudget`, `MaxStatementMemory` and `MemoryAdmissionWait` bound the memory
that executing statements retain (rmp #3378): the rows a Sort, Top, Distinct,
Eager or hash join buffers, the groups and DISTINCT/collect state of an
aggregation, the matches of a `MERGE`, the rows of a procedure, the lists a pattern comprehension builds, the rows a result
materialises while its statement runs, and what one evaluation of an expression
builds. The size of a value is what the Go runtime allocates for it (`expr.HeapSize`):
16 bytes for the slot of any value, and behind it 8 for a number (none for an Integer from 0 to 255), 8 to 32 for a
temporal value, 176 more when it has an offset of its own, 32 for a point,
16 and its length for a string, 24 and its slots for a list, and 336 for a map of one to eight entries. A node is
48 bytes, its labels and its map of properties. The memory that is charged is 0.8 to 1.5 times the live heap (rmp #4123).
A string, a map, a node or a relationship that several rows or values share counts in each of them, so a statement that
shares many is charged with more than it holds, and may be refused below the limit it would fit in.

| Option | Zero (default) | Positive | Negative | Refusal |
|---|---|---|---|---|
| `MemoryBudget` | Tracks usage; never refuses or waits | Engine-wide bound, in bytes | Tracking off; `MaxStatementMemory` is not enforced either | `ErrMemoryPoolExhausted` |
| `MaxStatementMemory` | No per-statement bound | Per-statement bound, in bytes | No per-statement bound | `ErrStatementMemoryExceeded` |
| `MemoryAdmissionWait` | 5 s | Longest admission wait | Fails at once instead of waiting | `ErrMemoryPoolExhausted` |

- **Admission.** A statement whose plan retains memory reserves, before it opens
  its snapshot or write transaction, the peak the same cached plan reached on its
  previous execution. It waits in arrival order for at most
  `MemoryAdmissionWait`, or until its context ends; past 4096 waiters it is
  refused at once. A plan with no learned peak is admitted at once. `MemoryAdmissionWait` has effect only when `MemoryBudget`
  is positive.
- **Exempt statements.** A statement whose plan retains nothing (an index point
  lookup, a plain projection) is neither admitted nor accounted, unless its
  text is longer than 2 KiB. Its result counts from 256 KiB on, and so does what one evaluation
  of an expression holds. Such a plan becomes accounted on its next executions
  once one execution returns at least 1024 rows.
- **Long plans.** Every operator keeps the row it emits, with a column for each
  variable so far, and a scan or a hop keeps a cursor of 56 or 112 KiB, so a plan
  of thousands of clauses holds memory whatever the graph contains. The amount is
  estimated from the plan. A statement whose plan needs more than
  `MaxStatementMemory`, or more than 1 GiB when no statement limit is set, is
  refused with `ErrStatementMemoryExceeded` before it runs, also with tracking off;
  from 8 MiB the amount is charged to the statement. 1 GiB is about 5,500 `MATCH`
  of one node, or 11,000 `CREATE` of one node, in one statement.
- **Long texts.** A parse holds the tokens, the syntax tree and the AST of its text at
  once, up to about 1,400 bytes for each byte of the text. A text of more than 2 KiB
  is read once for an estimate, and the statement reserves that before the parse takes
  it. It waits for room as an admission does, and gives the memory back before its
  plan is admitted to run. An estimate over `MaxStatementMemory`, or over the whole
  pool, is refused at once with `ErrStatementMemoryExceeded`. The estimate is an upper
  bound: 1.1 to 1.3 times what a list of values holds, and up to 5 times what other
  texts do. A limit of 64 MiB admits a list of about 23,000 numbers written in the text; a
  parameter has no such cost. A parse of a shorter text holds at most about 3 MiB and
  is not counted. This applies to every way to run or explain a statement, and to
  those of the schema.
- **Columns of `*`.** `WITH *` and `RETURN *` are written out as the columns they stand
  for, so a statement that repeats `*` over many variables can need far more memory than
  its text suggests. Each column counts 768 bytes while the statement is compiled. A
  statement whose columns need more than `MaxStatementMemory` is refused with
  `ErrStatementMemoryExceeded`, also with tracking off. When no statement limit is set,
  the limit is 128 MiB, which is 174,762 columns: about 590 clauses `WITH *, 1 AS a1`,
  `WITH *, 1 AS a2`, … in one statement. To raise it, set `MaxStatementMemory` above
  128 MiB, or name the variables a clause needs in place of the `*`. From 1 MiB the
  columns are charged to the pool. A `WITH *` directly over another projection changes
  nothing and costs nothing.
- **Parallel scans.** The rows that the workers of a parallel scan make ahead of their
  consumer, and the expressions they evaluate, have an account of their own: a quarter of
  `MaxStatementMemory`, or of the pool when that is smaller, for all scans of a statement. It
  is drawn from the pool, and does not count against `MaxStatementMemory`. The workers wait for
  the consumer at half of it. When it does not suffice, or the pool has no room, the scan goes
  on without workers and holds one row, as the serial plan does. So a parallel scan is slower
  for large rows under a small limit, and ends no statement that the serial plan completes.
- **Growth never waits.** A statement that grows past what the pool or its
  per-statement bound can supply during execution fails at once.
- **Atomicity.** A write that fails with either error is rolled back completely.
- **`MaxStatementMemory`** is enforced whenever tracking is on, including when
  `MemoryBudget` is zero.
- **Store with a finite memory budget.** When the graph's store has a finite
  memory budget (`MemoryBudgetBytes` > 0 in `lpg.Config` or `store.Options`),
  `MemoryBudget` is ignored: statements are admitted against the memory the
  page cache leaves to query memory and the store's RAM metadata together,
  tracking cannot be switched off, and a zero `MaxStatementMemory` selects half
  of that remainder. With `MemoryBudgetBytes` 0 (the default) the store only
  tracks, and the options above apply to a pool that holds query memory only.
- **Expressions.** The strings and lists an expression builds count for the
  statement while it is evaluated, before they are allocated: concatenations,
  comprehensions, `reduce()`, slices, and the results of `split`, `replace`,
  `toLower`, `toUpper`, `reverse`, `substring`, `left`, `right`, `range`, `tail`,
  `sort` and the list conversions, with their working copies. A loop is charged for
  what it keeps, not for what it drops. The first 256 KiB of an evaluation are free
  and not reported. Apart from this, one evaluation builds at most 1 GiB of strings
  and 10,000,000 list elements in total, with every option. That is the sum of all
  intermediate values, dropped ones included, not memory in use: a `reduce()` that
  appends 1 KiB a thousand times builds about 500 MiB and holds 2 MiB. To bound the
  memory, set `MaxStatementMemory`.
- **What the budget does not cover.** It counts the estimated bytes held by the
  structures listed above; garbage not yet collected and memory held outside
  those structures are not counted, so it is not a bound on the process heap.
  The bound is also approximate: each operator, and each worker of a parallel
  operator, may hold up to 32 KiB unreported. It may also be charged for up to
  twice what it holds, but never for more than 8 MiB beyond it
  (`internal/memtrack`).

**Counters of a transaction.** The engine keeps a counter for each label, each
relationship type, and each combination of a label or a pair of labels with a type. A
transaction holds one entry, 72 bytes, for each counter it changes, charged to its running
statement and to the store's budget. A statement that needs more than its limit fails with
`ErrStatementMemoryExceeded` or `ErrMemoryPoolExhausted`, and one whose transaction changes more than
524,288 counters with `paged.ErrTxTooLarge`; the text says to split the work. Data that
many transactions made can need this, for example a node with relationships of a hundred thousand
types. Run `MATCH ()-[r]->() WITH r LIMIT 10000 DELETE r` until no relationship is left,
with the pattern of the relationships in question, and delete the nodes then.

The plan cache is not part of the budget. It keeps at most `PlanCacheCapacity` plans, and
at most 256 MiB of them, in 16 equal parts, by an estimate that counts the text, the
operators and the columns of each projection. A plan estimated
above a part, 16 MiB, is not cached: its statement is compiled at every run.

The parser remembers how it read each shape of statement, for all engines of the process
and outside every budget. It keeps at most about 128 MiB of that; statements of ever new
nestings make it start again, which costs time and changes no result.

`ErrMemoryPoolExhausted` is transient (the same statement can succeed once others
release memory); `ErrStatementMemoryExceeded` is deterministic for the same
statement and data. Both match under `errors.Is`. Their Bolt codes are in
[docs/bolt.md](bolt.md).

---

## Inspecting a query plan

Three questions — what runs, what the planner thought, what it cost — across eight
Go APIs: five that render an indented tree (`Explain`, `ExplainCtx`,
`ExplainLogical`, `ExplainLogicalCtx`, `Profile`) and three that render the same
information as a fixed-width table (`ExplainTable`, `ExplainTableCtx`,
`ProfileTable`). Each `Ctx` variant is its base method bounded by a context;
`Profile` and `ProfileTable` take a context already. Two of the three questions
are also reachable from Cypher itself, as the `EXPLAIN` and `PROFILE` statement
prefixes; see
[The `EXPLAIN` and `PROFILE` statement prefixes](#the-explain-and-profile-statement-prefixes)
below.

A line more than 100 levels deep is not indented: it begins with `…` and its level, as in
`…101 └─ Filter`. A cell of a table shows at most 500 characters and ends with `…` when it
is cut. So the text grows with the length of the statement. A text over
`MaxStatementMemory`, or that the pool has no room for, is refused with the errors of
[the memory budget](#statement-memory-budget).

### `Engine.Explain` — what runs

Returns the **physical** plan: the operator tree the builder actually produced,
each node named after its concrete operator type. Nothing is executed and the
graph is not touched.

```
Project
└─ GlobalAggregateAdapter
   └─ EagerAggregation
      └─ ColumnarProject
         └─ ColumnarHashJoin [build=right]
            ├─ NodeByLabelScan [P]
            └─ NodeByLabelScan [P]
```

Because each name is read from the operator itself, the rendering cannot
disagree with what executes: a `HashJoin` appears only when a hash join was
built, and the columnar and parallel tiers are visible as distinct operator
types (`ColumnarHashJoin`, `ParallelScanProject`, …) rather than being hidden
behind their row-mode equivalents. This is the surface to reach for when a query
is slow.

Each operator the planner estimated also carries **that estimate and its
provenance**, in the same vocabulary `ExplainLogical` uses:

```
Project
└─ Filter (est. rows=3 exact)
   └─ NodeByLabelScan [Person] (est. rows=1000 exact)
```

The `est.` prefix is what stops the figure being read as a measurement — `Explain`
executes nothing, so there is none. An operator the planner had no estimate for
prints **nothing**, never a fabricated number: `Project` above is not estimated
because no logical node the planner estimates lowers to it.

A **writing** statement renders the logical plan and says so on its first line: a
write's operators bind to an open transaction, so there is no physical tree to
walk outside one.

`Engine.ExplainCtx(ctx, query, params)` returns the same rendering and stops
planning when `ctx` is cancelled or its deadline passes; it then returns no plan
and an error that matches `ctx.Err()` under `errors.Is`. `Explain` is
`ExplainCtx` with `context.Background()`.

### Where a pattern starts

A relationship pattern can be walked from either end. The planner turns a pattern round when
the other end has far fewer relationships of the type. For that it needs the number of
relationships of a type at the nodes with a label, which the store does not count. It
estimates the number from a sample:

* The first statement that has such a choice samples the type itself: all relationships of a type
  with up to 128, else 8 from the whole range of ids, and then more, up to 128, as long as these
  leave the choice open. A statement whose choice the exact counts settle, or that has none, a read or
  write of one node for example, takes no sample.
* The engine keeps the sample in memory for all statements. The next statement that has the choice
  takes a new one after the number of relationships of the type, or of nodes with the label, has
  changed by about a tenth, or takes a larger one when the kept one leaves its choice open. A new `Engine` begins without samples.
* A share of the sample stands for an interval, that of two standard errors: with 128 relationships about
  9 points of 100 to each side at most, with 8 about 33, and wider when the relationships drawn lie close together. The planner turns the
  pattern round only when that pays at the ends of the intervals that speak against it. With a
  sample of 128, the written end needs about 12 in 100 of the relationships of the type for that.
* `Engine.RefreshStatistics` and `CALL db.stats.refresh()` take a larger sample, of up to some
  32,000 relationships. It is used while it is fresh, and tells smaller differences apart. No
  plan needs it.
* Results are not affected, only the plan. `Explain` and `ExplainLogical` show the estimate with its
  source, `est. rows~42, sample` or `est. rows~42, stats`, and none where the relationships of a type are
  too unevenly spread for a sample. The counter `cypher.countstore.lookup.veto` counts the decisions
  without an answer, and `cypher.relsample.drawn` the samples.

**A pattern of one relationship also starts at the end that an index finds.** In
`MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) DELETE r` with an index on `:Person(uid)`, the plan seeks `p` and walks its
relationships, not those of the hub, in whichever direction the pattern is written.

* The far end needs a label and an equality of an indexed property with a literal or a parameter, a string or a number. The label
  needs 64 nodes or more, and the value at most a tenth of them.
* Each execution counts the index entries of its own value, so one statement can start at either end for different
  values. A node is taken to have the average number of relationships of its label. The pattern is turned round when that
  costs at most half. A key that names a node with far more relationships than others of its label can make the
  wrong choice. A planner hint in the statement switches this off, and `USING INDEX` names the node to start from.
* All conditions apply as written. The pattern keeps its written start when it has no direction, no type or several, or a
  path name, and when a condition can fail, such as one with arithmetic.
* The order of the rows is not defined without `ORDER BY`, and it can change. Where a clause depends on it, the pattern keeps its written
  start: `LIMIT` and `SKIP`, `collect()`, `CREATE`, `MERGE`, `FOREACH`.
* A statement that writes is turned round when it deletes variables, or sets and removes properties and labels with constant
  values, each in one place, and returns nothing or `count(*)`.
* `EngineOptions.DisableAnchorSwap` turns this off too.

### When the rows of a join are kept

**A node that comes again in a join is walked once.** In

```cypher
MATCH (s:Supplier)<-[:TO]-(:Contract)-[:BY]->(b:Buyer)
WITH DISTINCT s, b
MATCH (b)<-[:BY]-(other)
RETURN s.name, sum(other.price)
```

the second `MATCH` runs for each pair of `s` and `b`, and each buyer comes with many suppliers. The plan shows `KeptRows [for each b]` over the
hops and filters that depend on `b` alone. They run once for each `b`; for the next pair the rows come from memory, in the same order, with the
nodes whose properties the statement has read. `PROFILE` gives the rows that `KeptRows` passed on and, below it, those that were read.

* Only a statement that reads, and only patterns of single hops. The kept part ends below the first condition of the pattern that reads
  another variable of the rows before it or can answer differently each time, such as one with `rand()`; that condition applies to each row as before.
* Nothing is kept when each node comes once by the form of the statement (`WITH b, min(c.date) AS first`, `WITH DISTINCT b`, a scan of `b`), when
  the pattern ends at another bound node, when a second pattern of the clause must differ from relationships of the first, in an
  `OPTIONAL MATCH`, and in the body of `EXISTS`, `COUNT` and `COLLECT`. Where the form does not show that each node comes once, keeping
  the rows for nothing costs a few percent at most.
* All joins of a statement keep at most 64 MiB together, and at most a quarter of `MaxStatementMemory`, charged to the statement. Rows that do not
  fit are read again. They cost no statement its memory: before the limit of the statement or the pool refuses memory, or lets a statement wait to
  start, the kept rows are dropped, in a shortage of the pool those of every statement. The rows of the node that a join is giving at that moment leave
  the memory when it goes on to the next one; they are at most what the join kept.

### In which order unconnected patterns are read

`MATCH (b:B), (a:A {x: 1})` combines every row of one pattern with every row of the other. The plan reads the second once for each row of the
first, so the one with fewer rows should come first. The planner exchanges the two when the counts show that it pays and nothing sees the order
of the rows:

* The number of nodes with a label is exact.
* The number of rows of a pattern with one condition, an equality or a range with a constant, comes from the statistics of
  `Engine.RefreshStatistics` or `CALL db.stats.refresh()`. Without fresh statistics the written order stays.
* A store with up to 1,024 pages of nodes, about 130,000, is read whole. The count of a common value is then exact; a value that is not
  among the 32 most common of its property keeps the written order.
* A larger store is sampled. An equality or a range then has an upper and a lower bound, also for a value that the sample did
  not see, and the order changes only when it pays at the bounds that speak against it. For any one condition, at least 95 of 100
  samples give bounds that hold. For 1,000,000 nodes with different values the upper bound of an equality is about 70 rows. It is
  higher where equal values lie together. For an equality this rests on an assumption: no part of the store has the value
  closer together than the sample met any value of the property. A range assumes nothing, so its bounds are wide: more than
  10,000 rows in such a store.
* A refresh does not read a text of more than 1,024 bytes. The bounds of a range over texts count each of them as a possible match.
  After a store is opened again, a node without a text in that property counts as one too, until the next refresh.
* When only the second pattern has an index for its condition, and the first has a condition too, the written order is compared with
  the cost of that seek.
* The bounds are in memory: after a store is opened again there are none until the next refresh.

An index on the property makes the order matter less, because a seek then takes the place of the scan.

The counts of the relationships of a type and of the nodes with a label are always exact.
`db.schema.visualization` reads every relationship once, and keeps the result in memory: a later call
reads no relationship until a commit creates or deletes a relationship or changes the labels of a node.

### `Engine.ExplainLogical` — what the planner thought

Returns the **logical** plan with each operator's cardinality **estimate** and its
provenance (`exact` / `stats` / `sample` / `heuristic`):

```
ProduceResults
└─ Projection
   └─ NodeByLabelScan [n:Person] (est. rows=0, exact)
```

`Engine.ExplainLogicalCtx(ctx, query, params)` is the cancellable variant, on the
same terms as `ExplainCtx`; `ExplainLogical` is `ExplainLogicalCtx` with
`context.Background()`.

Estimates are DERIVED for logical nodes, and this is the surface that shows them
all — with the full provenance tag and, for a histogram range estimate, the
certified error term. The physical surfaces carry the same estimate for every
operator a logical node's lowering produced (see `Engine.Explain` above and
`Engine.Profile` below); what they cannot show is an estimate for a node that has
no operator of its own, and what they do not print is the provenance in words.

Two operators are **synthesised during the build**: the `NodeByIndexRangeScan` a
range seek substitutes for a scan child, and the re-anchored scan the
minimum-cardinality multi-label rewrite chooses. This surface synthesises a line
for both, and the physical plans carry the same figure on the operator, computed
by the same estimate helper. The count-store leaves (`PagedNodeCount`,
`PagedRelCount`) carry `est. rows=1 exact` on the physical plans — they emit
one row by construction — while the logical aggregation they replace carries no
estimate. A `ParallelScanProject` that fuses a `WHERE` filter carries that
filter's estimate on the physical plans, because it emits exactly the filter's
rows, and PROFILE scores its q-error. The other morsel-parallel leaves render `-`:
they replace a projection or an aggregation, and neither carries an estimate on
this surface either.

Reach for this when a plan looks wrong and you suspect the estimate that drove it,
or when the provenance or the error term is what you need.

### `Engine.Profile` — what it cost

Executes the query and returns the physical plan annotated with each operator's
emitted rows, its logical storage accesses (`dbhits`), the rows it read and then
discarded (`removed`), and the time attributed to it:

```
ColumnarProject (rows=1, dbhits=?, time=17µs)
└─ NodeByIndexSeek [seek="n7"] (rows=1, dbhits=1, time=0s)

ColumnarProject (rows=8, dbhits=?, time=25µs)
└─ ColumnarFilter (rows=8, dbhits=?, removed=292, time=24µs)
   └─ NodeByLabelScan [P] (est. rows=300 exact, rows=300, dbhits=300, time=2µs)
```

The planner's **estimate leads the parenthesis**, immediately before the row count
it is meant to be read against — so a prediction and its outcome sit side by side
on one line, which is what tells you whether the plan was chosen on a good guess.
It is qualified with `est.` and tagged with its provenance so it cannot be mistaken
for one of the measurements that follow it, and it is **omitted entirely** for an
operator the planner did not estimate. PostgreSQL does the same thing with the
opposite marker, printing its estimate unqualified and prefixing the measured group
with the word `actual`.

Those two plans are the reason `dbhits` and `removed` are reported. They return a
comparable handful of rows over the same 300-node graph, and only those two figures
show that the second read every record in the label and threw almost all of them
away. `dbhits` says it from the storage side, on the operator that did the reading;
`removed` says it from the reader's side, on the operator that did the discarding.
Neither alone finishes the sentence.

Times are **inclusive** of an operator's children, because a pipelined operator's
`Next` pulls from them — subtract a node's children for its exclusive cost, as
with Neo4j's `PROFILE`.

Two caveats, both explicit in the output or the API:

- A **writing** statement really writes. `Profile` executes it exactly as
  `RunInTx` does — one transaction, committed on success and rolled back on error,
  its writes applied once and its write counters those of the unprofiled
  statement — with the instrumentation installed by the write builder, so the
  tree measures the write operators (`CreateNode`, `SetProperty`, `Merge`, …) as
  well as the reads that feed them.
- A node shown as `(not measured)` was not instrumented, and did **not** cost
  nothing. Every operator is instrumented today; the label remains because a future
  composite lowering could reopen the gap.

Profiling is off unless `Profile` is called: the instrumentation is a wrapper the
builder installs only when asked, so an ordinary `Run` executes the same code as a
build in which profiling does not exist.

> **What `dbhits` is, exactly.** Unlike `rows` and `time`, which are measured for
> every operator, `dbhits` is one of four things. The cell says when it is not a
> figure at all — it prints `?` — but a number does not say whether it was measured
> or derived:
>
> - **Derived** — for a scan or an index seek, the figure IS the `rows` figure.
>   Those operators are marked internally as reading one record per row they emit —
>   nothing inside them filters — so the count is taken at the operator boundary
>   and needs no counter threaded through any accessor. That is why `rows` and
>   `dbhits` are equal on every such line.
> - **Measured** — a variable-length expansion (`-[*m..n]->`) reports the
>   relationship slots its BFS actually read, from the counter its traversal budget
>   already maintains. That number is not its row count and is usually far larger.
>   A **single-hop expand** reports the same kind of figure: the relationships it
>   read, whatever became of each one. The relationships of a node are grouped by
>   type, so over a node with 100 out-edges of which one is a `KNOWS`, `-->` reports
>   100 db-hits and `-[:KNOWS]->` reports 1.
>   Its counter is not a per-slot increment — the expansion cursors already advance
>   one position per slot, so the count is recovered from them in O(1) per input
>   row, never per slot. The `OPTIONAL MATCH` and columnar forms of the expand
>   report the same figure: an `OPTIONAL MATCH` shows its
>   `PagedExpand` under an `OptionalApply`, and the columnar expand has the same counter.
>
>   The **morsel-parallel leaves** measure too: each reports the node references its
>   workers consumed, so the same query reports the same figure whether the planner
>   put it above or below the parallel threshold. Their rows say nothing about it —
>   a parallel aggregate emits one row per group, and a parallel count exactly one
>   row, for a walk of every node. Their counter costs the scan nothing per record:
>   a worker charges a whole morsel in one atomic add, never one per node.
>
>   **`shortestPath` and `allShortestPaths`** measure too, and their rows say even
>   less about the walk: on a node with a 100-way fan of which one edge continues to
>   the destination, `shortestPath` reports 102 db-hits for **one** row. Both count
>   the adjacency slots every one of their searches read — the two-sided BFS, the
>   forward-only search it falls back to, the two cycle searches, and the exhaustive
>   search a `WHERE` over the path variable triggers — so the figure does not move on
>   an internal choice you cannot see in the output. The charge is one add per adjacency **run**, never per slot;
>   the loop's own bound is the charge.
>   The **count-store leaves** measure too. A count-store read is charged **one
>   db-hit**, the charge Neo4j makes for `NodeCountFromCountStore`.
>   `MATCH (n:Person) RETURN count(n)` reports `1` whichever internal arm answered
>   the label count. `MATCH (n) RETURN count(*)` normally answers from a maintained
>   live-node counter and reports `1` — it walked nothing. When that counter cannot
>   vouch for the count at your snapshot's instant, which is the case while any
>   other transaction holds an uncommitted create or delete, the leaf walks every
>   live node id instead and reports one db-hit per node — the same figure a plain
>   `MATCH (n) RETURN n` reports over the same graph. So the same count query can
>   honestly report `1` or a full walk, and the cell tells you which happened.
>   A count of the relationships of one or more types over a directed pattern with
>   nothing else in it, `MATCH ()-[r:KNOWS|LIKES]->() RETURN count(r)`, is answered
>   by `PagedRelCount`: one counter, and one db-hit, per type that exists. When a
>   counter cannot answer for a snapshot, the operator counts that type from the
>   relationship-type index and adds one db-hit per relationship. An undirected
>   pattern, a label or property on an end, a `WHERE`, or a pattern without a type
>   keeps the expansion.
> - **A known `0`** — an operator that opens no access path at all: `Limit`, `Skip`,
>   `Distinct`, `Eager`, `Union`, `UnionAll`, `CountRows`, the aggregations, the
>   row sources (`Argument`, `SingleRow`, `StaticRows`), and the `Apply` family,
>   whose own cost is entirely in the children the plan already shows. Each of
>   these claims the zero explicitly in the engine, so the cell is a measurement.
>   `Argument` and `CountRows` are the two most often seen: the first is the row
>   source under every `Apply`, the second is what `RETURN count(*)` lowers to
>   above a pattern the count store cannot answer.
> - **`?` — not counted.** Nothing observed this operator's storage accesses, so
>   the engine reports no figure rather than a `0` that would read as "touched
>   nothing". It covers the two row-at-a-time operators that seek or intersect per
>   outer row
>   (`IndexNestedLoopJoin` and `ExpandIntersect`), and **every
>   operator that evaluates one of your expressions** — `Filter`, `Project`, `Sort`,
>   `Top`, `UNWIND`, `RollUpApply`, the hash joins and procedure calls. The write
>   operators are classified `?` too: a profiled write measures their rows and
>   time, but not their storage accesses. The expression group is the surprising
>   one, and it is real: a GoGraph expression can walk the graph, so
>   `WHERE (a)-[:T]->()` and `RETURN size([(a)-->(x) | 1])` read relationship
>   records *inside* a `Filter` or a `Project`, with no operator in the plan for
>   them. On a 100-way fan, the pattern-predicate form reports one db-hit for the
>   whole plan where the equivalent `MATCH (a)-[:T]->(b)` reports 101.
>
> **Reading a total.** `PROFILE`'s `Total DbHits` sums only the cells that are
> figures. When any cell is `?` the total renders as `N + ?` — a **floor**, not the
> query's whole storage cost. A plain number means every operator reported.
>
> Three further properties are worth knowing before you compare two plans:
>
> - **A morsel-parallel leaf is one line for a whole phase.** `ParallelScanProject`,
>   `ParallelAggregateScan` and `ParallelCountScan` fuse the scan with the filter and
>   the projection (or the aggregate) and run them on worker goroutines. Nothing is
>   rendered below the line — its plan detail says so — and its rows, time and
>   db-hits are all totals for the whole phase. There is no per-worker breakdown:
>   PostgreSQL prints one (`Worker N:` sub-entries under `ANALYZE, VERBOSE`) and
>   divides its headline `actual rows` by the participant count, so its parallel node
>   reports a per-worker average; GoGraph sums, as Neo4j does, because the figure
>   exists so you can compare the parallel plan against the serial one and an average
>   is not comparable with anything.
> - An **expand into an already-bound destination** — the hop that closes a cycle,
>   as in `MATCH (a)-[:K]->(b)-[:K]->(a)` — narrows its cursor to that
>   destination's block by binary search instead of walking the run. It reports the
>   block, not the run, because the slots it stepped over were never read. That is
>   deliberate: charging them would hide the optimisation the seek exists to make.
> - **Property reads are never counted.** Neo4j charges a db-hit per property
>   access, so its figures for a filter-heavy or projection-heavy plan are larger
>   than GoGraph's, and the two are not comparable in absolute terms. The ratio
>   between two GoGraph plans is the intended use — and only between plans whose
>   access paths are of the same kind.
>
> The reason property reads are not counted is the cost of the alternative:
> threading a counter into the property accessors — the hottest path in the engine —
> so every ordinary query would carry a branch that exists only for a diagnostic.
> Counting at the access-path boundary instead needs no threading at all, which is
> why an ordinary `Run` executes no counting code rather than merely skipping it.
> The full classification of every figure `EXPLAIN` and `PROFILE` print, with the
> measurements behind each claim above, is in
> [`explain-profile-honesty-audit-2026-09-05.md`](explain-profile-honesty-audit-2026-09-05.md),
> which supersedes the 2026-09-03 document that classified the tree before
> sprint 355 changed it.

> **What `removed` is, exactly.** It is the number of candidate rows an operator
> read and then **discarded because a predicate said no** — PostgreSQL's
> `Rows Removed by Filter`, whose mechanism was read at `REL_17_STABLE` and whose
> concept name GoGraph publishes verbatim on the Bolt wire as
> `args.RowsRemovedByFilter`.
>
> Unlike `dbhits` it is never derived and never estimated: it is always a count of
> decisions the operator took. Three families report it, and **every other operator
> omits the cell entirely** rather than printing `0`:
>
> - `Filter` and `ColumnarFilter` count the rows their predicate rejected. NULL and
>   FALSE both count, because both drop the row (openCypher 9 §4.1.3).
> - `PagedExpand` and the columnar expand count the relationships
>   they read and discarded — by
>   cyphermorphism, by the undirected self-loop deduplication, or by the
>   expand-into destination comparison. Some of these are not "filters" in
>   PostgreSQL's sense; the figure's contract here is "candidate rows read and
>   discarded", which is the question a reader of an expensive expansion is asking.
>
> **A blank cell and a `?` cell mean different things.** A `?` under `DbHits` is an
> admission — the operator reads storage and nobody counted it. An absent `removed=`
> (or a blank `Removed` cell in the table) is a *property* of the operator: it
> removes no rows, so there is no figure. A scan and an index seek are always in the
> second category.
>
> **A `removed=0` is a measurement, and a useful one.** GoGraph prints it where
> PostgreSQL suppresses it (`explain.c:3637`, "they're not interesting enough"),
> because a filter that rejected nothing is exactly what you want to see above an
> index that answered the predicate on its own:
>
> ```
> Filter (rows=3, dbhits=?, removed=997, time=239µs)
> └─ NodeByLabelScan [P] (est. rows=1000 exact, rows=1000, dbhits=1000, time=22µs)
>
> Filter (rows=3, dbhits=?, removed=0, time=1µs)
> └─ NodeByIndexRangeScan [range=7..7] (rows=3, dbhits=3, time=0s)
> ```
>
> Both plans answer with the same three rows. The first read 1000 records to do it.
>
> **The figure is a lifetime total**, summed across every re-`Init` an operator sees
> under an `Apply` — the same convention `rows` and `dbhits` follow. PostgreSQL
> divides its figure by `nloops` and reports a per-loop average; GoGraph prints no
> `loops` column, so dividing would produce a number incomparable with the `rows`
> beside it.
>
> **There is no plan-wide total.** `PROFILE`'s table leaves the `Removed` column's
> `Total` cell blank. `DbHits` can be totalled because every operator is classified,
> so the sum is either complete or explicitly `N + ?`; rejection is reported by three
> families only, and other operators discard rows for reasons this figure would
> misdescribe — `LIMIT` on a count, `DISTINCT` by merging, `SemiApply` on an inner
> plan's emptiness. A summed cell would be a floor presented as a total.

### `Engine.ExplainTable` and `Engine.ProfileTable` — the same, as a table

`ExplainTable` and `ProfileTable` return what `ExplainLogical` and `Profile`
return, rendered as a Neo4j-style fixed-width table instead of an indented tree.
The point of the table is comparison: a column of right-aligned numbers reads
across operators, where numbers scattered along lines of varying indentation do
not. `Engine.ExplainTableCtx(ctx, query, params)` is the cancellable variant of
`ExplainTable`, on the same terms as `ExplainCtx`.

```
+-----------------------+----------+------+
| Operator              | Est.Rows | Vars |
+-----------------------+----------+------+
| ProduceResults        |        - | n    |
| └─ Projection         |        - | n    |
|    └─ NodeByIndexSeek |        - | n    |
+-----------------------+----------+------+
```

```
+--------------------------------+----------+------+--------+-----------+
| Operator                       | Est.Rows | Rows | DbHits | Time (ms) |
+--------------------------------+----------+------+--------+-----------+
| Project                        |        - |    1 |      ? |     0.000 |
| └─ NodeByIndexSeek [seek="p3"] |        1 |    1 |      1 |     0.000 |
+--------------------------------+----------+------+--------+-----------+
| Total                          |          |    2 |  1 + ? |     0.000 |
+--------------------------------+----------+------+--------+-----------+
```

`ProfileTable`'s **`Est.Rows` column sits immediately left of `Rows`**, so the
planner's prediction and the measured outcome are read as a pair on one line. That
is the point of the column and the reason for its position: a plan chosen on a bad
guess is otherwise indistinguishable from one chosen on a good guess. Both
incumbents arrange it the same way — Neo4j puts `Estimated Rows` immediately before
`Rows` in one `PROFILE` table, and PostgreSQL prints `(cost=… rows=…)` and
`(actual … rows=…)` on one line.

Here is the same pairing when the estimate is **wrong**, which is the case the
column exists for. The value queried falls outside the exact 32-entry
most-common-value list, so the planner falls back to the 1/NDV average and
under-predicts by an order of magnitude:

```
+--------------------------------+----------+------+----------+---------+-----------+
| Operator                       | Est.Rows | Rows |   DbHits | Removed | Time (ms) |
+--------------------------------+----------+------+----------+---------+-----------+
| Project                        |        - |   90 |        ? |         |     0.834 |
| └─ Filter                      |       ~9 |   90 |        ? |    3600 |     0.812 |
|    └─ NodeByLabelScan [Person] |     3690 | 3690 |     3690 |         |     0.080 |
+--------------------------------+----------+------+----------+---------+-----------+
| Total                          |          | 3870 | 3690 + ? |         |     0.834 |
+--------------------------------+----------+------+----------+---------+-----------+
```

Two columns **appear only when some operator in the plan carries their figure**, so
a plan with no filter, no expansion and nothing estimated renders exactly the four
columns `Operator`/`Rows`/`DbHits`/`Time (ms)`:

- **`Est.Rows`** — present when at least one operator carries an estimate. An
  operator with none renders `-`, and the `Total` cell is blank: estimates are
  per-operator predictions, and a sum over the few operators that have one would be
  a floor presented as a total.
- **`Removed`** — present when at least one operator removes rows. An operator that
  removes none leaves its cell **blank**, and the `Total` cell is blank too — no
  plan-wide total is claimed.

Note that a blank `Est.Rows` cell and a `-` are different: only the `Total` row is
blank, because it claims nothing; a data row always carries either a figure or the
`-` that says there is none.

Each is the **same walk** as its tree counterpart, not a second derivation of the
plan: `ExplainTable` and `ExplainLogical` share one traversal that performs the
index-seek substitutions, applies the reorderings — gated by the count store and,
since #2766, by the property statistics — and computes the estimates, and
`ProfileTable` and `Profile` render one captured measurement tree from one
execution. Neither pair can disagree about which access path runs.

Two things the table shows that the tree does not, and two it does not show:

- The **`Vars` column** lists the variables each operator exposes; no tree
  rendering prints them.
- Alignment makes two operators' figures directly comparable.
- The table has no room for the estimate's **provenance tag** or its certified
  error term. `Est.Rows` carries the number and one marker: a bare `40` is an
  exact maintained count, `~40` is a derived (statistics or heuristic) figure, and
  `-` means no estimate is available — either none is derivable for that operator
  shape, or the statistic behind it is absent or stale. A genuine estimate of
  **zero renders `0`**, never `-`: an operator the planner expects to emit no rows
  has a real estimate, and usually the interesting one. Reach for `ExplainLogical`
  when the provenance is what you need.
- `Est.Rows` is an **estimate in both tables**: even an "exact" cell states what
  the operator *would* read, never what it did. In `ExplainTable` nothing is
  executed at all; in `ProfileTable` the measured figure is `Rows`, in the column
  immediately to its right.
- The two tables' `Est.Rows` columns describe **different plans** — `ExplainTable`
  the logical one, `ProfileTable` the physical one — and agree, node for node,
  wherever a logical node has an operator of its own, the build-synthesised
  leaves named under `ExplainLogical` above included. They diverge in one
  direction only: a count-store leaf shows `1` in the physical table, while the
  aggregation it replaces has no estimate in the logical one.

`ProfileTable`'s `Total` line needs reading with care, because two of its three
cells are easy to mistake:

- **`Rows`** is every operator's emitted rows added together — a cost measure, not
  the result's row count. The result's row count is the **root** operator's
  `Rows`, on the table's first data line.
- **`DbHits`** is the sum of the operator cells that are FIGURES. A cell reading
  `?` was never counted and contributes nothing, and the Total then renders as
  `N + ?` to say so. Read `N + ?` as a **lower bound** on the query's
  storage-record reads. Even a plain `N` remains a lower bound, because property
  reads are not counted for any operator — see the note above.
- **`Removed`** has no `Total` cell at all — see the note above. Read the column
  operator by operator.
- **`Time (ms)`** is the whole query's elapsed time, because the root operator's
  time already includes every child's.

`ProfileTable` carries every caveat `Profile` carries: the query really runs and
its rows are discarded, a writing statement executes and commits as under
`RunInTx`, times are inclusive of
children, and an operator the instrumentation did not reach is marked
`(not measured)` rather than left to read as one that cost nothing.

### The `EXPLAIN` and `PROFILE` statement prefixes

A statement may be written with an `EXPLAIN` or a `PROFILE` prefix, which the
Cypher grammar accepts ahead of any query the grammar itself parses:

```cypher
EXPLAIN MATCH (n:Person) WHERE n.age > 30 RETURN n
```

```cypher
PROFILE MATCH (n:Person) WHERE n.age > 30 RETURN n
```

The two are syntactically identical and differ in **execution**:

- **`EXPLAIN` executes nothing.** It plans the statement and returns the
  statement's own column signature with **zero rows**. A side-effecting statement
  prefixed with `EXPLAIN` — `EXPLAIN MATCH (n) DETACH DELETE n` — leaves the
  graph untouched; the prefix diverts before any transaction is opened.
- **`PROFILE` executes the statement.** It returns the query's real rows, plus
  each operator's measured rows, db-hits, rows removed by its filter, and time.
  Inside an explicit transaction it reads what the transaction reads, its own
  uncommitted writes included.

#### Where the plan comes back

The plan is **not** returned as result rows. It travels beside the result:

| Surface | `EXPLAIN` | `PROFILE` |
|---|---|---|
| Go | `Result.Plan()` — an `*exec.PlanNode` | `Result.Profile()` — an `*exec.PlanNode` with measurements |
| Bolt | the `plan` field of the terminal SUCCESS, which the drivers surface as `ResultSummary.Plan()` | the `profile` field, surfaced as `ResultSummary.Profile()` |

At most one of the two is ever populated, which is what lets a reader tell the
planner's **estimates** apart from measurements of a run that happened. This is
the shape Neo4j returns, and it is the reason for it: a driver consuming
`EXPLAIN MATCH (n) RETURN n` expects the query's own column signature, and the
plan where its `ResultSummary` looks for one. Returning the rendered plan as a
one-column result set would have made it invisible to every driver.

On Bolt, each plan node's `args` map carries what the node has to say beyond its
name:

| `args` key | Present when | Meaning |
|---|---|---|
| `Details` | the operator has an inline detail | the scanned label, the expanded pattern |
| `EstimatedRows` | the planner estimated this operator | the predicted row count, on `plan` and on `profile` alike — an `EXPLAIN` ran nothing, so this is the only number it has |
| `EstimatedRowsSource` | `EstimatedRows` is present | `exact`, `stats` or `heuristic` — the provenance, which no reference implementation publishes |
| `RowsRemovedByFilter` | the operator reports rejections | the candidate rows it read and discarded |

Every one of them is **omitted rather than zeroed** when the figure does not exist,
which is the same rule that omits `dbHits` for an operator whose accesses nobody
counted and omits the page-cache keys GoGraph does not measure. `EstimatedRows` is
`EstimatedRows` because that is Neo4j's own argument name, so a driver written
against Neo4j finds it where it already looks.

Render a captured tree with `exec.RenderPlanNode`, which prints exactly what
`Engine.Explain` prints for the same statement — the prefix and the Go APIs share
one captured tree and one set of renderers.

```go gate:given=ctx,eng
r, err := eng.Run(ctx, "EXPLAIN MATCH (n:Person) RETURN n", nil)
// ...
fmt.Println(exec.RenderPlanNode(r.Plan()))
```

`EXPLAIN` renders the **physical** plan for a reading statement and the
**logical** plan for a writing one, exactly as `Engine.Explain` does and for the
same reason: a write's operators bind to an open transaction, and opening one is
precisely what `EXPLAIN` must not do.

Both prefixes carry the statement's **plan-time notifications** — the
Cartesian-product warning among them — so `EXPLAIN` surfaces the planner's
advisories without running the query, which is one of the things it is for.

`EXPLAIN` does **not** require parameters to be supplied: planning reads a
parameter's value only where an access-path gate needs it, and a plan is a useful
answer before anything is bound. `PROFILE` executes, so it requires them like any
other execution and reports `ParameterMissing` when one is absent.

#### Writes and schema statements

- **A writing `PROFILE` executes only where a write can.** On `RunInTx` (and
  `RunAny`, which routes a writing statement there) it runs in its own
  transaction; inside an explicit transaction (`ExplicitTx.Exec`) it joins that
  transaction and is committed or rolled back with it. Either way the
  instrumentation is installed by the write builder, the writes apply exactly
  once, and `Result.Counters()` equals the unprefixed statement's — the same
  contract `Engine.Profile` gives a writing statement. `Engine.Run` never writes:
  it refuses a writing `PROFILE` with the error it gives the unprefixed statement
  (`ErrWriteInReadOnlyTx`), and so does a read-only transaction.
- **Neither prefix may precede a schema statement** (`CREATE`/`DROP`
  `INDEX`/`CONSTRAINT`, `SHOW …`). Those are parsed by a separate, hand-written
  DDL parser that the Cypher grammar does not cover, so a prefixed schema
  statement is a **syntax error** — and therefore executes nothing, which is the
  property that matters.

`EXPLAIN` and `PROFILE` are **not reserved words**. They are recognised as a
prefix only at the very start of a statement, and remain usable as ordinary
identifiers everywhere else, as they are in Neo4j:

```cypher
MATCH (explain:Explain) RETURN explain.profile AS profile
```

---

## Spatial values: POINT

openCypher 9 defines no spatial type. GoGraph implements the `POINT` type and its
functions following the Neo4j Cypher 5 manual ("Values and types → Spatial
values", "Functions → Spatial functions", "Equality, ordering, and comparison of
value types"), rmp #2048.

A point lives in one of four coordinate reference systems (CRS), named by SRID:

| CRS            | SRID | Coordinates                                   |
|----------------|------|-----------------------------------------------|
| `cartesian`    | 7203 | `x`, `y`                                      |
| `cartesian-3d` | 9157 | `x`, `y`, `z`                                 |
| `wgs-84`       | 4326 | `longitude` (`x`), `latitude` (`y`), degrees  |
| `wgs-84-3d`    | 4979 | as `wgs-84`, plus `height` (`z`) in metres    |

```cypher
RETURN point({x: 2.3, y: 4.5}) AS p

RETURN point({longitude: 12.994341, latitude: 55.611784}) AS malmo

RETURN point({x: 3, y: 4}).srid AS srid, point({x: 3, y: 4}).crs AS crs
```

* **`point(map)`** builds a point from `x`/`y`[/`z`] or
  `longitude`/`latitude`[/`height`], with an optional `crs` (case-insensitive) or
  `srid`. Without either, latitude/longitude give `wgs-84` (or `wgs-84-3d` with a
  height) and x/y give `cartesian` (or `cartesian-3d` with a z). A null argument,
  coordinate, `crs` or `srid` returns null. A missing coordinate, a non-numeric
  coordinate, an unknown CRS, a `crs` and `srid` that disagree, or a coordinate
  count that does not match the CRS raises `ArgumentError`.
* **Components**: `p.x`, `p.y`, `p.crs` and `p.srid` on every point; `p.z` on a
  3D point; `p.longitude` and `p.latitude` on a WGS-84 point; `p.height` on a
  WGS-84 3D point. A component the point does not have is an error.
* **`point.distance(a, b)`** returns a float: Pythagoras for Cartesian points, in
  the points' units; for `wgs-84`, the haversine great-circle distance in metres
  over a sphere of radius 6 378 140 m; for `wgs-84-3d`, the haversine distance at
  the average height of the two points, combined with the height difference by
  Pythagoras. The manual does not print the radius: 6 378 140 m is the value that
  reproduces its examples (1269.9148706779097 m for its 3D example, matched to
  14 significant digits — Go's `math.Cos` differs from the C library's in the
  last bits — and 27842.0 after `round()` for Copenhagen–Malmö).
  `distance(a, b)`, the name used before Cypher 5, is an alias.
* **`point.withinBBox(p, lowerLeft, upperRight)`** returns whether `p` lies in the
  box, bounds included. For WGS-84, a `lowerLeft` longitude east of the
  `upperRight` one describes a box crossing the 180th meridian, and a `lowerLeft`
  latitude north of the `upperRight` one an empty box.
* A null argument to `point.distance` or `point.withinBBox` returns null, and so
  do points in different CRSs.

```cypher
RETURN point.distance(point({x: 2.3, y: 4.5}), point({x: 1.1, y: 5.4})) AS d

RETURN round(point.distance(point({longitude: 12.564590, latitude: 55.672874}), point({longitude: 12.994341, latitude: 55.611784}))) AS metres

RETURN point.withinBBox(point({longitude: 180, latitude: 55.66}), point({longitude: 179, latitude: 55.66}), point({longitude: -179, latitude: 55.70})) AS crossesAntimeridian
```

**Equality and ordering.** Two points are equal when they have the same SRID and
the same coordinates; points of different SRIDs are never equal. `<`, `<=`, `>`
and `>=` on points return null. `ORDER BY` places points after paths and before
the temporal types, orders points of different CRSs by SRID, and points of one
CRS by `x`, then `y`, then `z`. (The manual lists the SRID order as
"4326, 4979, 7302, 9157"; 7302 is a typo for 7203, and ascending SRID is the
rule it states.)

**Storage and Bolt.** A point is a property value (`lpg.PropPoint`), alone or in a
list, durable like any other value (see
[persistence.md](persistence.md)). Over Bolt a point is the `Point2D` structure
(tag `0x58`, fields `srid`, `x`, `y`) or the `Point3D` structure (tag `0x59`,
fields `srid`, `x`, `y`, `z`), both in results and as a `RUN` parameter.
Property indexes do not index points; an equality filter on a point property
returns the same rows with or without an index on that property.

## Temporal values

`date()`, `localtime()`, `time()`, `localdatetime()`, `datetime()` and `duration()` build a value from a
string, a component map or another temporal value, and return null for a null argument. Where the openCypher
TCK is silent they follow Neo4j 5. An argument that names no value raises an `ArgumentError`; it is never
moved to a neighbouring value nor turned into null.

**The current instant.** Without an argument, or with a map that holds only a `timezone`, `date`, `time`, `localtime`,
`localdatetime` and `datetime` give the current instant. A suffix names the clock.

| Form | Instant |
|---|---|
| `datetime()`, `datetime.statement()` and `timestamp()` | when the statement started: the same in all its rows and values |
| `datetime.transaction()` | when the transaction began: the same in all statements of an explicit transaction. Each batch of `CALL { … } IN TRANSACTIONS` is a transaction; a statement outside an explicit one is its own |
| `datetime.realtime()` | the clock of the host at each call: two rows can differ |

A statement that is repeated after a conflict keeps its instants. In Neo4j the first statement of an explicit
transaction has the instant of the transaction; here it has its own.

**Ranges.** They hold for strings and for maps.

| Field | Range |
|---|---|
| year | -999999999 to 999999999; with four digits in a string, or a sign and one to nine digits |
| month, day | 1 to 12, 1 to the last day of the month |
| week, day of the week | 1 to 53, 1 (Monday) to 7 |
| ordinal day | 1 to 365, or 366 in a leap year |
| quarter, day of the quarter | 1 to 4, 1 to 92 |
| hour, minute, second | 0 to 23, 0 to 59, 0 to 59: `24:00` and a leap second are errors |
| fraction of a second | up to nine digits |
| offset | -18:00 to +18:00 |
| duration | its length in seconds, a month being 2,629,746, fits in an Int64 |

A string with week 53 of a year of 52 weeks, or with a day past the end of its quarter, is an error. **A map
with the same fields is not**: as in Neo4j, `date({year: 2019, week: 53})` is 2019-12-30, a day of the first
week of 2020, and `date({year: 2021, quarter: 1, dayOfQuarter: 91})` is 2021-04-01.

**Strings.** Dates are `2020-02-29`, `2020-W09-6`, `2020-Q1-60` or `2020-060`, or the same without dashes,
and may stop after the year, the month, the week or the quarter. Times are `12:30:15.5` or `123015.5`, and may
stop after the hour or the minute. `T` stands between the two. An offset is `Z`, `+01`, `+0100` or `+01:00`,
with seconds where a historical zone has them, and a zone name follows it or stands alone, in brackets.
The result of `+`, `-`, `*`, `/` and `sum()` over durations has the same limit. A division by zero, `0.0`
included, and a NaN or infinite factor are errors; Neo4j gives `PT0S` for the floats.

Durations are `P1Y2M3W4DT5H6M7.5S`, units in that order and each once, or `P2012-02-02T14:37:21`.

**Maps.** A component is an Integer. Without a base value a date needs `year`, a time needs `hour`, and a
smaller unit needs the larger one; the components of a calendar, week, ordinal and quarter date do not mix. A
base value (`date`, `time` or `datetime`) supplies what the map leaves out, and its day becomes the last day of
a shorter month: `date({date: date('2020-01-31'), month: 2})` is 2020-02-29.

**Time zones.**

- A value without a zone is in UTC.
- `timezone` takes an offset `±HH:MM[:SS]`, the same after `UTC`, `GMT` or `UT`, or a name of the time zone database in
  any case. An unknown name is an error, and so are null, `EST`, `HST`, `MST`, `ROC`, `GMT+0` and `GMT-0`, which Neo4j does
  not know (`Etc/GMT+0` and `GMT0` are names),
  and an offset that the named zone does not have at that time (`+05:00[Europe/Lisbon]`).
- A time that a clock change skips moves forward by the length of the gap, and a time that it repeats is the
  first of the two, unless an offset selects the second.
- A time without a date takes the offset that a named zone has at the instant of the statement, or of the transaction in `time.transaction()`.
- The rules of a zone come from the file that the environment variable `ZONEINFO` names, else from the
  database of the host, else from a copy in the program, so a known zone resolves on every host. Dates before
  1970 can differ by host: some systems, Debian among them, keep the old times of zones that others have
  merged. Set `ZONEINFO` to pin one database.

**Components.** `d.year` reads a component of a temporal value. One that its kind does not have
(`localtime('10:00').year`, `d.foo`) is an error, and so is one that does not fit in an Integer, such as the
`milliseconds` of a duration of 9e18 seconds, where Neo4j wraps.

**Differences from Neo4j.** The names `UTC` and `UT` are not kept: `datetime({year: 2020, timezone: 'UTC'})` is written
`2020-01-01T00:00Z`, not `2020-01-01T00:00Z[UTC]`; the other names of UTC, such as `GMT` and `Zulu`, are. An offset
after `UTC` or `GMT` is kept without that prefix. A null date component gives null, and a null time component counts as left out.
`dayOfYear` is another name of `ordinalDay`, and `duration()` accepts `quarters`. Component names are
case-sensitive in the constructors. A `datetime` base keeps its instant in the hour that a zone repeats. After a
truncation to a part of a second, every given part of a second counts.

## Declared divergence: DateTime and Time are equal by instant

Two `DateTime` values, or two `Time` values, are **equal when they are the same instant**, whatever their offsets
and zone names. The adopted CIP2016-06-14 says so: zoned instants compare as if normalised to UTC, and are equal
when neither is before the other. **Neo4j 5 differs:** there another offset or zone is another value.

```cypher
RETURN datetime('2020-01-01T13:00:00+01:00') = datetime('2020-01-01T12:00:00Z') AS a,  // true; Neo4j: false
       time('13:00:00+01:00') = time('12:00:00Z') AS b,                                // true; Neo4j: false
       time('00:30:00+01:00') = time('23:30:00Z') AS c                                 // false
```

The offset of a `Time` is subtracted without wrapping at midnight, so the last two are a day apart.

* **One rule everywhere:** `=`, `IN`, a property map, a join, a seek in an index, `DISTINCT`, grouping, `MERGE` and
  UNIQUE constraints take the two for one value, inside lists too. `<=` and `>=` are true for them, and they tie in
  `ORDER BY`. A stored value keeps the offset and the zone it was written with.
* **`min` and `max`** of such values return the one with the smallest offset.
* **Values stored before:** a UNIQUE constraint of an earlier version accepted two such values side by side
  (rmp #4025). The creation of a UNIQUE constraint over them fails and names two of them, and so does a bulk load
  or a migration of such data. To find such pairs, in the old store with `v0.19.0` or in a store without
  the constraint:

```cypher
MATCH (n:Person) WITH n.born AS v, collect(id(n)) AS ids WHERE size(ids) > 1 RETURN v, ids
```

## Order of lists and durations

`x < y` over lists is `x[0] < y[0] OR (x[0] = y[0] AND` the same over the rest`)`: the first pair of elements that is
not equal decides, for `<`, `<=`, `>` and `>=`, and nothing after it is read. The shorter of two lists that are equal
so far is less.

* **A pair with null, or of values without an order** (`1` and `'a'`, two different maps) gives null:
  `[null, 1] < [1, 3]` and `[1, 5] < ['a', 3]` are null, `[1, null] < [2, null]` is true.
* **A number and NaN, or NaN and NaN,** are neither less nor equal, so all four are false: `[1] < [0.0/0.0]` and
  `[0.0/0.0] <= [0.0/0.0]` are false, `[1, 0.0/0.0] < [2, 0.0/0.0]` is true.

**Two durations have no order,** as in Neo4j, because a month and a day have no fixed length: the four operators over
two that differ are null, so a filter keeps no row. Over two that are equal `<=` and `>=` are true and `<` and `>` are
null. Durations are equal when their months, days, seconds and nanoseconds are, so `duration('P1D')` and
`duration('PT24H')` differ. To order durations by length, compare what `duration.inSeconds(a, a + d)` gives from a date
`a` of your choice:

```cypher
WITH datetime('2020-01-01T00:00Z') AS a, duration('P1D') AS x, duration('PT36H') AS y
RETURN duration.inSeconds(a, a + x).seconds < duration.inSeconds(a, a + y).seconds AS less    // true
```

`ORDER BY`, `min` and `max` have a total order: a duration by its months, then days, then seconds; null the last; NaN
the largest number. `DISTINCT` and grouping hold NaN to be equal to itself. All of it holds in lists too.

## Declared divergence: string ordering is by code point

`ORDER BY` on a string, and every string comparison with `<`, `<=`, `>`, `>=`,
orders by **Unicode code point**. This is deliberate, and it differs from Neo4j.
It is recorded here because nothing in the query result reveals it.

**The rule you can apply without reading the source.** Compare two strings
character by character; at the first position where they differ, the string whose
character has the smaller Unicode code-point value sorts first. If one string is a
prefix of the other, the shorter sorts first. (The implementation compares the
UTF-8 bytes, which is the same thing: UTF-8 is designed so that byte order equals
code-point order.)

**Where it differs from Neo4j.** Neo4j compares UTF-16 **code units**, because
that is what Java's `String.compareTo` does. The two rules agree for all of ASCII,
all of Latin-1, and in fact everything in the Basic Multilingual Plane below
U+E000. They disagree in exactly one situation:

> a **supplementary-plane** character (U+10000 and above) compared against a BMP
> character in the range **U+E000–U+FFFF**.

A supplementary character is stored in UTF-16 as a *surrogate pair* whose leading
unit lies in U+D800–U+DBFF. Because D800–DBFF is numerically **below** E000–FFFF,
Neo4j sorts every supplementary character before that BMP range, while GoGraph —
comparing the actual code points — sorts it after.

**Worked example.** Ordering `Z`, `a`, `e`, `z`, `é` (U+00E9), `ﬁ` (U+FB01, the
Latin small ligature fi), and `😀` (U+1F600, the grinning face):

| | result |
|---|---|
| **GoGraph** | `Z`, `a`, `e`, `z`, `é`, `ﬁ`, `😀` |
| **Neo4j** | `Z`, `a`, `e`, `z`, `é`, `😀`, `ﬁ` |

The single difference is the last two: GoGraph puts `😀` (U+1F600) after `ﬁ`
(U+FB01) because 1F600 > FB01, while Neo4j puts it first because its leading
surrogate U+D83D is below U+FB01. So **any `ORDER BY` over user text containing
emoji or other supplementary characters will differ between the two engines** —
and no query over ASCII or Latin-1 text ever will.

**Why it is deliberate, not an oversight.**

- The openCypher 2024.3 grammar **specifies no collation**, so neither order is
  non-conformant, and the TCK contains no scenario that discriminates them.
- UTF-16 code-unit order is an artefact of Java's internal string
  representation rather than a principled ordering: it places some
  supplementary characters *before* BMP characters that are numerically lower.
- Code-point order is load-bearing elsewhere in the engine. The string B-tree
  index is ordered by the same rule, which is what makes an equality on a
  string btree index answerable as the degenerate closed range `[v, v]` —
  no two distinct strings compare equal under a code-point order, so the range
  is exact. The same rule is what lets `STARTS WITH` be served as an interval:
  `STARTS WITH` is a code-point (UTF-8 byte) prefix test, and the index is laid
  out in that very order, so the matching keys are contiguous. Changing the
  collation would reach into the index layer, not just `ORDER BY`.

If your application needs locale-aware ordering (dictionary order, case-insensitive
order, language-specific rules), neither engine provides it: sort in the
application, or store a pre-computed sort key alongside the text and order by that.

The ordering is pinned by `TestStringOrdering_IsCodePointOrder`, including the
supplementary-plane boundary case, so it cannot change silently.

---

## Known limitations

The following constructs are not yet supported:

| Feature | Status |
|---|---|
| `CALL { … } IN TRANSACTIONS` options `CONCURRENT`, `ON ERROR`, `REPORT STATUS`; `EXPLAIN` or `PROFILE` of the statement | Not supported; the form `IN TRANSACTIONS [OF n ROWS]` is (see [CALL { … } IN TRANSACTIONS](#call----in-transactions)) |
| `CALL (a, b) { … }` variable scope clause, `OPTIONAL CALL { … }` | Not supported; rejected at parse time |

`EXISTS { … }`, `COUNT { … }` and `COLLECT { … }` subquery expressions and the
`CALL { … }` subquery clause are supported (see [WHERE](#where) and
[CALL { … } subqueries](#call----subqueries)).

The openCypher TCK execution suite is fully green: all 3897 scenarios pass
(100%), enforced by `tckExecutionBaseline` in `cypher/tck/runner_test.go`. For
the full divergence taxonomy, see [docs/tck/DIVERGENCES.md](tck/DIVERGENCES.md).

### Unrecognised characters are rejected

Any character outside the openCypher grammar is a syntax error. This matters
most for two spellings that a Neo4j user may reach for, because both used to be
accepted and answered *incorrectly*:

| Written | Result | Use instead |
|---|---|---|
| `WHERE n.v != 2` | Syntax error | `WHERE n.v <> 2` |
| `MATCH (n:!A)` | Syntax error | `MATCH (n) WHERE NOT n:A` |

`!=` is not an openCypher operator (`<>` is), and the label-negation syntax
`:!A` is a Neo4j 5 extension. Until GoGraph v0.10.0 the lexer discarded the `!`
and executed the remainder, so `!= 2` silently evaluated as `= 2` and `:!A`
silently matched exactly the `:A` nodes — the precise opposite of the intent, in
both cases with no error. The same applies to `#`, `&`, `?`, `@`, `~` and `\`
outside a string literal, and to an unterminated string literal.

In a string literal a backslash begins one of the escapes `\\`, `\'`, `\"`, `\b`, `\f`, `\n`, `\r`, `\t`, `\uXXXX` (two
of them for a surrogate pair) and `\UXXXXXXXX`; any other is a syntax error, so the regular expression `\d+` is
written `'\\d+'`. A line break in a string literal is part of the string.

An unrecognised character inside a string literal, a backtick-quoted identifier
or a comment is ordinary content and is unaffected:

```cypher
RETURN "a != b" AS s             // fine — inside a literal

MATCH (`we!rd`) RETURN 1         // fine — inside a quoted identifier

MATCH (n) RETURN n // uses != !  // fine — inside a comment

RETURN 'abc' =~ '[a-z]+'         // fine — =~ is openCypher
```

### String concatenation with `+`

When exactly one operand of `+` is a string and the other is a number, a
boolean or a temporal value, the other operand is converted with the
`toString()` rules and the two are concatenated in operand order, as Neo4j
Cypher 5 and Cypher 25 do (*String concatenation operators*):

```cypher
RETURN 't' + 1                       // → 't1'

RETURN 't' + 1.5                     // → 't1.5'

RETURN 't' + 1.0                     // → 't1.0'

RETURN 1 + 't'                       // → '1t'

RETURN 't' + true                    // → 'ttrue'

RETURN 'd' + date('2024-01-02')      // → 'd2024-01-02'

RETURN 't' + null                    // → null
```

`toString(v) = '' + v` holds for every kind `toString()` accepts. With a map, node,
relationship, path or point the statement fails with `InvalidArgumentType`. A list operand keeps the list
rule: `'x' + [1]` is `['x', 1]` and `[1] + 'x'` is `[1, 'x']`. The result is
charged against the per-evaluation string byte budget before it is allocated,
like string + string. Before rmp #3365 a mixed string + non-string expression
returned `null` (#1794).

### Concatenation operator `||`

`||` is the GQL concatenation operator (ISO/IEC 39075:2024 §20.23, also in Neo4j
Cypher 5 and Cypher 25). It concatenates two strings or two lists:

```cypher
RETURN 'Neo' || '4j'                 // → 'Neo4j'

RETURN 'Alpha' || ' ' || 'Beta'      // → 'Alpha Beta'

RETURN [1, 2] || [3, 4]              // → [1, 2, 3, 4]

RETURN [1, 2] || [3, null]           // → [1, 2, 3, null]

RETURN 'Neo' || null                 // → null
```

- **Precedence:** `||` has the precedence of `+` and `-` and is
  left-associative, so `'a' || 'b' + 'c'` is `('a' || 'b') + 'c'` = `'abc'`. It
  binds tighter than comparisons and `IN`.
- **Null:** a `null` operand yields `null`.
- **No conversion:** unlike `+`, `||` converts nothing. Any other operand pair —
  `'t' || 1`, `'t' || [1]`, `[1] || 't'` — fails with an
  `InvalidArgumentType` error, reported over Bolt as
  `Neo.ClientError.Statement.TypeError`.
- **Budget:** the result is charged against the per-evaluation string byte or
  list element budget before it is allocated, exactly as for `+`.

### Element identity: `id()` and `elementId()`

`id()` returns an integer identifier for a node or relationship, and `elementId()`
returns the same number as a decimal string: the openCypher and Neo4j replacement for
the deprecated `id()`. `null` in yields `null` out, and an argument that is neither a
node nor a relationship raises a typed error.

- The store gives each node and each relationship its identifier when it is created. It
  keeps it for its whole life, also when the store is opened again and when others are
  deleted.
- **An identifier is used again** for a new element some time after the deletion of the
  old one. Do not keep it beyond the transaction that read it: a later `WHERE id(n) = $id`
  can find another element, and a write then changes that one. The same holds for a node or
  relationship value that a Go program passes back as a parameter, because it stands for
  its identifier. To find an element again, give it a property with a UNIQUE constraint.
- A migration from v0.19.0 and an import give new identifiers.
- Node and relationship identifiers are counted apart: a node and a relationship can have
  the same number.

openCypher leaves the value of `id()` to the implementation; the TCK does not constrain it.

---

## See also

- [docs/bolt.md](bolt.md) — Bolt v5 server: connection, authentication, TLS
- [docs/benchmarks/cypher.md](benchmarks/cypher.md) — IC1–IC14 benchmark results
- [docs/metrics.md](metrics.md) — observability metrics exposed by the engine

---

## Release-time documentation checklist

At each release, re-review the four reference documents against the `CHANGELOG`
"Added" and "Changed" sections so that no behaviour-changing feature ships
undocumented:

- [docs/persistence.md](persistence.md)
- [docs/cypher.md](cypher.md) (this document)
- [docs/bolt.md](bolt.md)
- [docs/test-battery.md](test-battery.md)

Pay particular attention to changes that alter *observed behaviour* — new APIs,
new default limits, and new typed errors — since a user who hits such a change
consults the reference first.

### Every Go example here is compiled

`TestGuideGoBlocksCompile` (`internal/docscheck`) type-checks the ` ```go ` blocks of
this document and of the other guides against the module. A block must compile as a
reader copies it: a whole program, or statements that follow their own imports.
Mark a fragment that takes names from the text around it:

- ` ```go gate:given=ctx,eng ` declares the names; `givenTypes` in
  `internal/docscheck/go_blocks_test.go` holds their types, and packages need no
  import.
- ` ```go gate:skip=<reason> ` leaves the block unchecked, for a bare signature or
  code against another release.

### Every Cypher example here is executed

The ` ```cypher ` blocks in this document are **executable documentation**.
`internal/cypherdocgate` extracts every statement and runs it against a seeded
engine on each `make ci`, so a published example that stops working fails the
build. When editing this file, keep to these rules:

- **Statements are separated by a blank line.** Two statements on consecutive
  lines are read as one, which will not parse.
- **Comments use `//`.** `--` is not a Cypher comment; a line starting with it
  is a parse error, and a separate check rejects it.
- **Declare a fixture when the default does not fit.** The default seeds a
  small `:Person`/`:City` graph. Use ` ```cypher gate:fixture=schema ` for an
  example that needs pre-existing indexes or constraints, and
  ` ```cypher gate:fixture=empty ` for one that must start from nothing. The
  fixtures are defined in `internal/cypherdocgate/examples_test.go`.
- **Mark an example that is meant to be rejected.** Add
  `// gate:error=<substring of the expected error>` to it, as the unsupported
  `SHOW` forms above do. The gate then requires it to fail, and to fail for
  that reason.
- **Use `gate:skip=<reason>` only for a block that is genuinely not runnable**,
  and say why. There are currently none.


---

*Last reviewed: 2026-12-29 against commit `90faacfd` for the access mode over Bolt only (rmp #4161), and against `b146f72d`: the text that changed since `b581f3d6` was read again, and most of its examples were run; what the text says about commits and their errors, the size of values, the limit of streamed results and the memory of parallel scans was compared with the code. The other sections were not read again since `b581f3d6`. The gate runs every Cypher block. Figures with a date of their own were not measured again. If you edit code referenced by this document and do not update this footer, the doc-staleness lint will flag the PR.*
