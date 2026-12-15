package cypher

// merge_index_probe.go — the property-index access path of the node MERGE match
// phase (rmp #2812).
//
// Without it, `MERGE (n:L {k: v})` enumerates every node carrying :L and
// re-checks each one, so with an index on (:L, k) the match phase still costs
// O(label population) per call. The probe answers the same question from the
// index: the ids the index files under v, each then re-checked against every
// label and every property exactly as the walk re-checks its candidates. The
// probe is a candidate FILTER, never the answer.
//
// # When the index is not the answer, and the probe declines
//
// A property index is written only when a transaction commits
// ([exec.IndexBuffer.CommitInState] → [index.Manager.ApplyBatchInState], run
// inside the publication; see index_commit_apply.go) and is read at the present. The MERGE transaction reads the graph at its own snapshot plus its own
// eager writes. The two agree only when two conditions hold, and the probe
// answers only when it has proved both; otherwise it declines and MERGE walks the
// label posting list, which reads the transaction's own view and is right by
// construction. Declining turns a missed node — which for MERGE is a DUPLICATE
// node — into a slower correct answer.
//
//  1. The transaction has not written the coordinate itself. Its own writes sit
//     in the change buffer until commit, so the index does not describe them:
//     the node an earlier row of `UNWIND $rows AS r MERGE (:L {k: r})` created
//     is not in it yet. This is the rmp #2814 predicate, taken over the SAME
//     keys a bound index's Apply uses to decide whether a change concerns it (a
//     property change on k, whatever the label; a label change on L, whatever
//     the property). It is evaluated at run time, per call, over the buffer as it
//     stands, because the rows of the statement itself write into it as they
//     flow — a plan-time decision cannot see them, which is why
//     [pendingIndexDelta.addPlanWrites] has to refuse every seek of a statement
//     that contains a MERGE. The scan is incremental, so a statement pays for
//     each buffered change once, not once per row.
//
//  2. No commit the transaction cannot see has reached the index. A concurrent
//     writer delivers its changes BEFORE it publishes its commit instant, so an
//     index can already describe a commit this snapshot does not include — a
//     node moved away from v would then be missing from the index yet still
//     match in this snapshot. [index.Manager.DescribesSnapshot], asked AFTER
//     the lookup with the transaction's start instant, is the proof that no
//     such commit is present; the derivation is on that method.
//
// # What the index can and cannot hold
//
// A Cypher CREATE INDEX builds a string-keyed index (hash, or the user btree) and,
// for a btree, the numeric companion keyed on float64 ([numericBTreeName]). A
// string value is probed in the first, an integer or float in the second; any
// other kind — boolean, list, temporal, NaN — is held by neither, so the probe
// declines. The float64 companion is what keeps cross-type numeric equality
// exact: if `a = b` holds under openCypher for integers and floats a and b, then
// float64(a) and float64(b) are the same key, so every equal node is a candidate;
// the lossy conversion above 2^53 can only ADD candidates, which the re-check
// removes. The argument is the one [exec.IndexNestedLoopJoin] states for the
// same companion.
//
// Only a BOUND index is used: an unbound index is not maintained by the change
// fan-out, so its contents prove nothing.
//
// # Concurrency
//
// A mergeIndexProbe belongs to one MERGE operator and is driven by the goroutine
// that owns the operator tree; it is NOT safe for concurrent use. The indexes it
// reads are safe for concurrent use.
