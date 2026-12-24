# Prior Art

How GoGraph uses open-source projects that solve the problems it solves.
[`CLAUDE.md` § Prior art](../CLAUDE.md#prior-art) states the rule; this document
gives the reference list, the research method, and the copying rules.

## Principles

* **Do not reinvent.** Every analysis, feature, refactor, or non-trivial bug fix
  starts from the projects that already solve the problem, whole or in part.
* **Source code is the ground truth.** Documentation, papers, and posts state
  intent; read the code at a concrete version to learn what runs and what it costs.
* **More than one reference per component** wherever possible, so that strengths and
  weaknesses are compared, not inherited.
* **Evidence, not authority.** "Project X does it" never justifies a choice on its
  own; the component's objective does. Measure every claimed win in GoGraph: what is
  fast in C++ or on the JVM may lose in Go.
* **The specification wins.** openCypher conformance is governed by the
  specification and the TCK, never by an implementation.

## Research method

Before designing a component or fixing a non-trivial bug:

1. **State the objective** of the component: the problem, its role, its guarantees,
   its constraints (correctness, security, performance, durability, concurrency),
   then its concrete behaviours and acceptance criteria. Record them in the task log
   or in `docs/`.
2. **Select the projects that best solve the problem** — open and targeted, not a
   fixed list. Criteria: maturity, real adoption, active maintenance, engineering
   quality, documented design, production use, and the trustworthiness of the
   contribution sought; never popularity alone. Prefer projects whose licence
   allows direct copying, then study-only projects. The identification is verified,
   never presumed.
3. **Study primary sources** at a concrete version or tag: source code, design
   documents, ADRs, papers, issues, and pull requests. Understand **why** the
   decision was taken.
4. **Establish the performance ceiling** when performance matters: the optimal time
   and space complexity, and whether a real implementation reaches it. For every
   hot-path structure compare at least two candidates with measured or cited
   trade-offs.
5. **Analyse both sides:** what serves this component and why; what does not and
   what it would break here; the trade-offs accepted; the reference's premises
   (scale, language, concurrency model, durability needs, runtime) and whether they
   hold here; what the project **abandoned**, and why.
6. **Decide for GoGraph** under correct → secure → fast. An adaptation or synthesis
   is expected; rejecting every reference is allowed when reasoned.
7. **Record** the decision, the alternatives, the sources (project, version or
   commit, file), and the reasoning as an `rmp` `DECISION`, a code comment, or a
   `docs/` entry. Insights of lasting value go to `docs/`.
8. **Measure** in GoGraph when the impact is measurable.

Mandatory consultations: when fixing a bug (how the references handle the case,
and their fix and regression test), when validating doubtful behaviour, and when
designing an algorithm or data structure.

## Reference projects

| Project | Licence | Use | Reference for |
|---|---|---|---|
| **Neo4j** | GPLv3 (Community) | study only | Canonical LPG database: Cypher planner and semantics, record store, transactions and locks, indexes and constraints, Bolt, embedded mode |
| **Memgraph** | BSL 1.1 | study only | In-memory LPG: graph representation, MVCC deltas, execution, snapshots and WAL |
| **Kùzu** | MIT | copy | Embedded graph database with Cypher: closest in purpose to GoGraph (columnar storage, factorised execution). Verify the repository's maintenance status before relying on recent code |
| **Pebble** | BSD-3-Clause | copy | Go storage engine: WAL, concurrency, allocation discipline, crash testing through its strict in-memory `vfs` |
| **bbolt** | MIT | copy | Embedded Go B+tree store: transactions, page layout, embedded API |
| **Badger** | Apache-2.0 | copy | Embedded Go key-value store: MVCC, value log, concurrency |
| **SQLite** | Public domain | copy | Canonical embedded engine: recovery, crash testing, API design |
| **DuckDB** | MIT | copy | Embedded columnar engine: vectorised push-based execution, morsel parallelism, optimiser |
| **ClickHouse** | Apache-2.0 | copy | Columnar storage and execution: block processing, encodings, late materialisation, aggregation |
| **PostgreSQL** | PostgreSQL (permissive) | copy | WAL and recovery, MVCC visibility, buffer management, cost-based planner, B-tree, isolation levels |
| **MariaDB / InnoDB** | GPLv2 | study only | Storage-engine abstraction, redo/undo, group commit, durability settings |

* **Neo4j and Memgraph** carry particular weight on graph-database behaviour,
  architecture, and performance.
* **Kùzu, SQLite, DuckDB, and Neo4j's embedded mode** are the references for the
  embedded model: a library inside the host process.
* **Pebble, bbolt, and Badger** show how storage techniques perform in Go itself.

### Beyond the list

Any other open-source project may be used when it solves a problem GoGraph has and
its implementation can be verified in its code. Examples: RocksDB and LevelDB
(storage, recovery); Apache Arrow, Parquet, Velox (columnar layout and encoding);
Apache AGE (graph on a relational engine, Apache-2.0); FalkorDB (sparse-matrix graph
engine, SSPL — **study only**); the Go standard library and well-regarded Go modules
(idiom, allocation behaviour; search them on <https://pkg.go.dev>). Choose by
problem, not by fame. Closed-source products are never references: their code
cannot be verified.

## Copying code

* **Allowed** when the licence is compatible with MIT and the code is useful. Whole
  files or blocks may be copied, and code in another language may be ported to Go
  under the same rules.
* **Forbidden** from copyleft or source-available code: Neo4j (GPLv3), MariaDB and
  InnoDB (GPLv2), Memgraph (BSL 1.1), FalkorDB (SSPL). Take the insight and
  re-implement it.
* **When compatibility is in doubt, ask the user**, naming the licence.
* **Licence obligations:** keep the required copyright and licence notice in the
  copied file or in `THIRD_PARTY_NOTICES`, with the source repository, commit, and
  path. Confirm the licence in the source repository at the copied version.
* **Copied code becomes GoGraph code:** idiomatic Go, project conventions, every
  compliance mandate, tests. It evolves freely; the original need not be preserved.
* **Never copy a decision you cannot explain** for this component.
