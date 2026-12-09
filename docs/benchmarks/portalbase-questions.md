# Portal BASE question catalogue — 100 measured questions

Question catalogue for rmp #3300 (sprint 380). It fixes the 100 questions that
the `portalbase` task family executes over the Portal BASE graph, each one a
measured task, in the manner of Lucene's benchmark module: a fixed, versioned
workload whose answers are digested and whose timings are compared run to run.

The questions are chosen **first for their relevance to people who analyse
public procurement**, above all for investigative and journalistic work; the
technical coverage (index seeks, scans, expansions, paths, algorithms, writes)
is a constraint on the set, not the selection criterion. Questions 9–22 are the
user's twelve examples. **49 questions look for fraud, collusion and
irregularity signals** (all of section 8, Q015, Q016, and seven questions of
section 9; column `RF` of the coverage matrix):
patterns that a flat, single-table query struggles to detect and that a graph
expresses directly.

This document states the questions, the queries, and the GoGraph parts they
exercise. It does not report results: measured figures belong to the run
outputs (`docs/benchmark-framework.md` § 6).

## 1. Scope and conventions

* **Graph model.** Every query is written against the model of
  `docs/benchmarks/portalbase-dataset.md` § 5 as implemented by
  `bench/perf/tasks/portalbase/load.go`: 33 labels, 39 relationship types, the
  property names stored by the loader, and the schema of § 5.4
  (`SchemaStatements` in `bench/perf/tasks/portalbase/family.go`).
* **Reference data.** The 2012–2014 reference subset
  (`bench/perf/scripts/portalbase/ingest-3y.bench`): contracts of 2012, 2013
  and 2014 plus the entity registry. Links to records outside the subset follow
  the unresolved-link rules of the dataset document § 3.4.
* **Language.** Queries are openCypher 9 unless marked **[ext]**: a construct
  GoGraph supports beyond openCypher 9 (`EXISTS {}`, `COUNT {}`, `CALL {}`
  subqueries). Questions that openCypher cannot express (graph algorithms) call
  the GoGraph Go API, cited by file.
* **Determinism.** Every `ORDER BY` ends with a unique key (`key`,
  `contractId`), so that a `LIMIT` and the digest are deterministic.
  Algorithm outputs are digested as stated in section 9.1.
* **Signals, not proof.** A hit of a red-flag question marks a case **for
  investigation**. It is never evidence of fraud, collusion or illegality: the
  data has registration errors, legitimate exceptions exist for every pattern,
  and every threshold below is a parameter.

| Section | Questions | Count |
|---|---|---:|
| A — Lookups and dossiers | Q001–Q008 | 8 |
| B — Spending analysis (user examples Q009–Q022) | Q009–Q030 | 22 |
| C — Geography | Q031–Q036 | 6 |
| D — Market structure and competition | Q037–Q044 | 8 |
| E — Fraud, collusion and irregularity signals | Q045–Q084 | 40 |
| F — Paths, similarity and graph algorithms | Q085–Q096 | 12 |
| G — Writes | Q097–Q100 | 4 |

### 1.1 Recurring definitions

| Term | Definition in the graph |
|---|---|
| Awarding entity (buyer) | `(c:Contract)-[:AWARDED_BY]->(b:Entity)` |
| Supplier (winner) | `(c:Contract)-[:AWARDED_TO]->(s:Entity)` |
| Bidder | `(c:Contract)-[:HAD_BIDDER]->(x:Entity)` (recorded for 879 528 of 2 309 350 contracts) |
| Awarded value | `c.price` (`precoContratual`, NOT NULL) |
| Paid value | `c.effectivePrice` **only when `c.closeDate IS NOT NULL`** (§ 10, I-2) |
| Direct award | `(c)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType) WHERE toLower(pt.name) STARTS WITH 'ajuste direto'` |
| Year | `c.year` (`Ano`, the signing year of the file) |
| Contract date | `c.signingDate` (`dataCelebracaoContrato`; absent in 42 167 contracts) |
| Duration | `c.executionDays` (`prazoExecucao`, days) |
| Place of execution | `(c)-[:EXECUTED_IN]->(l)`, `l` a `Municipality`, `District` or `Country`; `(Municipality)-[:PART_OF]->(District)-[:PART_OF]->(Country)` |
| Natural person | `Entity` with a NIF whose first digit is `1`, `2` or `3`, or whose prefix is `45` (§ 10, I-5) |
| CPV division | the root of a CPV chain: `(v)-[:PARENT*0..7]->(d:CPV) WHERE NOT (d)-[:PARENT]->()` |
| Sentinel entity | `Entity {key: 'unidentified'}`: occurrences with neither NIF nor name; excluded from every network question |

### 1.2 Legal thresholds used as parameters

Contract-splitting and legality questions compare values with the ceilings of
direct award under the Portuguese Public Contracts Code (CCP, Decreto-Lei
n.º 18/2008) **as in force in 2012–2014**. The values below are fixed constants
of the queries (section 3), to be confirmed against the consolidated CCP text of
that period before any finding is published:

| Name | Value | Meaning |
|---|---:|---|
| `$goodsCeiling` | 75 000 € | direct award, goods and services (CCP art. 20.º, n.º 1, a), 2008 wording) |
| `$worksCeiling` | 150 000 € | direct award, public works (CCP art. 19.º, a), 2008 wording) |
| `$simplifiedCeiling` | 5 000 € | simplified direct award (CCP art. 128.º, 2008 wording) |

### 1.3 Red-flag indicator sources

Each red-flag question names the indicator it implements. Sources:

| Id | Source |
|---|---|
| **OCP** | Open Contracting Partnership, *Red Flags in Public Procurement: A guide to using data to detect and mitigate risks* (2024), as implemented by the open-source Cardinal library (`cardinal.readthedocs.io`). Codes cited only where verified in Cardinal's indicator list: `R003` Short submission period, `R018` Single bid received, `R024` Price close to winning bid, `R025` Excessive unsuccessful bids, `R048` Heterogeneous supplier. |
| **OECD** | OECD, *Guidelines for Fighting Bid Rigging in Public Procurement* (2009): bid-rigging schemes (cover bidding, bid suppression, bid rotation, market allocation) and the checklist of suspicious bidding patterns. |
| **GTI** | Fazekas, Tóth and King, "An Objective Corruption Risk Index Using Public Procurement Data", *European Journal on Criminal Policy and Research* 22 (2016): single bidding, non-open procedure, decision period, buyer–supplier concentration; the same family of indicators is published by the Government Transparency Institute on opentender.eu. |
| **NET** | Wachs, Fazekas and Kertész, "Corruption risk in contracting markets: a network science perspective", *International Journal of Data Science and Analytics* 12 (2021): corruption risk concentrated in buyer–supplier network communities. |
| **EU** | Directive 2014/24/EU: art. 5(3) (no subdivision of a procurement to avoid thresholds), art. 72 (modification of contracts during their term). |

Where no catalogue code was verified, the indicator is named by its concept
only.

## 2. Execution model

* **Task types** (`bench/perf/tasks/portalbase/questions.go`):
  * `PortalBaseQuestions` (serial, fixture build, unit `row`) runs once per
    store after `PortalBaseOpen` and `PortalBaseSchema`. It builds the
    parameter pools (section 3) and the projections P1 and P2 (section 9.1);
    its count is the rows read. Its `Verify` records the baseline node count of
    every label and relationship count of every type, which Q100 must restore.
  * `PortalBaseQuestion(id: "Qnnn")` (unit `question`) runs one read or
    algorithm question; it may run in parallel blocks.
  * `PortalBaseWrite(id: "Qnnn")` (serial, unit `question`) runs one write
    question (section 10); the script binder refuses it inside a parallel
    block.
* **One execution.** `SetupWorker` draws the parameters and runs a question's
  one-off preparation (unmeasured); `Do` runs the query, reading every row, or
  the algorithm call, and counts 1; `Verify` digests the result (unmeasured);
  `Teardown` compares the digest with the section's golden file at scale
  `tiny` (the synthetic sample). Read questions use `Engine.Run`; write
  questions use `Engine.RunInTx`, because `Engine.Run` rejects write clauses
  (`cypher/api.go`, `cypher/run_rejects_write_test.go`).
* **Digest.** Rows are rendered by content, floats at 9 significant digits. A
  result whose order is defined (a final `ORDER BY` on a unique key, or one
  row) is digested in order; list columns whose element order is undefined
  (Q073 `nifs`) are digested as multisets of elements.
* **Scripts** (`bench/perf/scripts/portalbase/`). `questions.bench` runs each
  of the 100 questions once with feed item 0, one record per question. Two
  sweep scripts run the read and algorithm questions in parallel blocks, each
  worker once per level with its own feed item, split by class (a user
  decision, rmp sprint 380): a question is **analytical** when its
  single-worker latency was 1 s or more in run 2 of `questions.bench` on
  2012–2014 (HEAD `f36e37b`), **interactive** otherwise.
  * `questions-sweep-interactive.bench` runs the 67 interactive questions at
    1, 8, 64, 256 and 1024 workers, then the write questions after the reads
    of every level.
  * `questions-sweep-analytical.bench` runs the 29 analytical questions (Q017,
    Q019, Q021, Q025, Q032, Q033, Q044, Q047, Q048, Q052, Q053, Q055, Q059,
    Q060, Q061, Q063, Q067, Q069, Q071, Q072, Q074, Q075, Q076, Q077, Q078,
    Q079, Q084, Q086, Q087) at 1, 8 and 64 workers, and no write question.

  Where they run, the write questions (section 10) run last, in their own
  serial block, and Q100 restores the graph (section 2.1). Every script runs
  at scale `tiny` on the synthetic sample, where every result is checked
  against the golden files.
* **Unit.** One execution of a question is one `question`.

### 2.1 Write isolation

Write questions touch only a reserved namespace that no read question reads:
the label `RedFlag`, the relationship type `FLAGGED_AS`, the contract
properties `reviewStatus` and `reviewedOn`, and contracts whose `contractId`
starts with `bench-`. Q100 deletes every one of them, so a read question gives
the same digest before and after the write block.

## 3. Parameter pools and feeds

`PortalBaseQuestions` runs each pool query once per store and keeps the rows in
order (`bench/perf/tasks/portalbase/questions_pools.go`). A question draws its
parameters from `feed.NewParams(seed ^ fnv64a(id), bounds, 0)`
(`bench/perf/feed/feed.go`): an execution takes item `Iter·Width + Index` of the
feed, a tuple of indexes, one per pool, bounded by the pool sizes. The draw
depends only on the script seed, the question and the worker, so two runs with
one seed ask the same questions.

| Pool | Query (or rule) | Used by |
|---|---|---|
| `BUYERS` | `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WHERE b.key <> 'unidentified' WITH b, count(c) AS n ORDER BY n DESC, b.key LIMIT 200 RETURN b.key AS key` | buyer-parameter questions |
| `MID_BUYERS` | same as `BUYERS` with `WHERE n >= 20 AND n <= 200` before `ORDER BY`, `LIMIT 200` | Q087 (bounded neighbourhood) |
| `SUPPLIERS` | as `BUYERS` over `AWARDED_TO` | supplier-parameter questions |
| `CONTRACTS` | `MATCH (c:Contract) RETURN c.contractId AS id ORDER BY id` | Q001, Q002 |
| `MODIFIED` | `MATCH (c:Contract)-[:MODIFIED_BY]->() RETURN DISTINCT c.contractId AS id ORDER BY id` | Q008 |
| `ANNOUNCED` | `MATCH (a:Announcement)<-[:ANNOUNCED_IN]-() RETURN DISTINCT a.announcementId AS id ORDER BY id` | Q007 |
| `NIFS` | `MATCH (e:Entity) WHERE e.nif IS NOT NULL RETURN e.nif AS nif ORDER BY nif` | Q003 |
| `NAMES` | `name` of every entity in `BUYERS` and `SUPPLIERS`, sorted, duplicates removed | Q004 |
| `YEARS` | `MATCH (c:Contract) RETURN DISTINCT c.year AS y ORDER BY y` | year-parameter questions |
| `WINDOWS` | for year `y` of `YEARS` and month `m` in 1–12: `$from = date({year: y, month: m, day: 1})`, `$to = $from + P3M − P1D` | date-window questions |
| `DISTRICTS` | `MATCH (d:District) RETURN d.key AS key ORDER BY key` | Q031 |
| `CPVS` | `MATCH (:Contract)-[:CLASSIFIED_AS]->(v:CPV) WITH v, count(*) AS n ORDER BY n DESC, v.code LIMIT 100 RETURN v.code AS code` | Q030 |
| `PAIRS` | two distinct indexes into `SUPPLIERS` (a `SUPPLIERS` draw, then a draw of a different element of the same pool) | Q085, Q086 |

**Scalar parameters are fixed query constants.** Thresholds, tolerances and
limits (`$limit`, `$minContracts`, `$goodsCeiling`, …) are neither task nor
query parameters: each is written into the query text with the value its
question lists. In the queries below, a `$name` that the question lists with a
value (`$limit` = 50) stands for that constant; only values drawn from a pool
are query parameters. Three questions draw a scalar from the feed item instead
of a pool: Q027 (the value band, section 5) and Q097–Q099 (section 10).

A question without a pool takes no parameter, so every execution returns the
same result: its golden entry is item 0 only, and a script checks every one of
its executions against that entry.

## 4. Section A — Lookups and dossiers (Q001–Q008)

### Q001 — Contract by identifier

What is contract `$contractId`: object, value, date and year?

* **Purpose:** the entry point of every investigation, the Portal BASE contract page.
* **Parameters:** `$contractId` from `CONTRACTS`.
* **Exercises:** `SEEK-U`

```cypher
MATCH (c:Contract {contractId: $contractId})
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded,
       c.signingDate AS signed, c.year AS year
```

### Q002 — Contract dossier

Who bought, who won, under which procedure, for what, where, and was it modified?

* **Purpose:** one-screen dossier of a contract with every party and classification.
* **Parameters:** `$contractId` from `CONTRACTS`.
* **Exercises:** `SEEK-U`, `EXPAND`, `OPT`, `COMP`, `RELIDX`

```cypher
MATCH (c:Contract {contractId: $contractId})-[:IN_PROCEDURE]->(p:Procedure)
OPTIONAL MATCH (p)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
RETURN c.contractId AS contract, pt.name AS procedureType,
       [(c)-[:AWARDED_BY]->(b:Entity) | b.name] AS buyers,
       [(c)-[:AWARDED_TO]->(s:Entity) | s.name] AS suppliers,
       [(c)-[:HAD_BIDDER]->(x:Entity) | x.key] AS bidders,
       [(c)-[:OF_CONTRACT_TYPE]->(t:ContractType) | t.name] AS types,
       [(c)-[r:CLASSIFIED_AS]->(v:CPV) | [v.code, r.value]] AS cpvs,
       [(c)-[:EXECUTED_IN]->(l) | coalesce(l.name, l.key)] AS places,
       [(c)-[:MODIFIED_BY]->(m:Modification) | [m.modificationKey, m.newPrice]] AS modifications
```

### Q003 — Entity by tax number

Which entity holds NIF `$nif`, and under how many name variants does it appear?

* **Purpose:** resolve a company or body from its NIF, the key journalists hold.
* **Parameters:** `$nif` from `NIFS`.
* **Exercises:** `SEEK-H`, `COMP`

```cypher
MATCH (e:Entity)
WHERE e.nif = $nif
RETURN e.key AS key, e.name AS name, size(e.names) AS nameVariants
```

### Q004 — Entity by name

Which entities carry the exact name `$name`?

* **Purpose:** find an entity when only its name is known.
* **Parameters:** `$name` from `NAMES`.
* **Exercises:** `SEEK-H`

```cypher
MATCH (e:Entity {name: $name})
RETURN e.key AS key, e.nif AS nif
ORDER BY key
```

### Q005 — Entity role profile

In how many contracts does entity `$entity` appear as buyer, supplier, bidder,
invited entity and subcontractor, and how many registry rows describe it?

* **Purpose:** see at a glance every role an entity plays in public procurement.
* **Parameters:** `$entity` = key drawn from `BUYERS` or `SUPPLIERS` (alternating draws).
* **Exercises:** `SEEK-U`, `COMP`

```cypher
MATCH (e:Entity {key: $entity})
RETURN e.key AS key,
       size([(e)<-[:AWARDED_BY]-(c:Contract) | c]) AS asBuyer,
       size([(e)<-[:AWARDED_TO]-(c:Contract) | c]) AS asSupplier,
       size([(e)<-[:HAD_BIDDER]-(c:Contract) | c]) AS asBidder,
       size([(e)<-[:INVITED]-(c:Contract) | c]) AS asInvited,
       size([(e)<-[:SUBCONTRACTED_TO]-(m:Modification) | m]) AS asSubcontractor,
       size([(e)<-[:DESCRIBES]-(r:RegistryEntry) | r]) AS registryRows
```

### Q006 — Name variants of an entity

Under which names has entity `$entity` been registered?

* **Purpose:** expose aliases and typos that hide an entity's footprint.
* **Parameters:** `$entity` from `SUPPLIERS`.
* **Exercises:** `SEEK-U`, `COMP`, `TOPK`

```cypher
MATCH (e:Entity {key: $entity})
UNWIND e.names AS variant
RETURN variant
ORDER BY variant
```

### Q007 — Announcement with its contracts and history

Which contracts came out of announcement `$announcementId`, and which earlier
announcements does it continue?

* **Purpose:** follow a tender from notice to contracts, including re-launches.
* **Parameters:** `$announcementId` from `ANNOUNCED`.
* **Exercises:** `SEEK-U`, `EXPAND`, `OPT`, `VARLEN`, `COMP`

```cypher
MATCH (a:Announcement {announcementId: $announcementId})
OPTIONAL MATCH chain = (a)-[:PRECEDED_BY*1..10]->(prev:Announcement)
WITH a, max(length(chain)) AS earlierNotices
RETURN a.announcementId AS announcement, a.basePrice AS basePrice, earlierNotices,
       [(a)<-[:ANNOUNCED_IN]-(c:Contract) | [c.contractId, c.price]] AS contracts
```

### Q008 — Modification history of a contract

Which modifications did contract `$contractId` receive, on what grounds and at what price?

* **Purpose:** reconstruct how a contract changed after award.
* **Parameters:** `$contractId` from `MODIFIED`.
* **Exercises:** `SEEK-U`, `EXPAND`, `OPT`, `TOPK`

```cypher
MATCH (c:Contract {contractId: $contractId})-[:MODIFIED_BY]->(m:Modification)
OPTIONAL MATCH (m)-[:HAS_MODIFICATION_GROUND]->(g:ModificationGround)
RETURN m.modificationKey AS modification, m.date AS date, m.newPrice AS newPrice,
       m.newExecutionDays AS newDays, g.text AS ground
ORDER BY modification
```

## 5. Section B — Spending analysis (Q009–Q030)

Q009–Q022 are the user's examples, in the user's order; the Portuguese wording
is given in italics.

### Q009 — Value awarded to a supplier in a year (user example 1)

*Valor adjudicado a uma entidade no ano X.* How much was awarded to supplier
`$supplier` in year `$year`?

* **Purpose:** a supplier's public-sector income in one year.
* **Parameters:** `$supplier` from `SUPPLIERS`, `$year` from `YEARS`.
* **Exercises:** `SEEK-U`, `EXPAND`, `FILTER`, `AGG`, `MONEY`

```cypher
MATCH (s:Entity {key: $supplier})<-[:AWARDED_TO]-(c:Contract)
WHERE c.year = $year
RETURN count(c) AS contracts, sum(c.price) AS awarded
```

### Q010 — Value awarded by an authority in a year (user example 1, buyer reading)

How much did authority `$buyer` award in year `$year`?

* **Purpose:** an authority's procurement spending in one year (the second reading of example 1, § 11 I-1).
* **Parameters:** `$buyer` from `BUYERS`, `$year` from `YEARS`.
* **Exercises:** `SEEK-U`, `EXPAND`, `FILTER`, `AGG`, `MONEY`

```cypher
MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)
WHERE c.year = $year
RETURN count(c) AS contracts, sum(c.price) AS awarded
```

### Q011 — Authorities that awarded to a supplier between two dates (user example 2)

*Que entidades adjudicaram contratos à entidade Y entre duas datas.* Which
authorities awarded contracts to `$supplier` between `$from` and `$to`?

* **Purpose:** map who buys from a company over a period.
* **Parameters:** `$supplier` from `SUPPLIERS`; `$from`, `$to` from `WINDOWS`.
* **Exercises:** `SEEK-U`, `RANGE`, `EXPAND`, `AGG`, `TOPK`, `TEMP`

```cypher
MATCH (s:Entity {key: $supplier})<-[:AWARDED_TO]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate >= $from AND c.signingDate <= $to
RETURN b.key AS buyer, b.name AS name, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY awarded DESC, buyer
```

### Q012 — Authorities with the most direct awards (user example 3)

*Entidades com mais contratos por ajuste direto.* Which authorities signed the
most direct-award contracts?

* **Purpose:** rank the heaviest users of non-competitive procedures.
* **Parameters:** `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`

```cypher
MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto'
RETURN b.key AS buyer, b.name AS name, count(c) AS directAwards, sum(c.price) AS value
ORDER BY directAwards DESC, buyer
LIMIT $limit
```

### Q013 — Authority with the most contracts in a year (user example 4)

*No ano Y, a entidade com mais contratos adjudicados.* Which authority awarded the most contracts in `$year`?

* **Purpose:** identify the year's most active buyer.
* **Parameters:** `$year` from `YEARS`.
* **Exercises:** `RANGE`, `EXPAND`, `AGG`, `TOPK`

```cypher
MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.year = $year
RETURN b.key AS buyer, b.name AS name, count(c) AS contracts
ORDER BY contracts DESC, buyer
LIMIT 1
```

### Q014 — Authority with the highest value in the last two years (user example 5)

*Entidade com maior valor nos últimos 2 anos.* Which authority awarded the most
value over the two most recent years in the graph?

* **Purpose:** the largest buyer of the recent period.
* **Parameters:** none (the two most recent `c.year` values, § 11 I-4).
* **Exercises:** `RANGE`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (y:Contract)
WITH max(y.year) AS last
MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.year >= last - 1
RETURN b.key AS buyer, b.name AS name, sum(c.price) AS awarded
ORDER BY awarded DESC, buyer
LIMIT 1
```

### Q015 — Awarded versus paid per supplier of an authority (user example 6)

*Diferença entre adjudicado e pago por fornecedor, nos contratos adjudicados
pela entidade X, ordenada pela maior diferença.* For the closed contracts of
`$buyer`, how far does the paid value depart from the awarded value, per supplier?

* **Purpose:** find the suppliers whose contracts with an authority ended far from their awarded value. **Red flag:** awarded-versus-paid gap (execution-stage indicator).
* **Parameters:** `$buyer` from `BUYERS`; `$limit` = 50.
* **Exercises:** `SEEK-U`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.closeDate IS NOT NULL
WITH s, count(c) AS closedContracts, sum(c.price) AS awarded, sum(c.effectivePrice) AS paid
RETURN s.key AS supplier, s.name AS name, closedContracts, awarded, paid,
       paid - awarded AS difference
ORDER BY abs(difference) DESC, supplier
LIMIT $limit
```

### Q016 — Recurring similar contracts with natural persons (user example 7)

*Contratos com pessoas singulares que se repetem ao longo dos anos com duração e
valor semelhantes.* Which authority–person pairs repeat contracts in different
years with a similar duration and value?

* **Purpose:** detect disguised employment or recurring personal engagements. **Red flag:** repeated awards to natural persons (signal for review of false self-employment or favouritism; no catalogue code).
* **Why a graph:** the repetition is a pattern over two contracts sharing the same two endpoints; the graph walks it from the person without a self-join on keys.
* **Parameters:** `$durationTolerance` = 0.10, `$valueTolerance` = 0.10, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c1:Contract)-[:AWARDED_TO]->(p:Entity)
WHERE p.nif IS NOT NULL AND (left(p.nif, 1) IN ['1', '2', '3'] OR left(p.nif, 2) = '45')
MATCH (b)<-[:AWARDED_BY]-(c2:Contract)-[:AWARDED_TO]->(p)
WHERE c2.year > c1.year
  AND abs(c2.executionDays - c1.executionDays) <= $durationTolerance * c1.executionDays
  AND abs(c2.price - c1.price) <= $valueTolerance * abs(c1.price)
RETURN p.key AS person, b.key AS buyer, count(*) AS similarPairs,
       min(c1.year) AS firstYear, max(c2.year) AS lastYear
ORDER BY similarPairs DESC, person, buyer
LIMIT $limit
```

### Q017 — Top-20 authorities per district (user example 8)

*Por distrito, as 20 entidades com mais valor adjudicado.* In each district of
the place of execution, which 20 authorities awarded the most value?

* **Purpose:** regional ranking of buyers.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `AGG`, `TOPK`, `COMP`, `MONEY`

```cypher
MATCH (c:Contract)-[:EXECUTED_IN]->(l)
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH c, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
WITH DISTINCT c, d
MATCH (c)-[:AWARDED_BY]->(b:Entity)
WITH d, b, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY d.key, awarded DESC, b.key
WITH d, collect({buyer: b.key, contracts: contracts, awarded: awarded})[0..20] AS top
RETURN d.key AS district, top
ORDER BY district
```

### Q018 — Award history of an authority (user example 9)

*Histórico de adjudicações ao longo dos anos (número, total adjudicado, total
pago).* Per year, how many contracts did `$buyer` award, for how much, and how
much was paid?

* **Purpose:** an authority's spending trajectory.
* **Parameters:** `$buyer` from `BUYERS`.
* **Exercises:** `SEEK-U`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)
RETURN c.year AS year, count(c) AS contracts, sum(c.price) AS awarded,
       sum(CASE WHEN c.closeDate IS NOT NULL THEN c.effectivePrice END) AS paid
ORDER BY year
```

### Q019 — Municipality dashboard (user example 10)

*Por concelho: número de contratos, total adjudicado, total pago, número de
fornecedores distintos.* For every municipality of execution: contracts, value
awarded, value paid, distinct suppliers.

* **Purpose:** compare local procurement footprints.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `AGG`, `COMP`, `TOPK`, `MONEY`

```cypher
MATCH (m:Municipality)<-[:EXECUTED_IN]-(c:Contract)
WITH DISTINCT m, c
WITH m, count(c) AS contracts, sum(c.price) AS awarded,
     sum(CASE WHEN c.closeDate IS NOT NULL THEN c.effectivePrice END) AS paid,
     collect(c) AS cs
UNWIND cs AS c
OPTIONAL MATCH (c)-[:AWARDED_TO]->(s:Entity)
RETURN m.key AS municipality, contracts, awarded, paid, count(DISTINCT s) AS suppliers
ORDER BY awarded DESC, municipality
```

### Q020 — Contract types per year (user example 11, by year)

*Tipos de contrato por ano.* How many contracts and how much value per contract type and year?

* **Purpose:** what the State buys, year by year.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (c:Contract)-[:OF_CONTRACT_TYPE]->(t:ContractType)
RETURN c.year AS year, t.name AS type, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY year, type
```

### Q021 — Contract types per municipality and year (user example 11, by municipality)

*Tipos de contrato por ano e por concelho.* The same breakdown per municipality of execution.

* **Purpose:** local purchasing mix.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (m:Municipality)<-[:EXECUTED_IN]-(c:Contract)-[:OF_CONTRACT_TYPE]->(t:ContractType)
WITH DISTINCT m, c, t
RETURN m.key AS municipality, c.year AS year, t.name AS type,
       count(c) AS contracts, sum(c.price) AS awarded
ORDER BY municipality, year, type
```

### Q022 — An authority's awards by contract type (user example 12)

*Valores de adjudicação de uma entidade por tipo de contrato.* How much did `$buyer` award per contract type?

* **Purpose:** an authority's purchasing mix.
* **Parameters:** `$buyer` from `BUYERS`.
* **Exercises:** `SEEK-U`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)-[:OF_CONTRACT_TYPE]->(t:ContractType)
RETURN t.name AS type, count(c) AS contracts, sum(c.price) AS awarded, avg(c.price) AS mean
ORDER BY awarded DESC, type
```

### Q023 — National totals per year

Per year: contracts, total, mean and median awarded value, total paid.

* **Purpose:** the headline figures of public procurement.
* **Parameters:** none.
* **Exercises:** `SCAN`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (c:Contract)
RETURN c.year AS year, count(c) AS contracts, sum(c.price) AS awarded,
       avg(c.price) AS mean, percentileCont(c.price, 0.5) AS median,
       sum(CASE WHEN c.closeDate IS NOT NULL THEN c.effectivePrice END) AS paid
ORDER BY year
```

### Q024 — Procedure-type mix per year

Per year and procedure type: contracts and value.

* **Purpose:** how much is awarded competitively versus directly.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)
RETURN c.year AS year, pt.name AS procedureType, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY year, awarded DESC, procedureType
```

### Q025 — Spending per CPV division

Which CPV divisions receive the most value (CPV-classified value, not contract value)?

* **Purpose:** sector view of spending through the CPV hierarchy.
* **Parameters:** `$limit` = 20.
* **Exercises:** `SCAN`, `EXPAND`, `VARLEN`, `SUBQ`, `AGG`, `TOPK`, `RELIDX`, `MONEY`

```cypher
MATCH (:Contract)-[r:CLASSIFIED_AS]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->()
RETURN d.code AS division, d.description AS description, count(r) AS classifications,
       sum(r.value) AS value
ORDER BY value DESC, division
LIMIT $limit
```

### Q026 — Largest contracts in a period

Which 20 contracts signed between `$from` and `$to` have the highest value?

* **Purpose:** the big-ticket contracts of a quarter.
* **Parameters:** `$from`, `$to` from `WINDOWS`.
* **Exercises:** `RANGE`, `TOPK`, `TEMP`

```cypher
MATCH (c:Contract)
WHERE c.signingDate >= $from AND c.signingDate <= $to
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded
ORDER BY awarded DESC, contract
LIMIT 20
```

### Q027 — Contracts in a value band

How many contracts of year `$year` fall between `$low` and `$high` euros, and for how much?

* **Purpose:** size distribution of a market segment.
* **Parameters:** `$year` from `YEARS`; `($low, $high)` = band `item mod 5` of `[0, 5000)`, `[5000, 75000)`, `[75000, 150000)`, `[150000, 1e6)`, `[1e6, 1e12)`, where `item` is the feed item of the execution.
* **Exercises:** `RANGE`, `FILTER`, `AGG`, `MONEY`

```cypher
MATCH (c:Contract)
WHERE c.price >= $low AND c.price < $high AND c.year = $year
RETURN count(c) AS contracts, sum(c.price) AS awarded
```

### Q028 — Monthly award series

Per calendar month: contracts and value signed.

* **Purpose:** seasonality of public spending (input to Q061).
* **Parameters:** none.
* **Exercises:** `SCAN`, `FILTER`, `AGG`, `TOPK`, `TEMP`, `MONEY`

```cypher
MATCH (c:Contract)
WHERE c.signingDate IS NOT NULL
RETURN date.truncate('month', c.signingDate) AS month, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY month
```

### Q029 — Contract duration by type and procedure

Mean and median execution period per contract type and procedure type.

* **Purpose:** typical contract length, the baseline for duration anomalies.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`

```cypher
MATCH (t:ContractType)<-[:OF_CONTRACT_TYPE]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
RETURN t.name AS type, pt.name AS procedureType, count(c) AS contracts,
       avg(c.executionDays) AS meanDays, percentileCont(c.executionDays, 0.5) AS medianDays
ORDER BY type, procedureType
```

### Q030 — Top suppliers of a CPV code and its descendants

Which suppliers won the most value under CPV `$cpv` or any CPV below it?

* **Purpose:** who dominates a product or service market.
* **Parameters:** `$cpv` from `CPVS`; `$limit` = 20.
* **Exercises:** `SEEK-U`, `VARLEN`, `EXPAND`, `AGG`, `TOPK`, `RELIDX`, `MONEY`

```cypher
MATCH (root:CPV {code: $cpv})<-[:PARENT*0..7]-(:CPV)<-[r:CLASSIFIED_AS]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
RETURN s.key AS supplier, s.name AS name, count(DISTINCT c) AS contracts, sum(r.value) AS value
ORDER BY value DESC, supplier
LIMIT $limit
```

## 6. Section C — Geography (Q031–Q036)

### Q031 — Contracts executed in a district

How many contracts and how much value were executed in district `$district`,
counting its municipalities?

* **Purpose:** regional total with the location hierarchy.
* **Parameters:** `$district` from `DISTRICTS`.
* **Exercises:** `SEEK-U`, `VARLEN`, `EXPAND`, `AGG`, `MONEY`

```cypher
MATCH (d:District {key: $district})<-[:PART_OF*0..1]-(l)<-[:EXECUTED_IN]-(c:Contract)
WITH DISTINCT c
RETURN count(c) AS contracts, sum(c.price) AS awarded
```

### Q032 — District roll-up

For every district: contracts, value, and number of municipalities with contracts.

* **Purpose:** national map of procurement by district.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (c:Contract)-[:EXECUTED_IN]->(l)
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH c, l, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
WITH d, collect(DISTINCT c) AS cs, count(DISTINCT CASE WHEN l:Municipality THEN l END) AS municipalities
RETURN d.key AS district, size(cs) AS contracts,
       reduce(total = 0.0, x IN cs | total + x.price) AS awarded, municipalities
ORDER BY awarded DESC, district
```

### Q033 — Suppliers with the widest geographic reach

Which suppliers executed contracts in the most districts?

* **Purpose:** national players versus local ones.
* **Parameters:** `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `AGG`, `TOPK`

```cypher
MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)-[:EXECUTED_IN]->(l)
WHERE s.key <> 'unidentified'
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH s, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
RETURN s.key AS supplier, s.name AS name, count(DISTINCT d) AS districts
ORDER BY districts DESC, supplier
LIMIT $limit
```

### Q034 — Value per NUTS II region

How much value was awarded per NUTS II region, rolling up the NUTS codes of the contracts?

* **Purpose:** regional statistics on the EU nomenclature.
* **Parameters:** none.
* **Exercises:** `SCAN`, `VARLEN`, `RANGE`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (c:Contract)-[:IN_NUTS]->(:NutsRegion)-[:PARENT*0..3]->(r:NutsRegion)
WHERE r.level = 2
WITH DISTINCT r, c
RETURN r.code AS nuts2, r.names AS names, count(c) AS contracts, sum(c.price) AS awarded
ORDER BY awarded DESC, nuts2
```

### Q035 — Authorities contracting outside their own region

Which authorities sign the largest share of contracts executed outside their own NUTS region?

* **Purpose:** spot buyers acting far from their territory.
* **Parameters:** `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`

```cypher
MATCH (b:Entity)-[:LOCATED_IN]->(home:NutsRegion)
WHERE home.level = 3
MATCH (b)<-[:AWARDED_BY]-(c:Contract)-[:IN_NUTS]->(n:NutsRegion)
WITH b, c, collect(DISTINCT home.code) AS homes, collect(DISTINCT n.code) AS places
WITH b, count(c) AS contracts,
     sum(CASE WHEN none(p IN places WHERE any(h IN homes WHERE p STARTS WITH h)) THEN 1 ELSE 0 END) AS outside
WHERE contracts >= $minContracts
RETURN b.key AS buyer, contracts, outside, toFloat(outside) / contracts AS outsideShare
ORDER BY outsideShare DESC, buyer
LIMIT $limit
```

### Q036 — Local supplier share per authority

What share of each authority's contracts goes to suppliers located in the NUTS III region of execution?

* **Purpose:** local-preference profile of buyers.
* **Parameters:** `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `AGG`, `TOPK`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_NUTS]->(n:NutsRegion)
WHERE n.level = 3
MATCH (c)-[:AWARDED_TO]->(s:Entity)
OPTIONAL MATCH (s)-[local:LOCATED_IN]->(n)
WITH b, c, count(local) > 0 AS isLocal
WITH b, count(c) AS contracts, sum(CASE WHEN isLocal THEN 1 ELSE 0 END) AS localContracts
WHERE contracts >= $minContracts
RETURN b.key AS buyer, contracts, toFloat(localContracts) / contracts AS localShare
ORDER BY localShare DESC, buyer
LIMIT $limit
```

## 7. Section D — Market structure and competition (Q037–Q044)

### Q037 — Bids per lot by procedure type

How many bids does a lot receive on average under each procedure type?

* **Purpose:** the competition level each procedure produces.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`

```cypher
MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(:Contract)-[:HAS_LOT]->(l:Lot)
RETURN pt.name AS procedureType, count(l) AS lots, avg(l.bidCount) AS meanBids,
       percentileCont(l.bidCount, 0.5) AS medianBids
ORDER BY lots DESC, procedureType
```

### Q038 — Distribution of recorded bidders per contract

How many contracts record 1, 2, 3, … bidders?

* **Purpose:** the shape of competition across the whole market.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`

```cypher
MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WITH c, count(x) AS bidders
RETURN bidders, count(c) AS contracts
ORDER BY bidders
```

### Q039 — Supplier win rates

For the suppliers with the most bids: bids, wins, and win rate.

* **Purpose:** who wins when they compete.
* **Parameters:** `$minBids` = 20, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `AGG`, `TOPK`

```cypher
MATCH (x:Entity)<-[:HAD_BIDDER]-(c:Contract)
WHERE x.key <> 'unidentified'
OPTIONAL MATCH (c)-[won:AWARDED_TO]->(x)
WITH x, count(DISTINCT c) AS bids, count(DISTINCT CASE WHEN won IS NOT NULL THEN c END) AS wins
WHERE bids >= $minBids
RETURN x.key AS supplier, bids, wins, toFloat(wins) / bids AS winRate
ORDER BY bids DESC, supplier
LIMIT $limit
```

### Q040 — Framework agreements by value and reach

Which framework agreements channel the most value, to how many authorities and suppliers?

* **Purpose:** the weight of centralised purchasing.
* **Parameters:** `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (f:FrameworkAgreement)<-[:UNDER_FRAMEWORK]-(c:Contract)
WITH f, collect(c) AS cs, sum(c.price) AS awarded
UNWIND cs AS c
MATCH (c)-[:AWARDED_BY]->(b:Entity)
MATCH (c)-[:AWARDED_TO]->(s:Entity)
RETURN f.number AS agreement, size(cs) AS contracts, awarded,
       count(DISTINCT b) AS buyers, count(DISTINCT s) AS suppliers
ORDER BY awarded DESC, agreement
LIMIT $limit
```

### Q041 — Share of awards to SMEs per year

Per year, what share of supplier occurrences is declared an SME?

* **Purpose:** SME access to public contracts.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`, `RELIDX`

```cypher
MATCH (c:Contract)-[r:AWARDED_TO]->(:Entity)
RETURN c.year AS year, count(r) AS awards,
       sum(CASE WHEN r.sme = true THEN 1 ELSE 0 END) AS smeAwards
ORDER BY year
```

### Q042 — Green, centralised and joint purchases per year

Per year, how many contracts are green, centralised, or joint purchases?

* **Purpose:** policy indicators of procurement practice.
* **Parameters:** none.
* **Exercises:** `SCAN`, `AGG`, `TOPK`

```cypher
MATCH (c:Contract)
RETURN c.year AS year, count(c) AS contracts,
       sum(CASE WHEN c.green THEN 1 ELSE 0 END) AS green,
       sum(CASE WHEN c.centralised THEN 1 ELSE 0 END) AS centralised,
       sum(CASE WHEN c.jointPurchase THEN 1 ELSE 0 END) AS jointPurchase
ORDER BY year
```

### Q043 — From notice to contract

How many days pass between the publication of the announcement and the signing
of the contract, per procedure type?

* **Purpose:** procurement lead time.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `TEMP`

```cypher
MATCH (a:Announcement)<-[:ANNOUNCED_IN]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE c.signingDate IS NOT NULL
WITH pt, duration.inDays(a.publicationDate, c.signingDate).days AS lag
RETURN pt.name AS procedureType, count(*) AS contracts, avg(lag) AS meanDays,
       percentileCont(lag, 0.5) AS medianDays
ORDER BY contracts DESC, procedureType
```

### Q044 — Registry figures versus recount

For which entities does the published registry contract count differ most from the count in the contract files?

* **Purpose:** data-quality check before quoting registry figures.
* **Parameters:** `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `COMP`, `TOPK`

```cypher
MATCH (r:RegistryEntry)-[:DESCRIBES]->(e:Entity)
WITH r, e, size([(e)<-[:AWARDED_TO]-(c:Contract) | c]) AS recount
RETURN e.key AS entity, r.registryRow AS row, r.supplierContractCount AS published, recount,
       abs(r.supplierContractCount - recount) AS gap
ORDER BY gap DESC, entity, row
LIMIT $limit
```

## 8. Section E — Fraud, collusion and irregularity signals (Q045–Q084)

Every question of this section implements a red-flag indicator. For each one,
**Signal** states what is looked for, **Indicator** names its source
(section 1.3), and **Why a graph** states what the graph pattern detects that a
flat query does not. **A hit is a signal for investigation, not proof.**

### 8.1 Competition and procedure (Q045–Q054)

### Q045 — Single-bid share per authority

Which authorities receive a single bid in the largest share of their competitive procedures?

* **Signal:** competitive procedures that attract one bidder only.
* **Indicator:** OCP `R018` Single bid received; GTI single bidding.
* **Why a graph:** the bidder count is a degree on `HAD_BIDDER`, read per contract and aggregated per buyer in one traversal.
* **Parameters:** `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `COMP`, `AGG`, `TOPK`

```cypher
MATCH (pt:ProcedureType)<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE NOT toLower(pt.name) STARTS WITH 'ajuste direto'
WITH b, c, size([(c)-[:HAD_BIDDER]->(x) | x]) AS bidders
WHERE bidders > 0
WITH b, count(c) AS competitive, sum(CASE WHEN bidders = 1 THEN 1 ELSE 0 END) AS singleBid
WHERE competitive >= $minContracts
RETURN b.key AS buyer, competitive, singleBid, toFloat(singleBid) / competitive AS singleBidShare
ORDER BY singleBidShare DESC, buyer
LIMIT $limit
```

### Q046 — Direct-award value share per authority

Which authorities award the largest share of their value by direct award?

* **Signal:** reliance on non-competitive procedures.
* **Indicator:** GTI non-open procedure type.
* **Why a graph:** the procedure type sits two hops from the contract (`Procedure` → `ProcedureType`); the share is computed per buyer in one pass.
* **Parameters:** `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WITH b, count(c) AS contracts, sum(c.price) AS total,
     sum(CASE WHEN toLower(pt.name) STARTS WITH 'ajuste direto' THEN c.price ELSE 0 END) AS direct
WHERE contracts >= $minContracts AND total > 0
RETURN b.key AS buyer, contracts, total, direct, direct / total AS directShare
ORDER BY directShare DESC, buyer
LIMIT $limit
```

### Q047 — Direct awards to the same supplier every year

Which authority–supplier pairs have direct awards in every year of the data?

* **Signal:** a supplier entrenched through direct awards.
* **Indicator:** GTI buyer–supplier concentration combined with non-open procedure.
* **Why a graph:** the pair is a two-endpoint pattern around each contract; years are collected per pair without a key join.
* **Parameters:** `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `COMP`, `TOPK`

```cypher
MATCH (y:Contract)
WITH count(DISTINCT y.year) AS years
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity),
      (c)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto' AND s.key <> 'unidentified'
WITH years, b, s, collect(DISTINCT c.year) AS awardYears, count(c) AS directAwards, sum(c.price) AS value
WHERE size(awardYears) = years
RETURN b.key AS buyer, s.key AS supplier, directAwards, value
ORDER BY directAwards DESC, buyer, supplier
LIMIT $limit
```

### Q048 — Direct awards above the legal ceiling

Which authorities signed general-regime direct awards above the value ceiling, without the material-criteria exemption?

* **Signal:** a procedure type used outside its legal value range.
* **Indicator:** non-open procedure above threshold (legality check; CCP ceilings of section 1.2).
* **Why a graph:** the ceiling depends on the contract type (a separate node); the pattern joins procedure type, contract types and buyer per contract.
* **Parameters:** `$goodsCeiling`, `$worksCeiling` (section 1.2), `$limit` = 50.
* **Exercises:** `SCAN`, `SEEK-U`, `EXPAND`, `COMP`, `FILTER`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (:ProcedureType {name: 'Ajuste Direto Regime Geral'})<-[:OF_PROCEDURE_TYPE]-(:Procedure)<-[:IN_PROCEDURE]-(c:Contract)
MATCH (c)-[:OF_CONTRACT_TYPE]->(t:ContractType)
WITH c, collect(t.name) AS types
WITH c, CASE WHEN 'Empreitadas de obras públicas' IN types THEN $worksCeiling ELSE $goodsCeiling END AS ceiling
WHERE c.price >= ceiling AND coalesce(c.materialCriteria, false) = false
MATCH (c)-[:AWARDED_BY]->(b:Entity)
RETURN b.key AS buyer, count(c) AS contracts, sum(c.price - ceiling) AS excess
ORDER BY excess DESC, buyer
LIMIT $limit
```

### Q049 — Short submission periods followed by a single bid

Which authorities publish tenders with short submission periods that end with one bid?

* **Signal:** a tender kept open too briefly for competitors to respond.
* **Indicator:** OCP `R003` Short submission period combined with `R018` Single bid received.
* **Why a graph:** the period is on the announcement, the bids on the contract and the buyer on a third node; the chain `Announcement ← Contract → bidders` links them.
* **Parameters:** `$maxDays` = 9, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `COMP`, `AGG`, `TOPK`

```cypher
MATCH (a:Announcement)<-[:ANNOUNCED_IN]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE a.proposalDays IS NOT NULL AND a.proposalDays <= $maxDays
WITH b, c, size([(c)-[:HAD_BIDDER]->(x) | x]) AS bidders
RETURN b.key AS buyer, count(c) AS shortTenders,
       sum(CASE WHEN bidders = 1 THEN 1 ELSE 0 END) AS singleBid
ORDER BY singleBid DESC, shortTenders DESC, buyer
LIMIT $limit
```

### Q050 — Winners not among the recorded bidders

Which contracts list bidders but award to an entity that is not one of them?

* **Signal:** an award outside the field of recorded competitors.
* **Indicator:** award irregularity (data or procedure); no catalogue code.
* **Why a graph:** an anti-join between two relationship sets of the same contract, expressed as a negative pattern.
* **Parameters:** `$limit` = 200.
* **Exercises:** `SCAN`, `EXPAND`, `SUBQ`, `FILTER`, `TOPK`

```cypher
MATCH (c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE (c)-[:HAD_BIDDER]->() AND NOT (c)-[:HAD_BIDDER]->(s)
RETURN c.contractId AS contract, s.key AS winner, c.price AS awarded
ORDER BY awarded DESC, contract, winner
LIMIT $limit
```

### Q051 — Winners not among the invited entities

In procedures by invitation, which contracts award to an entity that was not invited?

* **Signal:** a restricted procedure won from outside the invited set.
* **Indicator:** award irregularity in restricted procedures; no catalogue code.
* **Why a graph:** the same anti-join as Q050 over `INVITED`.
* **Parameters:** `$limit` = 200.
* **Exercises:** `SCAN`, `EXPAND`, `SUBQ`, `FILTER`, `TOPK`

```cypher
MATCH (c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE (c)-[:INVITED]->() AND NOT (c)-[:INVITED]->(s)
RETURN c.contractId AS contract, s.key AS winner, c.price AS awarded
ORDER BY awarded DESC, contract, winner
LIMIT $limit
```

### Q052 — The same invited circle, again and again

Which authorities invite exactly the same set of entities to many procedures?

* **Signal:** a closed circle of invited suppliers.
* **Indicator:** OECD checklist — the same group of suppliers repeatedly invited or bidding.
* **Why a graph:** the invited set is the neighbourhood of a contract; grouping by the whole neighbourhood is natural on the graph and needs a string aggregation and a self-join in a flat table.
* **Parameters:** `$minRepeats` = 5, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `COMP`, `AGG`, `TOPK`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:INVITED]->(i:Entity)
WITH b, c, i
ORDER BY i.key
WITH b, c, collect(i.key) AS invited
WHERE size(invited) >= 2
WITH b, invited, count(c) AS procedures
WHERE procedures >= $minRepeats
RETURN b.key AS buyer, invited, procedures
ORDER BY procedures DESC, buyer
LIMIT $limit
```

### Q053 — Single-supplier markets per authority

For which CPV divisions does an authority buy only from one supplier, across many contracts?

* **Signal:** a market locked to one supplier at one buyer.
* **Indicator:** GTI buyer–supplier concentration.
* **Why a graph:** three dimensions (buyer, CPV division through the hierarchy, supplier) meet at the contract; the division is reached by a variable-length walk.
* **Parameters:** `$minContracts` = 10, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `VARLEN`, `SUBQ`, `AGG`, `TOPK`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:CLASSIFIED_AS]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->()
MATCH (c)-[:AWARDED_TO]->(s:Entity)
WITH b, d, count(DISTINCT c) AS contracts, collect(DISTINCT s.key) AS suppliers
WHERE contracts >= $minContracts AND size(suppliers) = 1
RETURN b.key AS buyer, d.code AS division, contracts, suppliers[0] AS supplier
ORDER BY contracts DESC, buyer, division
LIMIT $limit
```

### Q054 — Awards above the base price, repeatedly to one supplier

Which authority–supplier pairs repeatedly sign contracts above the procedure base price?

* **Signal:** awards above the announced budget.
* **Indicator:** price above estimate; no catalogue code verified.
* **Why a graph:** repetition is counted per buyer–supplier pair, the pattern that connects the anomaly to a relationship.
* **Parameters:** `$minRepeats` = 3, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.basePrice > 0 AND c.price > c.basePrice
WITH b, s, count(c) AS above, sum(c.price - c.basePrice) AS excess
WHERE above >= $minRepeats
RETURN b.key AS buyer, s.key AS supplier, above, excess
ORDER BY excess DESC, buyer, supplier
LIMIT $limit
```

### 8.2 Contract splitting and thresholds (Q055–Q060)

### Q055 — Bursts of direct awards to one supplier

Which authority–supplier pairs receive, within `$windowDays` days, several
direct awards that are each below the ceiling but together exceed it?

* **Signal:** a purchase split to stay under the direct-award ceiling.
* **Indicator:** EU art. 5(3) prohibition of subdivision; contract splitting (OCP guide, concept).
* **Why a graph:** the pattern is two contracts sharing both endpoints within a time window; the graph anchors on the pair and expands only its contracts.
* **Parameters:** `$goodsCeiling` (section 1.2), `$windowDays` = 30, `$minParts` = 2, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `TEMP`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity),
      (c)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(t:ProcedureType)
WHERE toLower(t.name) STARTS WITH 'ajuste direto'
  AND c.signingDate IS NOT NULL AND c.price > 0 AND c.price < $goodsCeiling
WITH b, s, collect(c) AS cs
WHERE size(cs) >= 2
UNWIND cs AS c1
UNWIND cs AS c2
WITH b, s, c1, c2
WHERE (c2.signingDate > c1.signingDate
       OR (c2.signingDate = c1.signingDate AND c2.contractId > c1.contractId))
  AND c2.signingDate <= c1.signingDate + duration({days: $windowDays})
WITH b, s, c1, count(c2) AS followers, c1.price + sum(c2.price) AS burstValue
WHERE followers + 1 >= $minParts AND burstValue >= $goodsCeiling
RETURN b.key AS buyer, s.key AS supplier, count(c1) AS bursts, max(burstValue) AS largestBurst
ORDER BY bursts DESC, largestBurst DESC, buyer, supplier
LIMIT $limit
```

**Form.** The query groups the candidate contracts by (`b`, `s`) and pairs them
only inside the group. The earlier form matched `c2` again from the buyer and
then checked the supplier. That form expanded every contract of the buyer for
each `c1`: 212 M rows on 2012–2014, against 3.0 M same-pair candidates. Both
forms return the same rows. Every contract matched for `c1` also qualifies as
`c2`, because the date predicates reject a null `signingDate`. The list keeps
one entry per matched binding, so `count` and `sum` see the same multiplicities.
`collect` and `UNWIND` are standard openCypher 9.

### Q056 — One procedure, many sub-ceiling contracts

Which procedures produced several contracts, each below the ceiling, whose sum exceeds it?

* **Signal:** a procedure split into contracts that individually avoid the threshold.
* **Indicator:** EU art. 5(3); contract splitting.
* **Why a graph:** `Procedure` is a hub; its contracts are its in-neighbourhood.
* **Parameters:** `$goodsCeiling`, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (p:Procedure)<-[:IN_PROCEDURE]-(c:Contract)
WITH p, count(c) AS contracts, max(c.price) AS largest, sum(c.price) AS total
WHERE contracts >= 2 AND largest < $goodsCeiling AND total >= $goodsCeiling
RETURN p.procedureId AS procedure, contracts, total
ORDER BY total DESC, procedure
LIMIT $limit
```

### Q057 — Bunching just below the ceiling, per authority

Which authorities sign unusually many direct awards in the last 10 % below the ceiling?

* **Signal:** values engineered to fall just under the threshold.
* **Indicator:** threshold bunching (contract value just below a threshold); no catalogue code verified.
* **Why a graph:** the procedure type filter and the buyer sit on separate nodes; the band counts are computed per buyer in one traversal.
* **Parameters:** `$goodsCeiling`, `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto'
  AND c.price >= 0.8 * $goodsCeiling AND c.price < $goodsCeiling
WITH b, sum(CASE WHEN c.price >= 0.9 * $goodsCeiling THEN 1 ELSE 0 END) AS justBelow,
     sum(CASE WHEN c.price < 0.9 * $goodsCeiling THEN 1 ELSE 0 END) AS bandBelow
WHERE justBelow + bandBelow >= $minContracts
RETURN b.key AS buyer, justBelow, bandBelow, toFloat(justBelow) / (bandBelow + 1) AS bunchingRatio
ORDER BY bunchingRatio DESC, buyer
LIMIT $limit
```

### Q058 — Repeated awards just below the simplified ceiling, per pair

Which authority–supplier pairs repeatedly sign direct awards between 90 % and 100 % of the simplified ceiling?

* **Signal:** repeated use of the simplified regime at its limit for the same supplier.
* **Indicator:** threshold bunching and contract splitting.
* **Why a graph:** the repetition is per buyer–supplier pair.
* **Parameters:** `$simplifiedCeiling`, `$minRepeats` = 3, `$limit` = 100.
* **Exercises:** `RANGE`, `EXPAND`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.price >= 0.9 * $simplifiedCeiling AND c.price <= $simplifiedCeiling
WITH b, s, count(c) AS repeats, sum(c.price) AS value
WHERE repeats >= $minRepeats
RETURN b.key AS buyer, s.key AS supplier, repeats, value
ORDER BY repeats DESC, buyer, supplier
LIMIT $limit
```

### Q059 — Splitting across suppliers in one CPV division

Which authorities sign, in one month and one CPV division, several sub-ceiling direct awards to different suppliers that together exceed the ceiling?

* **Signal:** a single need split among several suppliers.
* **Indicator:** EU art. 5(3); contract splitting.
* **Why a graph:** the division is found by walking the CPV hierarchy; buyer, division, month and suppliers meet at the contract.
* **Parameters:** `$goodsCeiling`, `$minParts` = 3, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `VARLEN`, `SUBQ`, `COMP`, `AGG`, `TOPK`, `TEMP`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto'
  AND c.price < $goodsCeiling AND c.signingDate IS NOT NULL
MATCH (c)-[:CLASSIFIED_AS {position: 0}]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->()
WITH DISTINCT b, d, c
WITH b, d, date.truncate('month', c.signingDate) AS month, collect(c) AS cs, sum(c.price) AS value
WHERE size(cs) >= $minParts AND value >= $goodsCeiling
UNWIND cs AS c
MATCH (c)-[:AWARDED_TO]->(s:Entity)
WITH b, d, month, size(cs) AS contracts, value, count(DISTINCT s) AS suppliers
WHERE suppliers >= 2
RETURN b.key AS buyer, d.code AS division, month, contracts, suppliers, value
ORDER BY value DESC, buyer, division, month
LIMIT $limit
```

### Q060 — Near-duplicate contracts

Which contracts repeat the same authority, supplier, object and value within `$windowDays` days?

* **Signal:** duplicated registration or duplicated payment.
* **Indicator:** duplicate contracts; no catalogue code verified.
* **Why a graph:** the candidates share both endpoints, so the comparison is limited to the pair's contracts instead of a full self-join.
* **Parameters:** `$windowDays` = 90, `$limit` = 200.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `TOPK`, `TEMP`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.price IS NOT NULL AND c.object IS NOT NULL
WITH b, s, c.price AS price, c.object AS object, collect(c) AS cs
WHERE size(cs) >= 2
UNWIND cs AS c1
UNWIND cs AS c2
WITH b, s, c1, c2
WHERE c1.contractId < c2.contractId
  AND abs(duration.inDays(c1.publicationDate, c2.publicationDate).days) <= $windowDays
RETURN b.key AS buyer, s.key AS supplier, c1.contractId AS first, c2.contractId AS second, c1.price AS value
ORDER BY value DESC, first, second, buyer, supplier
LIMIT $limit
```

**Form.** The query groups the contracts by (`b`, `s`, `price`, `object`) and
pairs them only inside the group. The earlier form matched `c2` again from the
buyer and then checked the supplier, which gave 252 M candidate pairs on
2012–2014 against 4.9 M same-pair ones. Both forms return the same rows. The
`IS NOT NULL` filter has the same effect as the earlier `=` comparisons, which
are null when either side is null. The list keeps one entry per matched binding,
so pairs keep their multiplicity. `collect` and `UNWIND` are standard openCypher 9.

`buyer` and `supplier` end the `ORDER BY`: a contract with two authorities or
two suppliers gives rows equal on (`value`, `first`, `second`).

### 8.3 Timing (Q061–Q065)

### Q061 — Year-end rush of direct awards

Which authorities concentrate their direct-award value in December?

* **Signal:** budget-exhaustion spending under non-competitive procedures.
* **Indicator:** timing indicator (award near the end of the budget year); no catalogue code verified.
* **Why a graph:** the procedure type and the buyer sit on separate nodes reached from the contract.
* **Parameters:** `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `TEMP`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:IN_PROCEDURE]->(:Procedure)-[:OF_PROCEDURE_TYPE]->(pt:ProcedureType)
WHERE toLower(pt.name) STARTS WITH 'ajuste direto' AND c.signingDate IS NOT NULL
WITH b, count(c) AS contracts, sum(c.price) AS total,
     sum(CASE WHEN c.signingDate.month = 12 THEN c.price ELSE 0 END) AS december
WHERE contracts >= $minContracts AND total > 0
RETURN b.key AS buyer, contracts, total, december / total AS decemberShare
ORDER BY decemberShare DESC, buyer
LIMIT $limit
```

### Q062 — Inverted dates

Which contracts are signed before the award decision, or closed before they are signed?

* **Signal:** a sequence of acts that cannot be valid.
* **Indicator:** data or procedure irregularity; no catalogue code.
* **Why a graph:** this is a node-level filter; it is kept because the buyer is resolved by one hop and the result is grouped per buyer.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `TEMP`

```cypher
MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate < c.awardDecisionDate OR c.closeDate < c.signingDate
RETURN b.key AS buyer, count(c) AS inverted,
       sum(CASE WHEN c.signingDate < c.awardDecisionDate THEN 1 ELSE 0 END) AS signedBeforeDecision
ORDER BY inverted DESC, buyer
```

### Q063 — Late publication

Which authorities publish contracts long after signing them?

* **Signal:** transparency delayed beyond the act it should precede or accompany.
* **Indicator:** late or missing publication; no catalogue code verified.
* **Why a graph:** the per-buyer distribution is one hop from the contract.
* **Parameters:** `$lateDays` = 30, `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `TEMP`

```cypher
MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate IS NOT NULL
WITH b, c, duration.inDays(c.signingDate, c.publicationDate).days AS delay
WITH b, count(c) AS contracts, sum(CASE WHEN delay > $lateDays THEN 1 ELSE 0 END) AS late,
     percentileCont(delay, 0.9) AS p90Delay
WHERE contracts >= $minContracts
RETURN b.key AS buyer, contracts, late, toFloat(late) / contracts AS lateShare, p90Delay
ORDER BY lateShare DESC, buyer
LIMIT $limit
```

### Q064 — Weekend signing

Which authorities sign an unusual share of contracts on Saturdays and Sundays?

* **Signal:** acts dated outside working days.
* **Indicator:** timing anomaly; no catalogue code.
* **Why a graph:** the per-buyer share is one hop from the contract.
* **Parameters:** `$minContracts` = 20, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `TEMP`

```cypher
MATCH (c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate IS NOT NULL
WITH b, count(c) AS contracts, sum(CASE WHEN c.signingDate.dayOfWeek >= 6 THEN 1 ELSE 0 END) AS weekend
WHERE contracts >= $minContracts
RETURN b.key AS buyer, contracts, weekend, toFloat(weekend) / contracts AS weekendShare
ORDER BY weekendShare DESC, buyer
LIMIT $limit
```

### Q065 — Very short decision periods on large tenders

Which tenders are decided within a few days of the submission deadline for a large value?

* **Signal:** an evaluation too fast to be genuine.
* **Indicator:** GTI decision period.
* **Why a graph:** the deadline is on the announcement, the decision on the contract; `ANNOUNCED_IN` joins them.
* **Parameters:** `$maxDays` = 2, `$minValue` = 100000, `$limit` = 100.
* **Exercises:** `SCAN`, `RANGE`, `EXPAND`, `FILTER`, `TOPK`, `TEMP`

```cypher
MATCH (a:Announcement)<-[:ANNOUNCED_IN]-(c:Contract)
WHERE c.price >= $minValue AND a.proposalDeadline IS NOT NULL AND c.awardDecisionDate IS NOT NULL
WITH a, c, duration.inDays(a.proposalDeadline, c.awardDecisionDate).days AS decisionDays
WHERE decisionDays >= 0 AND decisionDays <= $maxDays
RETURN c.contractId AS contract, a.announcementId AS announcement, decisionDays, c.price AS awarded
ORDER BY awarded DESC, contract
LIMIT $limit
```

### 8.4 Collusion among bidders (Q066–Q073)

### Q066 — Bid rotation at one authority

At authority `$buyer`, which pairs of suppliers bid together repeatedly and take turns winning?

* **Signal:** competitors that appear together and alternate as winners.
* **Indicator:** OECD bid rotation.
* **Why a graph:** co-bidding is a two-hop pattern between suppliers through a contract; a flat table needs a self-join of the bids table and a second join for the winners.
* **Parameters:** `$buyer` from `BUYERS`, `$minShared` = 3, `$limit` = 50.
* **Exercises:** `SEEK-U`, `EXPAND`, `FILTER`, `AGG`, `COMP`, `SUBQ`, `TOPK`

```cypher
MATCH (b:Entity {key: $buyer})<-[:AWARDED_BY]-(c:Contract)-[:HAD_BIDDER]->(s1:Entity),
      (c)-[:HAD_BIDDER]->(s2:Entity)
WHERE s1.key < s2.key
WITH s1, s2, collect(DISTINCT c) AS shared
WHERE size(shared) >= $minShared
WITH s1, s2, shared,
     size([x IN shared WHERE (x)-[:AWARDED_TO]->(s1)]) AS wins1,
     size([x IN shared WHERE (x)-[:AWARDED_TO]->(s2)]) AS wins2
WHERE wins1 > 0 AND wins2 > 0
RETURN s1.key AS supplier1, s2.key AS supplier2, size(shared) AS sharedTenders, wins1, wins2
ORDER BY sharedTenders DESC, supplier1, supplier2
LIMIT $limit
```

### Q067 — Market-wide co-bidding pairs that split the wins

Across all authorities, which supplier pairs bid together most often while both winning part of those tenders?

* **Signal:** a stable bidding pair sharing the spoils.
* **Indicator:** OECD bid rotation and cover bidding.
* **Why a graph:** as Q066, over the whole market.
* **Parameters:** `$maxBidders` = 10, `$minShared` = 5, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `COMP`, `AGG`, `TOPK`

```cypher
MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WITH c, collect(DISTINCT x) AS bs
WHERE size(bs) >= 2 AND size(bs) <= $maxBidders
UNWIND bs AS s1
UNWIND bs AS s2
WITH c, s1, s2
WHERE s1.key < s2.key AND s1.key <> 'unidentified' AND s2.key <> 'unidentified'
OPTIONAL MATCH (c)-[w1:AWARDED_TO]->(s1)
OPTIONAL MATCH (c)-[w2:AWARDED_TO]->(s2)
WITH s1, s2, count(DISTINCT c) AS shared,
     count(DISTINCT CASE WHEN w1 IS NOT NULL THEN c END) AS wins1,
     count(DISTINCT CASE WHEN w2 IS NOT NULL THEN c END) AS wins2
WHERE shared >= $minShared AND wins1 > 0 AND wins2 > 0
RETURN s1.key AS supplier1, s2.key AS supplier2, shared, wins1, wins2
ORDER BY shared DESC, supplier1, supplier2
LIMIT $limit
```

### Q068 — Bidders that never win, and whom they lose to

Which entities bid often but almost never win, and which winner do they lose to most?

* **Signal:** complementary (cover) bids that make a tender look competitive.
* **Indicator:** OCP `R025` Excessive unsuccessful bids; OECD cover bidding.
* **Why a graph:** the second step — whom the loser loses to — is a two-hop walk from the bidder through its tenders to their winners.
* **Parameters:** `$minBids` = 10, `$maxWinRate` = 0.05, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `OPT`, `AGG`, `COMP`, `TOPK`

```cypher
MATCH (l:Entity)<-[:HAD_BIDDER]-(c:Contract)
WHERE l.key <> 'unidentified'
OPTIONAL MATCH (c)-[won:AWARDED_TO]->(l)
WITH l, count(DISTINCT c) AS bids, count(DISTINCT CASE WHEN won IS NOT NULL THEN c END) AS wins
WHERE bids >= $minBids AND toFloat(wins) / bids <= $maxWinRate
MATCH (l)<-[:HAD_BIDDER]-(c:Contract)-[:AWARDED_TO]->(w:Entity)
WHERE w <> l
WITH l, bids, wins, w, count(c) AS lostTo
ORDER BY l.key, lostTo DESC, w.key
WITH l, bids, wins, collect([w.key, lostTo])[0] AS mainWinner
RETURN l.key AS bidder, bids, wins, mainWinner
ORDER BY bids DESC, bidder
LIMIT $limit
```

### Q069 — Consortium partners that also compete

Which pairs of suppliers win together as a consortium and also bid against each other elsewhere?

* **Signal:** firms that cooperate and compete at once.
* **Indicator:** OECD checklist — joint bids by firms that also bid separately.
* **Why a graph:** two different relationship patterns between the same two entities (co-awarded, co-bidding) are matched in one query.
* **Parameters:** `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `SUBQ`, `AGG`, `TOPK`

```cypher
MATCH (k:Contract)-[:AWARDED_TO]->(a:Entity), (k)-[:AWARDED_TO]->(b:Entity)
WHERE a.key < b.key AND a.key <> 'unidentified' AND b.key <> 'unidentified'
WITH DISTINCT a, b
MATCH (a)<-[:HAD_BIDDER]-(c:Contract)-[:HAD_BIDDER]->(b)
WHERE NOT ((c)-[:AWARDED_TO]->(a) AND (c)-[:AWARDED_TO]->(b))
RETURN a.key AS partner1, b.key AS partner2, count(DISTINCT c) AS competedTenders
ORDER BY competedTenders DESC, partner1, partner2
LIMIT $limit
```

### Q070 — Losing bidders hired as subcontractors

Which contracts subcontract to an entity that lost the same tender?

* **Signal:** compensation of a losing bidder through subcontracting.
* **Indicator:** OECD checklist — subcontracts awarded to losing bidders.
* **Why a graph:** the subcontractor is reached through `Modification` and the bidder directly; matching the same entity on both paths is one pattern.
* **Parameters:** none.
* **Exercises:** `SCAN`, `EXPAND`, `SUBQ`, `TOPK`

```cypher
MATCH (c:Contract)-[:MODIFIED_BY]->(:Modification)-[:SUBCONTRACTED_TO]->(s:Entity),
      (c)-[:HAD_BIDDER]->(s)
WHERE NOT (c)-[:AWARDED_TO]->(s)
MATCH (c)-[:AWARDED_TO]->(w:Entity)
RETURN DISTINCT c.contractId AS contract, w.key AS winner, s.key AS subcontractor
ORDER BY contract, winner, subcontractor
```

### Q071 — The same bidder group across many authorities

Which exact groups of bidders appear together at several different authorities?

* **Signal:** a group that moves together from market to market.
* **Indicator:** OECD checklist — the same group of suppliers bidding together.
* **Why a graph:** the bidder group is the neighbourhood of a contract; the query groups by that neighbourhood and counts distinct buyers.
* **Parameters:** `$minBuyers` = 3, `$maxBidders` = 10, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `COMP`, `AGG`, `TOPK`

```cypher
MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
WITH c, x
ORDER BY x.key
WITH c, collect(DISTINCT x.key) AS bidders
WHERE size(bidders) >= 2 AND size(bidders) <= $maxBidders
MATCH (c)-[:AWARDED_BY]->(b:Entity)
WITH bidders, count(DISTINCT b) AS buyers, count(DISTINCT c) AS tenders
WHERE buyers >= $minBuyers
RETURN bidders, buyers, tenders
ORDER BY buyers DESC, tenders DESC, bidders
LIMIT $limit
```

### Q072 — Heterogeneous suppliers

Which suppliers win contracts in an unusually large number of CPV divisions?

* **Signal:** a vehicle company that supplies anything.
* **Indicator:** OCP `R048` Heterogeneous supplier.
* **Why a graph:** the division is found through the CPV hierarchy from each won contract.
* **Parameters:** `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `VARLEN`, `SUBQ`, `AGG`, `TOPK`

```cypher
MATCH (s:Entity)<-[:AWARDED_TO]-(:Contract)-[:CLASSIFIED_AS]->(:CPV)-[:PARENT*0..7]->(d:CPV)
WHERE NOT (d)-[:PARENT]->() AND s.key <> 'unidentified'
RETURN s.key AS supplier, count(DISTINCT d) AS divisions
ORDER BY divisions DESC, supplier
LIMIT $limit
```

### Q073 — One name, several tax numbers

Which raw names are shared by entities with different NIFs?

* **Signal:** related or front companies, or mistyped NIFs that hide a footprint.
* **Indicator:** entity-identity anomaly; no catalogue code.
* **Why a graph:** each entity keeps its name variants; grouping by variant across entities reveals the shared identities.
* **Parameters:** `$limit` = 200.
* **Exercises:** `SCAN`, `FILTER`, `COMP`, `AGG`, `TOPK`

```cypher
MATCH (e:Entity)
WHERE e.nif IS NOT NULL
UNWIND e.names AS variant
WITH toLower(trim(variant)) AS name, collect(DISTINCT e.nif) AS nifs
WHERE size(nifs) >= 2
RETURN name, nifs, size(nifs) AS holders
ORDER BY holders DESC, name
LIMIT $limit
```

### 8.5 Capture, dependence and circular flows (Q074–Q079)

### Q074 — Captive suppliers

Which suppliers earn at least 90 % of their value from a single authority?

* **Signal:** a supplier economically dependent on one buyer.
* **Indicator:** GTI buyer–supplier concentration (supplier dependence).
* **Why a graph:** per-supplier totals and the top buyer are both read from the supplier's neighbourhood.
* **Parameters:** `$minContracts` = 10, `$minShare` = 0.9, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `COMP`, `TOPK`, `MONEY`

```cypher
MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE s.key <> 'unidentified'
WITH s, b, count(c) AS contracts, sum(c.price) AS value
ORDER BY s.key, value DESC, b.key
WITH s, sum(contracts) AS contracts, sum(value) AS total, collect([b.key, value])[0] AS top
WHERE contracts >= $minContracts AND total > 0 AND top[1] / total >= $minShare
RETURN s.key AS supplier, contracts, total, top[0] AS buyer, top[1] / total AS share
ORDER BY total DESC, supplier
LIMIT $limit
```

### Q075 — Supplier concentration per authority (HHI)

Which authorities have the most concentrated supplier base, by Herfindahl–Hirschman index?

* **Signal:** a buyer whose spending goes to very few suppliers.
* **Indicator:** GTI buyer–supplier concentration.
* **Why a graph:** shares are computed over the buyer's supplier neighbourhood, then folded with `reduce`.
* **Parameters:** `$minSuppliers` = 5, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `COMP`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WITH b, s, sum(c.price) AS v
WHERE v > 0
WITH b, collect(v) AS vs, sum(v) AS total, count(s) AS suppliers
WHERE suppliers >= $minSuppliers
RETURN b.key AS buyer, suppliers, total,
       reduce(h = 0.0, x IN vs | h + (x / total) * (x / total)) AS hhi
ORDER BY hhi DESC, buyer
LIMIT $limit
```

### Q076 — A new supplier captures a buyer

Which suppliers, within twelve months of their first contract, take a large share of an authority's spending?

* **Signal:** a newly appearing company that quickly captures a buyer.
* **Indicator:** new-company indicator (opentender.eu, GTI) combined with supplier dependence.
* **Why a graph:** the supplier's first appearance, its buyers, and each buyer's total in the same period are three traversals chained through the same nodes.
* **Parameters:** `$from` = `date('2012-07-01')` (data starts in 2012, § 11 I-9), `$minShare` = 0.3, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `RANGE`, `FILTER`, `AGG`, `TOPK`, `TEMP`, `MONEY`

```cypher
MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)
WHERE s.key <> 'unidentified' AND c.signingDate IS NOT NULL
WITH s, min(c.signingDate) AS firstSeen
WHERE firstSeen >= $from
MATCH (s)<-[:AWARDED_TO]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate < firstSeen + duration({months: 12})
WITH s, firstSeen, b, sum(c.price) AS captured
MATCH (b)<-[:AWARDED_BY]-(other:Contract)
WHERE other.signingDate >= firstSeen AND other.signingDate < firstSeen + duration({months: 12})
WITH s, firstSeen, b, captured, sum(other.price) AS buyerTotal
WHERE buyerTotal > 0 AND captured / buyerTotal >= $minShare
RETURN s.key AS supplier, firstSeen, b.key AS buyer, captured, captured / buyerTotal AS share
ORDER BY captured DESC, supplier, buyer
LIMIT $limit
```

On 2012–2014 the cost of this question comes from the engine evaluating the
window predicate once per contract, about 24 M checks, and not from the query
form. A rewrite that computes each buyer's total once per distinct
(`b`, `firstSeen`) returned the same rows but was not measurably faster.

### Q077 — Entities that are both buyer and supplier

Which entities award contracts and also win them, and with what value in each role?

* **Signal:** public bodies or companies on both sides of the market, a precondition for circular flows.
* **Indicator:** role overlap; no catalogue code.
* **Why a graph:** one `Entity` node per party (§ 5.1 of the dataset document) makes the two roles two relationship types on the same node.
* **Parameters:** `$limit` = 200.
* **Exercises:** `SCAN`, `EXPAND`, `SUBQ`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (e:Entity)<-[:AWARDED_TO]-(c:Contract)
WHERE (e)<-[:AWARDED_BY]-(:Contract)
WITH e, count(c) AS asSupplier, sum(c.price) AS won
MATCH (e)<-[:AWARDED_BY]-(c:Contract)
RETURN e.key AS entity, asSupplier, won, count(c) AS asBuyer, sum(c.price) AS awarded
ORDER BY won DESC, entity
LIMIT $limit
```

### Q078 — Reciprocal awarding

Which pairs of entities award contracts to each other?

* **Signal:** money flowing both ways between two parties.
* **Indicator:** circular flow; no catalogue code.
* **Why a graph:** a cycle of length two in the derived award network; a flat query needs a self-join of contracts on swapped roles.
* **Parameters:** `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `COMP`, `TOPK`, `MONEY`

```cypher
MATCH (a:Entity)<-[:AWARDED_BY]-(c1:Contract)-[:AWARDED_TO]->(b:Entity),
      (b)<-[:AWARDED_BY]-(c2:Contract)-[:AWARDED_TO]->(a)
WHERE a.key < b.key
WITH a, b, collect(DISTINCT c1) AS aToB, collect(DISTINCT c2) AS bToA
RETURN a.key AS entity1, b.key AS entity2, size(aToB) AS contracts1to2, size(bToA) AS contracts2to1,
       reduce(v = 0.0, x IN aToB | v + x.price) AS value1to2,
       reduce(v = 0.0, x IN bToA | v + x.price) AS value2to1
ORDER BY contracts1to2 + contracts2to1 DESC, entity1, entity2
LIMIT $limit
```

### Q079 — Three-party award cycles

Which triples of entities form a cycle A awards B, B awards C, C awards A?

* **Signal:** circular flows that disguise a transfer through an intermediary.
* **Indicator:** circular flow; no catalogue code.
* **Why a graph:** a six-hop cycle through three contracts; a flat query needs five joins.
* **Parameters:** `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`

```cypher
MATCH (a:Entity)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(b:Entity),
      (b)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(c:Entity),
      (c)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(a)
WHERE a.key < b.key AND a.key < c.key AND b <> c
  AND NOT a.key = 'unidentified' AND NOT b.key = 'unidentified' AND NOT c.key = 'unidentified'
RETURN a.key AS entity1, b.key AS entity2, c.key AS entity3, count(*) AS contractTriples
ORDER BY contractTriples DESC, entity1, entity2, entity3
LIMIT $limit
```

### 8.6 Execution: modifications and payments (Q080–Q084)

### Q080 — Modifications that raise the price substantially

Which contracts were modified to a price at least `$minIncrease` above the awarded one?

* **Signal:** a contract won low and raised after award.
* **Indicator:** EU art. 72 (limits on modifications during the term); relative contract value modification.
* **Why a graph:** the modifications are the contract's `MODIFIED_BY` neighbourhood; the latest one is selected per contract.
* **Parameters:** `$minIncrease` = 0.5, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `COMP`, `TOPK`, `MONEY`

```cypher
MATCH (c:Contract)-[:MODIFIED_BY]->(m:Modification)
WHERE c.price > 0
WITH c, m
ORDER BY c.contractId, m.modificationKey
WITH c, last(collect(m.newPrice)) AS finalPrice, count(m) AS modifications
WHERE finalPrice >= (1 + $minIncrease) * c.price
MATCH (c)-[:AWARDED_BY]->(b:Entity)
RETURN c.contractId AS contract, b.key AS buyer, c.price AS awarded, finalPrice,
       finalPrice / c.price - 1 AS increase, modifications
ORDER BY increase DESC, contract, buyer
LIMIT $limit
```

### Q081 — Authorities that modify many contracts many times

Which authorities have the most contracts modified at least `$minModifications` times?

* **Signal:** systematic renegotiation after award.
* **Indicator:** repeated contract amendments; no catalogue code verified.
* **Why a graph:** per contract degree on `MODIFIED_BY`, aggregated per buyer.
* **Parameters:** `$minModifications` = 3, `$limit` = 50.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `TOPK`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:MODIFIED_BY]->(m:Modification)
WITH b, c, count(m) AS modifications
WHERE modifications >= $minModifications
RETURN b.key AS buyer, count(c) AS contracts, max(modifications) AS mostModifications
ORDER BY contracts DESC, buyer
LIMIT $limit
```

### Q082 — Repeated payment overruns in one relationship

Which authority–supplier pairs repeatedly end contracts paid well above the awarded value?

* **Signal:** a relationship in which overruns are the rule.
* **Indicator:** awarded-versus-paid gap (execution-stage indicator).
* **Why a graph:** repetition is counted on the pair.
* **Parameters:** `$overrun` = 0.2, `$minRepeats` = 3, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `FILTER`, `AGG`, `TOPK`, `MONEY`

```cypher
MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.closeDate IS NOT NULL AND c.price > 0 AND c.effectivePrice > (1 + $overrun) * c.price
WITH b, s, count(c) AS overruns, sum(c.effectivePrice - c.price) AS extra
WHERE overruns >= $minRepeats
RETURN b.key AS buyer, s.key AS supplier, overruns, extra
ORDER BY extra DESC, buyer, supplier
LIMIT $limit
```

### Q083 — Overruns without a registered modification

Which closed contracts were paid well above the awarded value without any registered modification?

* **Signal:** extra payment without the legal act that should justify it.
* **Indicator:** awarded-versus-paid gap without amendment; no catalogue code.
* **Why a graph:** the absence of a `MODIFIED_BY` neighbour is a negative pattern.
* **Parameters:** `$overrun` = 0.2, `$limit` = 200.
* **Exercises:** `SCAN`, `FILTER`, `SUBQ`, `EXPAND`, `TOPK`, `MONEY`

```cypher
MATCH (c:Contract)
WHERE c.closeDate IS NOT NULL AND c.price > 0
  AND c.effectivePrice > (1 + $overrun) * c.price
  AND NOT (c)-[:MODIFIED_BY]->()
MATCH (c)-[:AWARDED_BY]->(b:Entity)
RETURN c.contractId AS contract, b.key AS buyer, c.price AS awarded, c.effectivePrice AS paid
ORDER BY paid - awarded DESC, contract, buyer
LIMIT $limit
```

### Q084 — Price outliers within a CPV code

Which contract lines are priced far above the usual value for their CPV code?

* **Signal:** overpricing relative to comparable purchases.
* **Indicator:** price outlier by product category; no catalogue code verified.
* **Why a graph:** the comparison set is the in-neighbourhood of the `CPV` node; the value sits on the `CLASSIFIED_AS` relationship.
* **Parameters:** `$minN` = 30, `$factor` = 10, `$limit` = 100.
* **Exercises:** `SCAN`, `EXPAND`, `AGG`, `FILTER`, `TOPK`, `RELIDX`, `MONEY`

```cypher
MATCH (:Contract)-[r:CLASSIFIED_AS]->(v:CPV)
WITH v, percentileCont(r.value, 0.5) AS median, percentileCont(r.value, 0.99) AS p99, count(r) AS n
WHERE n >= $minN AND median > 0
MATCH (c:Contract)-[r:CLASSIFIED_AS]->(v)
WHERE r.value > p99 AND r.value > $factor * median
RETURN v.code AS cpv, c.contractId AS contract, r.value AS value, median, r.value / median AS ratio
ORDER BY ratio DESC, cpv, contract
LIMIT $limit
```

## 9. Section F — Paths, similarity and graph algorithms (Q085–Q096)

### 9.1 Projections

GoGraph exposes graph algorithms as Go functions over a `*csr.CSR[W]`
(`search/`, `search/centrality/`, `search/community/`) and registers no
algorithm procedure in Cypher (`cypher/procs/builtin_db.go` registers only
`db.*`). It has no projection by label or relationship type. Each algorithm
question therefore runs on one of two projections that `PortalBaseQuestions`
builds once per store (`bench/perf/tasks/portalbase/questions_projection.go`):

* **P1 — award network** (buyer–supplier). Rows streamed from
  ```cypher
  MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
  WHERE b.key <> 'unidentified' AND s.key <> 'unidentified'
  RETURN b.key AS buyer, s.key AS supplier, c.price AS value
  ```
  are summed per pair in Go and added with
  `adjlist.New[string, float64](adjlist.Config{})` and `AddEdge(buyer, supplier, value)`
  (`graph/adjlist/adjlist.go`). Undirected algorithms read
  `csr.BuildSymmetricFromAdjList(a)` (`graph/csr/symmetric_build.go`), directed
  ones `csr.BuildFromAdjList(a)` (`graph/csr/csr.go`). Node ids map back to
  entity keys through `a.Mapper().Resolve(id)` (`graph/mapper.go`).
* **P2 — co-bidding network** (supplier–supplier). Rows streamed from
  ```cypher
  MATCH (c:Contract)-[:HAD_BIDDER]->(x:Entity)
  WITH c, collect(DISTINCT x.key) AS bs
  WHERE size(bs) >= 2 AND size(bs) <= $maxBidders
  UNWIND bs AS s1
  UNWIND bs AS s2
  WITH s1, s2 WHERE s1 < s2 AND s1 <> 'unidentified' AND s2 <> 'unidentified'
  RETURN s1, s2
  ```
  are counted per pair in Go (weight = shared tenders) and built as an
  undirected CSR as for P1. `$maxBidders` = 10.

The projection rows are aggregated in Go rather than in Cypher because a
per-pair aggregation can exceed `exec.DefaultMaxGroups` (1 000 000 groups,
`cypher/exec/eager_aggregation.go`). The pairs are sorted by key before
`AddEdge`, so the node ids, and with them every algorithm output, are identical
from run to run. Building a projection is `PortalBaseQuestions` work: its cost
is outside the algorithm records. Q095 builds its restricted network once, in
its preparation step (unmeasured).

**Digests.** Scores (`float64`) are rounded to 9 significant digits before
digesting, because parallel reductions may differ in the last bits
(`search/centrality/pagerank.go`, `brandes_parallel.go`). A partition is
digested through its report rows (Q091), which name each community by its
sorted member keys, because community ids carry no meaning. `community.LeidenCtx` is
deterministic for a given CSR (`search/community/leiden.go`, Determinism);
`community.DefaultLabelPropagationOptions()` selects the **asynchronous** mode
with seed 0 (`search/community/label_propagation.go`), deterministic for a given
CSR and seed.

**Report rows.** An algorithm's output is rendered as rows after the clock
stops, sorted by the score rounded to 9 significant digits, then by entity key.

### 9.2 Questions

### Q085 — How are two entities connected?

What is the shortest chain of contracts, bids and invitations linking supplier `$a` to supplier `$b`?

* **Purpose:** explain the link between two companies in a story.
* **Parameters:** `($a, $b)` from `PAIRS`.
* **Exercises:** `SEEK-U`, `SPATH`, `COMP`

```cypher
MATCH (a:Entity {key: $a}), (b:Entity {key: $b})
MATCH p = shortestPath((a)-[:AWARDED_BY|AWARDED_TO|HAD_BIDDER|INVITED*..8]-(b))
WHERE none(n IN nodes(p) WHERE coalesce(n.key, '') = 'unidentified')
RETURN length(p) AS hops, [n IN nodes(p) | coalesce(n.key, n.contractId)] AS chain
```

The sentinel test reads `coalesce(n.key, '')`: a `Contract` node has no `key`,
so `n.key = 'unidentified'` is null on it, `none()` over a list holding a null
and no true is null (TCK `Quantifier1` [10]), and no path through a contract
would qualify. Same in Q086.

### Q086 — All shortest co-bidding links between two suppliers

Through which tenders, at the shortest distance, are suppliers `$a` and `$b` linked as co-bidders or co-winners?

* **Purpose:** enumerate the alternative links an investigation must check.
* **Parameters:** `($a, $b)` from `PAIRS`; `$limit` = 50.
* **Exercises:** `SEEK-U`, `SPATH`, `COMP`, `TOPK`

```cypher
MATCH (a:Entity {key: $a}), (b:Entity {key: $b})
MATCH p = allShortestPaths((a)-[:HAD_BIDDER|AWARDED_TO*..6]-(b))
WHERE none(n IN nodes(p) WHERE coalesce(n.key, '') = 'unidentified')
WITH p, [n IN nodes(p) | coalesce(n.key, n.contractId)] AS chain
RETURN length(p) AS hops, chain
ORDER BY chain
LIMIT $limit
```

### Q087 — An authority's contract neighbourhood

How many distinct entities lie within one, two and three contract hops of authority `$buyer`?

* **Purpose:** the extent of an authority's commercial network.
* **Parameters:** `$buyer` from `MID_BUYERS` (bounded fan-out, § 11 I-11).
* **Exercises:** `SEEK-U`, `SPATH`, `AGG`, `TOPK`

```cypher
MATCH (b:Entity {key: $buyer})
MATCH p = shortestPath((b)-[:AWARDED_BY|AWARDED_TO*..6]-(x:Entity))
WHERE x <> b
RETURN length(p) / 2 AS contractHops, count(x) AS entities
ORDER BY contractHops
```

One single-source `shortestPath` per reachable entity gives each entity's
distance without enumerating every path: `min(length(p))` over every `*2..6`
path exceeds the variable-length traversal cap (`exec.ErrVarLenCapExceeded`)
even on the synthetic sample. Both relationship types point from a contract to
an entity, so an entity-to-entity path has even length, and `x <> b` makes it at
least 2. On the synthetic sample the two forms give identical
(`contractHops`, `entities`) rows for every buyer at `*..4` versus `*2..4`.

### Q088 — Re-launched tenders

Which announcements have the longest chains of predecessor notices?

* **Signal:** a tender re-launched many times (signal for review of failed or manipulated procedures; no catalogue code).
* **Why a graph:** the chain is a variable-length walk over `PRECEDED_BY`.
* **Parameters:** `$limit` = 50.
* **Exercises:** `SCAN`, `VARLEN`, `AGG`, `TOPK`

```cypher
MATCH p = (a:Announcement)-[:PRECEDED_BY*1..20]->(:Announcement)
WITH a, max(length(p)) AS predecessors
RETURN a.announcementId AS announcement, predecessors
ORDER BY predecessors DESC, announcement
LIMIT $limit
```

### Q089 — Suppliers serving the same authorities

Which suppliers share the largest part of their buyer base with supplier `$supplier` (Jaccard similarity)?

* **Signal:** firms with overlapping clienteles — related companies, or a market split between partners.
* **Indicator:** OECD market allocation (concept); similarity has no catalogue code.
* **Why a graph:** buyer sets are neighbourhoods; the overlap is computed by walking from the shared buyers.
* **Parameters:** `$supplier` from `SUPPLIERS`, `$limit` = 20.
* **Exercises:** `SEEK-U`, `EXPAND`, `AGG`, `COMP`, `TOPK`

```cypher
MATCH (s1:Entity {key: $supplier})<-[:AWARDED_TO]-(:Contract)-[:AWARDED_BY]->(b:Entity)
WITH s1, collect(DISTINCT b) AS buyers1
UNWIND buyers1 AS b
MATCH (b)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(s2:Entity)
WHERE s2 <> s1 AND s2.key <> 'unidentified'
WITH s1, size(buyers1) AS n1, s2, count(DISTINCT b) AS shared
MATCH (s2)<-[:AWARDED_TO]-(:Contract)-[:AWARDED_BY]->(b2:Entity)
WITH s2, n1, shared, count(DISTINCT b2) AS n2
RETURN s2.key AS supplier, shared, toFloat(shared) / (n1 + n2 - shared) AS jaccard
ORDER BY jaccard DESC, supplier
LIMIT $limit
```

### Q090 — Closed markets (weakly connected components)

Which groups of authorities and suppliers trade only among themselves, disconnected from the rest of the market?

* **Signal:** isolated buyer–supplier clusters.
* **Indicator:** NET (closed buyer–supplier groups).
* **Why a graph:** components are a global property of the network; no flat query computes them.
* **API:** `search.WCCCtx(ctx, c)` → `(component []int, k int, err error)` (`search/wcc.go`) on P1 (`csr.BuildSymmetricFromAdjList`). The task reports one row per component with columns `rank`, `size`, `members`, `components`: rank 0 is the largest (giant) component, its members omitted; then the 20 largest other components with their member keys sorted. Every row carries the number of components.
* **Exercises:** `ALGO`

### Q091 — Communities that trade among themselves (Leiden)

Which communities of the award network keep most of their members' value inside the community?

* **Signal:** buyers and suppliers that trade almost only with each other.
* **Indicator:** NET.
* **Why a graph:** community detection optimises over the whole network.
* **API:** `community.LeidenCtx(ctx, c, community.DefaultLeidenOptions())` → `(Partition, error)`, `Partition{Community []int, NumCommunities int}` (`search/community/leiden.go`) on P1, symmetric. The task then computes, per community with at least 2 buyers and 2 suppliers, the share of its members' award value on intra-community edges, and reports the 20 communities with the highest share (ties by smallest member key).
* **Exercises:** `ALGO`, `MONEY`

### Q092 — Communities by label propagation

The same question as Q091 answered with label propagation.

* **Purpose:** a second, cheaper community method; its agreement with Q091 is part of the evidence an investigator weighs.
* **API:** `community.LabelPropagationCtx(ctx, c, community.DefaultLabelPropagationOptions())` → `(Partition, error)` (`search/community/label_propagation.go`) on P1, symmetric; same report as Q091.
* **Exercises:** `ALGO`, `MONEY`

### Q093 — Suppliers more central than their size

Which suppliers have a PageRank far above what their number of contracts predicts?

* **Signal:** a small supplier positioned at the centre of the award flow.
* **Indicator:** NET (network centrality); no catalogue code.
* **Why a graph:** PageRank is a whole-network measure.
* **API:** `centrality.PageRankCtx(ctx, c, centrality.DefaultPageRankOptions())` → `(ranks []float64, iterations int, err error)` (`search/centrality/pagerank.go`) on P1, directed buyer → supplier (`csr.BuildFromAdjList`). The task reports the 50 suppliers with the highest ratio of rank to contract count (contract counts from the P1 rows).
* **Exercises:** `ALGO`

### Q094 — Suppliers structurally closest to an authority

Beyond its direct suppliers, which suppliers are closest to authority `$buyer` in the award network?

* **Purpose:** find the companies one step removed from a buyer (suppliers of its peers).
* **Parameters:** `$buyer` from `BUYERS`.
* **API:** `centrality.PersonalisedPushPageRankCtx(ctx, c, src, centrality.DefaultPPRPushOptions())` → `([]float64, error)` (`search/centrality/ppr_push.go`) on P1, symmetric; `src` resolved with `a.Mapper().Lookup($buyer)`. The task reports the 20 highest-scored suppliers that are neither `$buyer` nor its direct suppliers; suppliers with score 0 (not reached) are not reported, and a buyer that is not in P1 gives an empty result.
* **Exercises:** `ALGO`

### Q095 — Broker bidders (betweenness)

Which bidders link otherwise separate groups of co-bidders?

* **Signal:** an intermediary that coordinates several bidding groups.
* **Indicator:** OECD bid rigging (coordination), NET centrality.
* **Why a graph:** betweenness counts shortest paths through every node of the network.
* **API:** `centrality.BetweennessParallelCtx(ctx, c, 0)` → `([]float64, error)` (`search/centrality/brandes_parallel.go`) on P2, symmetric, restricted to suppliers with at least `$minBids` = 20 bids (§ 11 I-12): the subgraph of P2 induced by the suppliers with `count(DISTINCT c) >= 20` `HAD_BIDDER` contracts, built in the question's preparation step. The task reports the 50 highest scores; bidders with score 0 are not reported.
* **Exercises:** `ALGO`

### Q096 — Dense co-bidding cores (k-core)

Which suppliers belong to the densest cores of the co-bidding network?

* **Signal:** a tightly knit set of firms that always bid against each other — the structure of a cartel.
* **Indicator:** OECD bid rotation and cover bidding (group structure).
* **Why a graph:** coreness is a peeling of the whole network.
* **API:** `search.KCoreCtx(ctx, c)` → `([]int, error)` (`search/kcore.go`) on P2, symmetric. The task reports the maximum coreness and the members of the maximal core, sorted.
* **Exercises:** `ALGO`

## 10. Section G — Writes (Q097–Q100)

Write questions run through `Engine.RunInTx` in the namespace of section 2.1.
Q097–Q099 return no rows (no `RETURN`); the evidence that they wrote is Q100's
row. Their scalar parameters come from a **seeded scalar stream**: the `k`-th
scalar of an execution is `mix(mix(seed ^ fnv64a(id) ^ item) + k)`
(`scalarDraw`, `bench/perf/tasks/portalbase/questions_g.go`), a function of the
run seed, the question and the feed item only, as the pool draw is.

### Q097 — Flag a contract for investigation

Record that contract `$contractId` raised flag `$flag`.

* **Purpose:** the investigator's annotation; idempotent.
* **Parameters:** `$contractId` from `CONTRACTS`; `$flag` = one of the question ids `Q045`–`Q084`, drawn from the question's seeded scalar stream (below).
* **Exercises:** `SEEK-U`, `WRITE`

```cypher
MATCH (c:Contract {contractId: $contractId})
MERGE (f:RedFlag {key: $flag})
MERGE (c)-[:FLAGGED_AS]->(f)
```

### Q098 — Record a review status

Set the review status and date of contract `$contractId`.

* **Purpose:** update a property of an indexed, constrained node.
* **Parameters:** `$contractId` from `CONTRACTS`; `$status` = one of `'open'`, `'cleared'`, `'referred'`, drawn from the question's seeded scalar stream; `$on` = `$from` of a `WINDOWS` draw.
* **Exercises:** `SEEK-U`, `WRITE`, `TEMP`

```cypher
MATCH (c:Contract {contractId: $contractId})
SET c.reviewStatus = $status, c.reviewedOn = $on
```

### Q099 — Register a new contract

Register a contract `bench-<worker>-<iteration>` awarded by `$buyer` to `$supplier` under CPV `$cpv`.

* **Purpose:** the ingestion of a new contract through Cypher: unique and NOT NULL constraint checks, index maintenance, relationship creation.
* **Parameters:** `$id` = `bench-<worker index>-<iteration>`; `$buyer` from `BUYERS`; `$supplier` from `SUPPLIERS`; `$cpv` from `CPVS`; `$price` = a whole number of euros in [1 000, 100 000), drawn from the question's seeded scalar stream; `$date` = `$from` of a `WINDOWS` draw; `$year` = the year of `$date`.
* **Exercises:** `SEEK-U`, `WRITE`, `RELIDX`, `TEMP`

```cypher
MATCH (b:Entity {key: $buyer}), (s:Entity {key: $supplier}), (v:CPV {code: $cpv})
CREATE (c:Contract {contractId: $id, price: $price, year: $year,
                    publicationDate: $date, signingDate: $date})
CREATE (c)-[:AWARDED_BY {position: 0}]->(b)
CREATE (c)-[:AWARDED_TO {position: 0}]->(s)
CREATE (c)-[:CLASSIFIED_AS {position: 0, value: $price}]->(v)
```

### Q100 — Remove the benchmark writes

Delete every node and property written by Q097–Q099.

* **Purpose:** restore the graph; `Verify` checks that the node and relationship counts per label and type equal those recorded before Q097.
* **Parameters:** none.
* **Exercises:** `SCAN`, `FILTER`, `OPT`, `AGG`, `WRITE`

```cypher
OPTIONAL MATCH (c:Contract)
WHERE c.contractId STARTS WITH 'bench-'
DETACH DELETE c
WITH count(c) AS removedContracts
OPTIONAL MATCH (f:RedFlag)
DETACH DELETE f
WITH removedContracts, count(f) AS removedFlags
OPTIONAL MATCH (r:Contract)
WHERE r.reviewStatus IS NOT NULL
REMOVE r.reviewStatus, r.reviewedOn
RETURN removedContracts, removedFlags, count(r) AS reviewedReset
```

`OPTIONAL MATCH` keeps one row when nothing matches, so each step runs even
when an earlier one found nothing; deleting or removing on `null` is a no-op.

## 11. Interpretation choices

Each choice below was made where the request or the data admits more than one
reading. The choice is applied in the queries above.

| Id | Question(s) | Choice made | Alternative rejected |
|---|---|---|---|
| I-1 | Q009, Q010 | "Value awarded to an entity" is answered in **both** readings: to a supplier (Q009) and by an authority (Q010). | one reading only |
| I-2 | Q015, Q018, Q019, Q023, Q082, Q083 | **Paid** = `effectivePrice` of contracts with `closeDate` set. `effectivePrice` is 0 in 1 502 598 contracts and `closeDate` empty in 1 537 992 (profile of the full snapshot): an open contract has no paid value yet. | summing `effectivePrice` over every contract, which counts open contracts as paid 0 |
| I-3 | every value question | A contract with several suppliers or authorities contributes its full `price` to each of them; the data has no per-party split. | dividing the price by the number of parties |
| I-4 | Q014 | "Last two years" = the two most recent `c.year` values in the graph (2013–2014 on the reference subset), not the calendar. | wall-clock years, which would be empty on a historical subset |
| I-5 | Q016 | **Natural person** = NIF-keyed entity whose NIF starts with `1`, `2` or `3`, or with `45`. No field identifies persons: `AWARDED_TO.entityType` is set in 3 431 of 2 351 518 occurrences. The Tax Authority assigns ranges 2 and 3 to individuals (Portal das Finanças notice on the new NIF range); range 1 and prefix `45` follow Decreto-Lei n.º 14/2013 as summarised by secondary sources, **to be confirmed against the decree text**. Name-keyed entities cannot be classified and are excluded. | `entityType`, unusable |
| I-6 | Q016 | "Similar" = execution period and value each within ±10 % of the earlier contract, same authority, later year. | a fixed absolute band |
| I-7 | Q017, Q019, Q021, Q031–Q033 | District and municipality are those of the **place of execution** (`EXECUTED_IN`). Entities carry no district or municipality, and neither does the raw data (`adjudicante[]` has only a NUTS code; the registry has no address). A contract located only at country level is excluded; a contract with several places counts once per district or municipality. | the authority's location, which is not in the data |
| I-8 | Q017 | "Top 20" ranks by awarded value, ties by key. | by contract count |
| I-9 | Q076 | A supplier is "new" when its first contract is on or after 2012-07-01: the data starts in 2012, so earlier first appearances are left-censored. | any first appearance |
| I-10 | Q080 | `Modification.newPrice` (`modifContratoPrecoAlterado`) is read as the contract price after the modification, and the latest modification by `modificationKey` gives the final price. **To be confirmed** on a sample of records against the published contract pages. | reading it as the price change |
| I-11 | Q087 | The neighbourhood question draws authorities with 20–200 contracts (`MID_BUYERS`): a six-hop expansion from the largest authorities enumerates millions of paths. | the `BUYERS` pool |
| I-12 | Q095 | Betweenness runs on the co-bidding network restricted to suppliers with at least 20 bids; Brandes' algorithm costs O(V·E). | the full co-bidding network |
| I-13 | Q055–Q059, Q048 | Thresholds are the 2008-wording CCP ceilings (section 1.2), as query constants. Q055 and Q059 use the goods-and-services ceiling for every contract type. | per-type ceilings in Q055/Q059 |
| I-14 | Q015 | "Largest difference" orders by the absolute value of paid − awarded, so overruns and shortfalls both surface. | signed order (overruns only) |
| I-15 | Q045 | Single bid is counted only on contracts with recorded bidders (`HAD_BIDDER` present) and a non-direct-award procedure. | counting contracts with no recorded bidders as single-bid |

## 12. Validation and open points

### 12.1 Validation status

Every query has run on the synthetic sample (dataset document § 7) through the
task types, and its result is pinned by the golden files
(`bench/perf/tasks/portalbase/golden/questions_<section>.golden`): every read and
algorithm question returns rows for at least one golden item. Runs on the
reference subset are pending. Points confirmed on GoGraph (in-memory engine and
the bulk-built store):

* **Order preserved into `collect`** after `ORDER BY` (Q017, Q052, Q068, Q071,
  Q074, Q080): `MATCH (n:N) WITH n ORDER BY n.v DESC WITH collect(n.v) AS l`
  returns the sorted list, also per group. openCypher leaves the order of
  `collect` undefined; GoGraph keeps the input order, as Neo4j does.
* **Lists as grouping keys** (Q052, Q071): grouping by a list value works.
* **Pattern predicates inside `NOT (… AND …)`** (Q069) work, and **inside a
  list comprehension's or quantifier's `WHERE` in a projection item** (Q066)
  work since rmp #3309.
* **Path predicates on `shortestPath` / `allShortestPaths`** (Q085, Q086) are
  applied during the search: the result is the shortest path that satisfies
  the predicate, as in Neo4j. `shortestPath` is not part of openCypher 9 or the
  TCK.
* **Aggregating a deleted variable** (Q100): `count(c)` after
  `DETACH DELETE c` counts the deleted rows (TCK Delete4 [1], [2] cover
  `count(*)`).

GoGraph defects found while implementing the catalogue:

| rmp | Defect | Questions | Status |
|---|---|---|---|
| #3309 | A pattern predicate in a list comprehension's or quantifier's `WHERE` was rejected in a projection item | Q066 | fixed |
| #3310 | A typed pattern predicate in `WHERE` was wrong on a bulk-built graph | Q025, Q050, Q051, Q053, Q059, Q069, Q070, Q072, Q077, Q083 | fixed |
| #3311 | A named variable-length path bound after `WITH` was malformed | none in the final queries (found while checking Q087) | fixed |
| #3312 | `RETURN … ORDER BY` ignored comprehension keys over variables not returned | — | fixed |
| — | `shortestPath` / `allShortestPaths` with a path predicate fail with `exec: variable-length expand safety cap exceeded` on a pair whose shortest qualifying path is near the length bound, or absent, where the same search without the predicate succeeds | Q085, Q086 | open; no task yet |

Open points:

* **Undirected variable-length expansion with a type alternation** (Q085–Q087)
  on high-degree hubs: cost to be measured on the reference subset, together
  with the shortest-path defect above.
* **Group counts on the full snapshot:** Q016, Q019, Q055, Q060, Q066, Q067,
  Q078 and Q080 group per contract, per pair or per contract pair. They fit
  `exec.DefaultMaxGroups` (1 000 000) on the reference subset (250 516
  contracts) and may exceed it on the full snapshot (2 309 350 contracts).

### 12.2 Unsupported features

| Need | Status in GoGraph | Adaptation |
|---|---|---|
| Graph algorithms from Cypher (`CALL gds.*`-style) | not available: only `db.*` procedures are registered | Go API on a projection (section 9) |
| Projection by label or type | not available | P1/P2 built from Cypher rows (section 9.1) |
| Similarity functions (Jaccard, string distance) | not available | Jaccard by set arithmetic (Q089); near-duplicates by exact equality (Q060) |
| Quantified path patterns (GQL) | not part of openCypher 9 | variable-length relationships |

## 13. Coverage matrix

Codes: `SEEK-U` unique-constraint index seek · `SEEK-H` hash-index seek ·
`RANGE` btree index on a non-key property · `SCAN` label scan · `FILTER`
predicate filter · `EXPAND` fixed-length expand or join · `VARLEN`
variable-length expand · `SPATH` shortest path · `OPT` OPTIONAL MATCH · `AGG`
aggregation · `TOPK` ordering and top-k · `COMP` list or pattern comprehension,
`reduce`, `UNWIND`/`collect` · `SUBQ` pattern predicate or subquery · `TEMP`
temporal function or arithmetic · `MONEY` money arithmetic · `RELIDX`
relationship-property access · `ALGO` Go graph algorithm · `WRITE` write path.
`RF` marks a red-flag question.

| Q | RF | SEEK-U | SEEK-H | RANGE | SCAN | FILTER | EXPAND | VARLEN | SPATH | OPT | AGG | TOPK | COMP | SUBQ | TEMP | MONEY | RELIDX | ALGO | WRITE |
|---|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|:-:|
| Q001 |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |
| Q002 |  | ● |  |  |  |  | ● |  |  | ● |  |  | ● |  |  |  | ● |  |  |
| Q003 |  |  | ● |  |  |  |  |  |  |  |  |  | ● |  |  |  |  |  |  |
| Q004 |  |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |
| Q005 |  | ● |  |  |  |  |  |  |  |  |  |  | ● |  |  |  |  |  |  |
| Q006 |  | ● |  |  |  |  |  |  |  |  |  | ● | ● |  |  |  |  |  |  |
| Q007 |  | ● |  |  |  |  | ● | ● |  | ● |  |  | ● |  |  |  |  |  |  |
| Q008 |  | ● |  |  |  |  | ● |  |  | ● |  | ● |  |  |  |  |  |  |  |
| Q009 |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |  | ● |  |  |  |
| Q010 |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |  | ● |  |  |  |
| Q011 |  | ● |  | ● |  |  | ● |  |  |  | ● | ● |  |  | ● |  |  |  |  |
| Q012 |  |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q013 |  |  |  | ● |  |  | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q014 |  |  |  | ● |  |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q015 | ● | ● |  |  |  | ● | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q016 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q017 |  |  |  |  | ● |  | ● |  |  | ● | ● | ● | ● |  |  | ● |  |  |  |
| Q018 |  | ● |  |  |  |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q019 |  |  |  |  | ● |  | ● |  |  | ● | ● | ● | ● |  |  | ● |  |  |  |
| Q020 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q021 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q022 |  | ● |  |  |  |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q023 |  |  |  |  | ● |  |  |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q024 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q025 |  |  |  |  | ● |  | ● | ● |  |  | ● | ● |  | ● |  | ● | ● |  |  |
| Q026 |  |  |  | ● |  |  |  |  |  |  |  | ● |  |  | ● |  |  |  |  |
| Q027 |  |  |  | ● |  | ● |  |  |  |  | ● |  |  |  |  | ● |  |  |  |
| Q028 |  |  |  |  | ● | ● |  |  |  |  | ● | ● |  |  | ● | ● |  |  |  |
| Q029 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q030 |  | ● |  |  |  |  | ● | ● |  |  | ● | ● |  |  |  | ● | ● |  |  |
| Q031 |  | ● |  |  |  |  | ● | ● |  |  | ● |  |  |  |  | ● |  |  |  |
| Q032 |  |  |  |  | ● |  | ● |  |  | ● | ● | ● |  |  |  | ● |  |  |  |
| Q033 |  |  |  |  | ● |  | ● |  |  | ● | ● | ● |  |  |  |  |  |  |  |
| Q034 |  |  |  | ● | ● |  |  | ● |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q035 |  |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q036 |  |  |  |  | ● |  | ● |  |  | ● | ● | ● |  |  |  |  |  |  |  |
| Q037 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q038 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q039 |  |  |  |  | ● |  | ● |  |  | ● | ● | ● |  |  |  |  |  |  |  |
| Q040 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q041 |  |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  |  | ● |  |  |
| Q042 |  |  |  |  | ● |  |  |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q043 |  |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  | ● |  |  |  |  |
| Q044 |  |  |  |  | ● |  | ● |  |  |  |  | ● | ● |  |  |  |  |  |  |
| Q045 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● | ● |  |  |  |  |  |  |
| Q046 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q047 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● | ● |  |  |  |  |  |  |
| Q048 | ● | ● |  |  | ● | ● | ● |  |  |  | ● | ● | ● |  |  | ● |  |  |  |
| Q049 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● | ● |  |  |  |  |  |  |
| Q050 | ● |  |  |  | ● | ● | ● |  |  |  |  | ● |  | ● |  |  |  |  |  |
| Q051 | ● |  |  |  | ● | ● | ● |  |  |  |  | ● |  | ● |  |  |  |  |  |
| Q052 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● | ● |  |  |  |  |  |  |
| Q053 | ● |  |  |  | ● |  | ● | ● |  |  | ● | ● |  | ● |  |  |  |  |  |
| Q054 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q055 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  | ● | ● |  |  |  |
| Q056 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q057 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q058 | ● |  |  | ● |  |  | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q059 | ● |  |  |  | ● |  | ● | ● |  |  | ● | ● | ● | ● | ● | ● |  |  |  |
| Q060 | ● |  |  |  | ● | ● | ● |  |  |  |  | ● |  |  | ● |  |  |  |  |
| Q061 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  | ● | ● |  |  |  |
| Q062 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  | ● |  |  |  |  |
| Q063 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  | ● |  |  |  |  |
| Q064 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  | ● |  |  |  |  |
| Q065 | ● |  |  | ● | ● | ● | ● |  |  |  |  | ● |  |  | ● |  |  |  |  |
| Q066 | ● | ● |  |  |  | ● | ● |  |  |  | ● | ● | ● | ● |  |  |  |  |  |
| Q067 | ● |  |  |  | ● |  | ● |  |  | ● | ● | ● | ● |  |  |  |  |  |  |
| Q068 | ● |  |  |  | ● |  | ● |  |  | ● | ● | ● | ● |  |  |  |  |  |  |
| Q069 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● |  | ● |  |  |  |  |  |
| Q070 | ● |  |  |  | ● |  | ● |  |  |  |  | ● |  | ● |  |  |  |  |  |
| Q071 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● | ● |  |  |  |  |  |  |
| Q072 | ● |  |  |  | ● |  | ● | ● |  |  | ● | ● |  | ● |  |  |  |  |  |
| Q073 | ● |  |  |  | ● | ● |  |  |  |  | ● | ● | ● |  |  |  |  |  |  |
| Q074 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● | ● |  |  | ● |  |  |  |
| Q075 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● | ● |  |  | ● |  |  |  |
| Q076 | ● |  |  | ● | ● | ● | ● |  |  |  | ● | ● |  |  | ● | ● |  |  |  |
| Q077 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● |  | ● |  | ● |  |  |  |
| Q078 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● | ● |  |  | ● |  |  |  |
| Q079 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q080 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● | ● |  |  | ● |  |  |  |
| Q081 | ● |  |  |  | ● |  | ● |  |  |  | ● | ● |  |  |  |  |  |  |  |
| Q082 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  | ● |  |  |  |
| Q083 | ● |  |  |  | ● | ● | ● |  |  |  |  | ● |  | ● |  | ● |  |  |  |
| Q084 | ● |  |  |  | ● | ● | ● |  |  |  | ● | ● |  |  |  | ● | ● |  |  |
| Q085 |  | ● |  |  |  |  |  |  | ● |  |  |  | ● |  |  |  |  |  |  |
| Q086 |  | ● |  |  |  |  |  |  | ● |  |  | ● | ● |  |  |  |  |  |  |
| Q087 |  | ● |  |  |  |  |  |  | ● |  | ● | ● |  |  |  |  |  |  |  |
| Q088 | ● |  |  |  | ● |  |  | ● |  |  | ● | ● |  |  |  |  |  |  |  |
| Q089 | ● | ● |  |  |  |  | ● |  |  |  | ● | ● | ● |  |  |  |  |  |  |
| Q090 | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |
| Q091 | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  | ● |  |
| Q092 |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  | ● |  |
| Q093 | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |
| Q094 |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |
| Q095 | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |
| Q096 | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |
| Q097 |  | ● |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  |  | ● |
| Q098 |  | ● |  |  |  |  |  |  |  |  |  |  |  |  | ● |  |  |  | ● |
| Q099 |  | ● |  |  |  |  |  |  |  |  |  |  |  |  | ● |  | ● |  | ● |
| Q100 |  |  |  |  | ● | ● |  |  |  | ● | ● |  |  |  |  |  |  |  | ● |
| **Total** | **49** | **23** | **2** | **9** | **64** | **33** | **73** | **9** | **3** | **12** | **72** | **78** | **26** | **11** | **15** | **41** | **6** | **7** | **4** |
