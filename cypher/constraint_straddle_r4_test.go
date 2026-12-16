package cypher

// constraint_straddle_r4_test.go — the UNIQUE constraint DDL shared by the
// straddler audit tests of rmp #2936.
//
// The fourth audit's probes (R4-1 to R4-5, P5) were deleted (rmp #3532): each
// held a transaction open on the test goroutine while the same goroutine ran
// constraint DDL, which on the paged engine waits for every older transaction
// (paged.Graph.awaitSnapshotsFrom) and so deadlocked; the reservation
// generations and commit-time stamps they probed belong to the deleted
// straddler validation. The waiting contract is pinned by
// constraint_straddle_test.go.

const r4Unique = "CREATE CONSTRAINT us FOR (n:L) REQUIRE n.s IS UNIQUE"
