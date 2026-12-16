# ADR-018: Copy fixed-width edge weights into adjacency entries

## Status

Accepted (D18, conditional rule decided 2026-12-11; outcome measured by task 3386; default set by D543). Implemented.

## Context

Under ADR-006 the weight lives in the relationship record. A weighted cursor search (Dijkstra) that reads it there makes one dependent relationship-record read per relaxed edge. The rule (gap analysis §18): keep the weight only in the relationship record if weighted cursor search slows by less than 20 %; otherwise copy it into adjacency entries as an option.

## Options considered

* a) Weight only in the relationship record. Refuted by measurement.
* b) Copy every weight into adjacency entries. Rejected: 8 B per half-edge on stores that never run weighted search.
* c) Copy fixed-width weights of at most 8 B into adjacency entries, selected by a store-creation option.

## Decision

c). The copy is chosen at store creation by `paged.Options.WeightCopy` (`record.WeightCopy`): the zero value `WeightCopyDefault` copies a fixed-width weight of at most 8 B (for example `float64`) and does not copy otherwise (D543); `WeightCopyOn` requires the copy; `WeightCopyOff` never copies. The choice is recorded in the file header; reopening with another choice is refused. With the copy, inline entries are 24 B and dense entries 56 B, and a weight change rewrites the relationship record and both endpoints' entries in one transaction.

Measured slowdown without the copy (task 3386 FINDING 4229, DECISION 4233; median of 5 interleaved repetitions, in-RAM pages, single goroutine, Apple M4):

| Dataset | srcSorted relIDs, out | srcSorted, both directions |
|---|---|---|
| Portal BASE (12.5 M nodes, 48.9 M rels) | not informative (174-node reach) | 30.1 % (min 21.0 %) |
| RMAT scale 20 | 35.2 % (min 30.4 %) | 115.0 % |
| LDBC SF1 synthetic stand-in | 35.7 % (min 26.7 %) | 64.5 % |

Every informative configuration exceeded 20 %, including each set's minimum; the noise floor was at most ±12.5 %. On a disk-resident store the extra read can also miss the cache, so these figures are lower bounds.

## Consequences

* Inline entry 16 → 24 B: +37 B per node on Portal BASE, +87 on RMAT, +193 on the LDBC stand-in (task 3386 FINDING 4219).
* The sparse/dense threshold drops from 255 to 170 entries (ADR-012).
* Codec and wider fixed weights stay in the relationship record only.

## References

* `store/record/rel.go:217-250` (`WeightCopy`); `store/record/adjacency.go` (`EntryBytesFor`); `graph/lpg/paged/options.go:159-165`; `store/pagefile/fileheader.go:122-133`.
* `docs/storage-format-v1.md` §9.2.
* Task 3386 FINDINGs 4219, 4229, DECISION 4233; sprint 382 DECISION comments 515 (D18), 543.
