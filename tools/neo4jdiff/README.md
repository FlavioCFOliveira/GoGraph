# neo4jdiff — differential Cypher fuzzing against Neo4j

`neo4jdiff` runs the same generated Cypher statements against a reference
Neo4j server (over Bolt) and against GoGraph (in process), and reports every
statement on which the two disagree. It is a test harness, not part of the
GoGraph module (rmp #3040).

## Why a separate module

The harness needs `github.com/neo4j/neo4j-go-driver/v5`. Keeping it in its own
module (`tools/neo4jdiff/go.mod`, with `replace` onto the repository root) keeps
that dependency, and Dinkel's `logrus` and `reprint`, out of the GoGraph
module's `go.mod`. `go test ./...` at the repository root does not enter this
directory.

## How it works

* **Generator.** `internal/dinkel` is a copy of the state-aware generator of
  [Dinkel](https://github.com/CelineWuest/dinkel) (MIT); see
  `internal/dinkel/NOTICE.md` for the source commit, the files copied and the
  two changes made. The harness uses Dinkel's plain openCypher model, never
  generates temporal or spatial property types, and restricts label expressions
  to openCypher 9 (`internal/gen`).
* **State awareness.** Before each statement the generator reads the reference
  database's labels, relationship types and a sample of property values
  (`target.Neo4j.Snapshot`, no APOC needed), as Dinkel's own Neo4j driver does.
* **Sequences.** A campaign is a series of statement sequences. Sequence `i`
  starts on two empty databases with generator seed `seed + i`, so each is
  reproducible alone. A sequence ends at its first divergence, error, timeout
  or generator abort, so a state difference never cascades.
* **Comparison.** Two outcomes agree when both succeed with the same column
  names and the same multiset of rows, or when both fail. Rows are rendered
  canonically (`internal/canon`): entities by labels/type and properties, never
  by identity; floats to 15 significant digits. Row order and error messages
  are not compared. A sum of integers that leaves Int64 is counted as
  `sumOverflows` and not as a divergence: Neo4j returns a float, GoGraph the exact
  integer, or an error when the total does not fit.
* **Crash isolation.** Each sequence runs in a child process. A GoGraph fault
  the runtime cannot recover (a stack overflow) kills only the child; the parent
  reports it as `gograph-crash` with the statement the child journalled.

Divergence kinds: `gograph-crash`, `gograph-hang`, `gograph-panic`,
`gograph-error-only`, `reference-error-only`, `columns`, `rows`.

## Running

Run a Neo4j Community server on localhost only, then:

```bash
cd tools/neo4jdiff
go build -o /tmp/neo4jdiff .
/tmp/neo4jdiff -password-file <file> -seed 3040 -sequences 300 -statements 8 \
  -budget 10m -out report.json -gograph-rev "$(git rev-parse HEAD)"
```

### The scope profile

`-scope N` runs `N` statements of `internal/testfw/cyphergen`'s scope profile
instead of Dinkel's: statements that bind, drop, shadow and reuse variables. Each
goes to GoGraph, to Neo4j and to the reference evaluator, over the same small
graphs, and each engine is compared with the evaluator by entity identity.

| Verdict | Meaning |
|---|---|
| `DEFECT` | GoGraph differs, Neo4j agrees with the evaluator |
| `DIALECT` | Neo4j differs, GoGraph agrees with the evaluator |
| `EVALUATOR` | both differ: check the evaluator against openCypher 9 |

Statements that Neo4j is known to answer otherwise than openCypher 9 are counted
by reason and not listed (`ScopeQuery.Neo4jDiffers`). The run creates and deletes
only nodes with its own label, so the database may hold other data; the default
campaign deletes every node.

```bash
SCOPE=2000 NEO4J_PASSWORD_FILE=<file> make testfw-neo4jdiff
```

## Tests

```bash
cd tools/neo4jdiff
go test -race ./...
```

`TestParent_AgainstNeo4j` drives the whole parent/child path against a live
server and is skipped unless `NEO4JDIFF_URI` and `NEO4J_PASSWORD` are set.
