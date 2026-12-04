# Third-party code: Dinkel

The packages under this directory are copied from **Dinkel**, a state-aware
Cypher query generator and fuzzer.

* Source: <https://github.com/CelineWuest/dinkel>
* Commit: `fd247df448edf2febbcf07728a145547d18187ee` (2025-04-15)
* Licence: MIT, Copyright (c) 2023 Celine Wüst. The full text is in
  [`LICENSE.md`](LICENSE.md), kept unchanged as the licence requires.

## What was copied

| Upstream path | Path here |
|---|---|
| `seed/*.go` | `seed/` |
| `translator/*.go` | `translator/` |
| `translator/helperclauses/*.go` | `translator/helperclauses/` |
| `models/opencypher/rootclause.go` | `models/opencypher/` |
| `models/opencypher/clauses/*.go` | `models/opencypher/clauses/` |
| `models/opencypher/config/*.go` | `models/opencypher/config/` |
| `models/opencypher/schema/*.go` | `models/opencypher/schema/` |

Upstream `_test.go` files, the DBMS drivers, the scheduler, the strategies and
the CLI were not copied.

## Changes made in GoGraph

1. Import paths rewritten from `github.com/CelineWuest/dinkel/...` to this
   directory's module path.
2. `config.Config.OpenCypher9LabelsOnly` added, and read in
   `clauses/util.go` `decideOnLabelMatchType`: when set, the generator never
   selects the GQL/Neo4j 5 label-expression syntax. The seed byte is still
   consumed, so the draw stream is unchanged.

Every other line is as upstream.
