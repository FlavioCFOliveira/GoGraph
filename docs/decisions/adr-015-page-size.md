# ADR-015: Data-file page size of 16 KiB

## Status

Accepted (D15b, 2026-12-11; measured by task 3387). Implemented.

## Context

The page size fixes record counts per page, B+tree fan-out, write cost and full-page-image volume. CLAUDE.md requires measurement before deciding. Catalogue need N4.

## Options considered

* a) Fix 8 KiB without measurement. Rejected: contrary to "measure to decide".
* b) Measure 4, 8 and 16 KiB on GoGraph workloads before the format freeze; default 8 KiB unless measured worse.

## Decision

b), with the measured outcome **`PageSize = 16384` (16 KiB)**, one compile-time constant validated against each file header (task 3387 DECISION 4267). 8 KiB was measured worse than 16 KiB, so the 8 KiB default did not stand; 4 KiB was rejected by judgement over measured costs.

Measured on an external USB SSD, macOS, Apple M4 (D34):

* 8 vs 16 KiB: cold point read, 1-hop expand and B+tree seek equal within noise; cold 2-hop and 3-hop 22 % and 21 % faster at 16 KiB; cold node scans 1.27× faster; `F_NOCACHE` page write p50/p99 386 µs / 2.6 ms at 8 KiB vs 203 / 247 µs at 16 KiB; checkpoint flush of the same dirty set 26 % of the 8 KiB time.
* 16 KiB writes ×1.71–1.83 the 8 KiB WAL volume at 10 k updates per checkpoint (×1.10–1.18 at 1 M), the only measured advantage of 8 KiB.
* 4 KiB: point, 1-hop and seek about 2× faster (166 vs 354 µs); 2-hop and 3-hop 63 % slower; scans at 40–47 % of 16 KiB throughput; page writes as slow as 8 KiB; T = 255 does not fit.
* A 16 KiB frame is exactly one Darwin arm64 VM page and is released individually.

## Consequences

* Node slots per page 127, relationship slots 255, dense leaf capacity 340 entries (291 with the weight copy).
* Longer checkpoint intervals are preferred because of the FPI volume (ADR-013).

## Open points

The measurements were taken on one external device on macOS only (D33). Linux with a 4 KiB VM page, an internal NVMe device and WAL append time for the measured FPI volumes are revisit conditions (task 3387 DECISION 4267).

## References

* `store/pagefile/format.go:9`; `docs/storage-format-v1.md` §2.1, §2.2.
* Task 3387 FINDINGs 4263–4266, DECISION 4267; task 3394 DECISION 4275; sprint 382 DECISION comments 512 (D15), 533 (D33), 534 (D34).
