# Sprint 382 — phase 3 task map

Roadmap `gograph`, sprint 382. Source: `docs/research/sprint-382/phase2-gap-analysis.md` §15 (commit `ed85fd54`). Tasks live in rmp roadmap `gograph`; this map is a snapshot at planning close.

Dependency notes: ranges expanded; N108 'Phase 1' = N11 + N12–N89; N111 'all' = N1–N110; N110 '§14' = no task dependency; N92 split into N92 (parent) and N92b (subtask) with the same dependencies.

Wave 3 (2026-12-11): D20 retirement phase added; tasks 3497–3505 created; phase order spikes → implementation → tests → retirement → docs; the table below is in sprint order and its dependency column is the live rmp state (task ids). Final fixes: D30 applied (3449 defines `lpg.Config`; 3497 switches `lpg.New` and ports callers); 3494 renamed for D1–D30.

| Order | N | Task id | Title | Type | Phase | Dependencies (task ids) |
|---|---|---|---|---|---|---|
| 1 | N1 | 3384 | Measure platform page-cache primitives | SPIKE | spikes | — |
| 2 | N2 | 3385 | Design undo storage and purge | SPIKE | spikes | — |
| 3 | N3 | 3386 | Size records and dense threshold | SPIKE | spikes | — |
| 4 | N4 | 3387 | Choose data-file page size | SPIKE | spikes | 3384, 3386 |
| 5 | N5 | 3388 | Measure adjacency conflict granularity | SPIKE | spikes | — |
| 6 | N6 | 3389 | Profile operators and TCK ordering | SPIKE | spikes | — |
| 7 | N7 | 3390 | Review latching and goroutine design | SPIKE | spikes | 3385 |
| 8 | N8 | 3391 | Review adjacency encoding design | SPIKE | spikes | 3386 |
| 9 | N9 | 3392 | Review unsafe arena access design | SPIKE | spikes | — |
| 10 | N10 | 3393 | Verify Bolt codes for errors | SPIKE | spikes | — |
| 11 | N11 | 3394 | Freeze storage format v1 | SPIKE | spikes | 3384, 3385, 3386, 3387, 3388, 3389, 3390, 3391, 3392 |
| 12 | N12 | 3395 | Implement page-cache arena | TASK | implementation | 3394 |
| 13 | N13 | 3396 | Implement frame latch protocol | TASK | implementation | 3395 |
| 14 | N15 | 3398 | Implement page header codec | TASK | implementation | 3394 |
| 15 | N16 | 3399 | Add data-file filesystem seam | TASK | implementation | 3398 |
| 16 | N18 | 3401 | Implement dirty page table | TASK | implementation | 3396 |
| 17 | N22 | 3405 | Add race-visible frame build | TASK | implementation | 3395 |
| 18 | N23 | 3406 | Implement shared memory budget | TASK | implementation | 3395 |
| 19 | N14 | 3397 | Implement page table | TASK | implementation | 3395, 3406 |
| 20 | N17 | 3400 | Implement page I/O layer | TASK | implementation | 3396, 3397, 3399 |
| 21 | N25 | 3408 | Create data files and meta pages | TASK | implementation | 3398, 3400 |
| 22 | N27 | 3410 | Implement WAL payload v5 | REFACTOR | implementation | 3394 |
| 23 | N26 | 3409 | Implement page allocator | TASK | implementation | 3408, 3410 |
| 24 | N28 | 3411 | Enforce WAL-before-data on flush | TASK | implementation | 3400, 3410 |
| 25 | N19 | 3402 | Implement CLOCK eviction | TASK | implementation | 3400, 3401, 3411 |
| 26 | N20 | 3403 | Implement scan ring buffers | TASK | implementation | 3402 |
| 27 | N21 | 3404 | Implement sequential scan prefetch | TASK | implementation | 3403 |
| 28 | N24 | 3407 | Export page-cache metrics | TASK | implementation | 3402 |
| 29 | N29 | 3412 | Log full-page images | TASK | implementation | 3396, 3398, 3410 |
| 30 | N30 | 3413 | Implement commit-status table | REFACTOR | implementation | 3394, 3406 |
| 31 | N31 | 3414 | Implement undo pages | TASK | implementation | 3408, 3409, 3410 |
| 32 | N32 | 3415 | Implement paged B+tree | TASK | implementation | 3396, 3409, 3410 |
| 33 | N34 | 3417 | Persist token registries | TASK | implementation | 3406, 3410, 3415 |
| 34 | N35 | 3418 | Persist schema definitions | TASK | implementation | 3414, 3415 |
| 35 | N36 | 3419 | Implement property store | TASK | implementation | 3398, 3408, 3409 |
| 36 | N37 | 3420 | Implement node record | TASK | implementation | 3413, 3414, 3419 |
| 37 | N38 | 3421 | Implement sparse inline adjacency | TASK | implementation | 3420 |
| 38 | N39 | 3422 | Implement dense adjacency trees | TASK | implementation | 3415, 3421 |
| 39 | N47 | 3430 | Restore horizon and clock floor | TASK | implementation | 3413 |
| 40 | N45 | 3428 | Implement undo purge | TASK | implementation | 3403, 3414, 3430 |
| 41 | N33 | 3416 | Implement dense id allocators | TASK | implementation | 3409, 3428 |
| 42 | N40 | 3423 | Implement relationship records | TASK | implementation | 3416, 3419 |
| 43 | N42 | 3425 | Implement record visibility | TASK | implementation | 3413, 3414, 3420, 3421, 3422, 3423 |
| 44 | N43 | 3426 | Implement write claims and waits | TASK | implementation | 3425 |
| 45 | N41 | 3424 | Implement user-key store | TASK | implementation | 3415, 3416, 3425, 3426 |
| 46 | N44 | 3427 | Implement abort via undo | TASK | implementation | 3410, 3413, 3414, 3416, 3418, 3420, 3421, 3422, 3423, 3424 |
| 47 | N46 | 3429 | Rebase retention budget on undo | TASK | implementation | 3428 |
| 48 | N53 | 3436 | Guard space reclamation and reuse | TASK | implementation | 3409, 3415, 3416, 3419, 3428 |
| 49 | N54 | 3437 | Implement token index | TASK | implementation | 3415, 3425 |
| 50 | N55 | 3438 | Implement property indexes | TASK | implementation | 3415, 3425 |
| 51 | N56 | 3439 | Implement relationship indexes | TASK | implementation | 3437, 3438 |
| 52 | N57 | 3440 | Serve BSI by range scans | TASK | implementation | 3438 |
| 53 | N58 | 3441 | Re-host constraints on B+tree | TASK | implementation | 3418, 3426, 3438 |
| 54 | N59 | 3442 | Implement durable count store | TASK | implementation | 3410, 3415 |
| 55 | N48 | 3431 | Implement storage cursor API | TASK | implementation | 3420, 3421, 3422, 3423, 3424, 3425, 3437, 3438, 3442 |
| 56 | N49 | 3432 | Make the read API fallible | REFACTOR | implementation | 3431 |
| 57 | N50 | 3433 | Add context and typed errors | TASK | implementation | 3402, 3432 |
| 58 | N51 | 3434 | Rebuild lpg.Graph on storage API | REFACTOR | implementation | 3417, 3418, 3426, 3427, 3429, 3431, 3432, 3433 |
| 59 | N52 | 3435 | Hook schema validator on writes | TASK | implementation | 3434 |
| 60 | N60 | 3443 | Persist planner statistics | TASK | implementation | 3403, 3431, 3437 |
| 61 | N62 | 3445 | Re-host the commit path | REFACTOR | implementation | 3410, 3413, 3427, 3434 |
| 62 | N61 | 3444 | Re-host index maintenance and builds | REFACTOR | implementation | 3403, 3406, 3438, 3439, 3445 |
| 63 | N63 | 3446 | Implement fuzzy checkpoint | REFACTOR | implementation | 3401, 3410, 3411, 3412, 3430 |
| 64 | N64 | 3447 | Implement ARIES-lite recovery | REFACTOR | implementation | 3400, 3410, 3412, 3413, 3416, 3427, 3430 |
| 65 | N65 | 3448 | Rewrite store open and close | REFACTOR | implementation | 3404, 3428, 3445, 3446, 3447 |
| 66 | N66 | 3449 | Add paged-engine options | TASK | implementation | 3399, 3402, 3406, 3429, 3448 |
| 67 | N67 | 3450 | Port Cypher write surface | REFACTOR | implementation | 3427, 3434, 3441 |
| 68 | N68 | 3451 | Port Cypher node scans | REFACTOR | implementation | 3403, 3404, 3431, 3437, 3442 |
| 69 | N69 | 3452 | Port Cypher entity materialisation | REFACTOR | implementation | 3423, 3431 |
| 70 | N70 | 3453 | Implement cursor-based expand | REFACTOR | implementation | 3425, 3431 |
| 71 | N71 | 3454 | Port var-length and shortest path | REFACTOR | implementation | 3406, 3453 |
| 72 | N72 | 3455 | Port Cypher index seeks | REFACTOR | implementation | 3431, 3438, 3439 |
| 73 | N73 | 3456 | Port remaining Cypher storage access | REFACTOR | implementation | 3431, 3436, 3442, 3445 |
| 74 | N74 | 3457 | Bind breakers to shared budget | TASK | implementation | 3406 |
| 75 | N75 | 3458 | Port engine plumbing and planner | REFACTOR | implementation | 3418, 3436, 3442, 3443, 3444, 3448 |
| 76 | N77 | 3460 | Implement budgeted CSR projection | TASK | implementation | 3406, 3431 |
| 77 | N78 | 3461 | Add cursor adjacency source | TASK | implementation | 3406, 3431 |
| 78 | N79 | 3462 | Implement paged bulk builder | REFACTOR | implementation | 3403, 3406, 3420, 3421, 3422, 3423, 3424, 3437, 3438, 3439, 3440, 3441, 3442, 3443 |
| 79 | N76 | 3459 | Port graph io and query | REFACTOR | implementation | 3431, 3432, 3445, 3462 |
| 80 | N80 | 3463 | Stream snapshot component readers | TASK | implementation | — |
| 81 | N81 | 3464 | Decode WAL v3 and v4 | TASK | implementation | 3445 |
| 82 | N82 | 3465 | Build the store migration tool | TASK | implementation | 3462, 3463, 3464 |
| 83 | N84 | 3467 | Budget whole-graph algorithms | TASK | implementation | 3460 |
| 84 | N85 | 3468 | Stream csrfile export from store | TASK | implementation | 3431 |
| 85 | N88 | 3471 | Map new errors to Bolt | TASK | implementation | 3393, 3433, 3456 |
| 86 | N89 | 3472 | Export storage metrics | TASK | implementation | 3406, 3407, 3412, 3429, 3446 |
| 87 | N90 | 3473 | Test the page cache | TASK | tests | 3395, 3396, 3397, 3398, 3399, 3400, 3401, 3402, 3403, 3404, 3405, 3406, 3407 |
| 88 | new (wave 3) | 3504 | Re-target internal/shapegen | TASK | tests | 3432, 3434 |
| 89 | new (wave 3) | 3498 | Port the store/txn suite | TASK | tests | 3445 |
| 90 | new (wave 3) | 3502 | Re-target graph/index suites | TASK | tests | 3438, 3439, 3440, 3441, 3442, 3443, 3444, 3448 |
| 91 | new (wave 3) | 3499 | Test the fuzzy checkpointer | TASK | tests | 3446, 3449 |
| 92 | new (wave 3) | 3505 | Re-baseline bench directories outside bench/perf | TASK | tests | 3434, 3450 |
| 93 | N91 | 3474 | Test MVCC over records | TASK | tests | 3413, 3414, 3415, 3416, 3417, 3418, 3419, 3420, 3421, 3422, 3423, 3424, 3425, 3426, 3427, 3428, 3429, 3430, 3431, 3436, 3445, 3453 |
| 94 | N92 | 3475 | Back data files with SimDisk | TASK | tests | 3399, 3448 |
| 95 | new (wave 3) | 3503 | Test budgeted CSR projection | TASK | tests | 3434, 3460 |
| 96 | new (wave 3) | 3501 | Test the paged bulk builder | TASK | tests | 3448, 3462 |
| 97 | new (wave 3) | 3500 | Test streaming snapshot readers | TASK | tests | 3463 |
| 98 | N92b | 3476 | Re-target internal/sim families | TASK | tests | 3399, 3434, 3448, 3462, 3465 |
| 99 | N93 | 3477 | Test the paged B+tree | TASK | tests | 3415, 3422, 3437 |
| 100 | N94 | 3478 | Test record codecs and fuzz | TASK | tests | 3398, 3408, 3409, 3410, 3411, 3412, 3413, 3414, 3415, 3416, 3417, 3418, 3419, 3420, 3421, 3422, 3423, 3424 |
| 101 | N95 | 3479 | Test WAL v5 and FPI | TASK | tests | 3410, 3411, 3412 |
| 102 | N96 | 3480 | Rewrite crash-injection battery | TASK | tests | 3446, 3447, 3448, 3462, 3465 |
| 103 | N97 | 3481 | Test page-redo recovery | TASK | tests | 3413, 3430, 3442, 3445, 3446, 3447 |
| 104 | N98 | 3482 | Triage graph/lpg test suite | TASK | tests | 3431, 3432, 3433, 3434, 3435, 3436, 3449 |
| 105 | N99 | 3483 | Triage cypher suite and TCK | TASK | tests | 3437, 3438, 3439, 3440, 3441, 3442, 3443, 3444, 3450, 3451, 3452, 3453, 3454, 3455, 3456, 3457, 3458 |
| 106 | N100 | 3484 | Adapt benchmarks to paged engine | TASK | tests | 3434, 3450 |
| 107 | N101 | 3485 | Test cursor-versus-CSR parity | TASK | tests | 3461 |
| 108 | N102 | 3486 | Prove larger-than-RAM acceptance | TASK | tests | 75 tasks (`rmp task blockers 3486 -r gograph`) |
| 109 | N103 | 3487 | Test migration round trip | TASK | tests | 3462, 3463, 3464, 3465 |
| 110 | N104 | 3488 | Adapt examples to paged engine | TASK | tests | 3434, 3450 |
| 111 | N105 | 3489 | Test goroutine leaks and metrics | TASK | tests | 3402, 3404, 3407, 3428, 3446, 3448, 3472 |
| 112 | N106 | 3490 | Test Bolt error mapping | TASK | tests | 3433, 3471 |
| 113 | N107 | 3491 | Adapt graph io and query tests | TASK | tests | 3459 |
| 114 | N83 | 3466 | Retire snapshot runtime path | REFACTOR | retirement | 3448, 3465, 3476, 3480, 3483, 3484, 3488, 3505 |
| 115 | new (wave 3) | 3497 | Retire the old in-memory engine | REFACTOR | retirement | 3449, 3466, 3476, 3480, 3482, 3483, 3484, 3488, 3498, 3502, 3504, 3505 |
| 116 | N86 | 3469 | Retire adjlist as storage | REFACTOR | retirement | 3434, 3453, 3480, 3483, 3484, 3488, 3497 |
| 117 | N87 | 3470 | Remove internals from public API | REFACTOR | retirement | 3450, 3451, 3452, 3453, 3454, 3455, 3456, 3457, 3458, 3459, 3469, 3480, 3483, 3484, 3488, 3497, 3504, 3505 |
| 118 | N108 | 3492 | Finalise storage format v1 | CHORE | docs | 80 tasks (`rmp task blockers 3492 -r gograph`) |
| 119 | N109 | 3493 | Rewrite the isolation proof | CHORE | docs | 3425, 3426, 3427, 3428, 3429, 3430, 3497 |
| 120 | N110 | 3494 | Write ADR set for D1-D30 | CHORE | docs | 3386, 3388 |
| 121 | N111 | 3495 | Rewrite storage documentation set | CHORE | docs | 119 tasks (`rmp task blockers 3495 -r gograph`) |
| 122 | N112 | 3496 | Write migration and operations guide | CHORE | docs | 3449, 3465, 3466 |

Total tasks: 122; dependency edges: 700.
