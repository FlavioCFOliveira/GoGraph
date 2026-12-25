package cypher

// merge_session_contract_test.go — what a MERGE may and may not observe of an
// earlier MERGE of the same key, with and without a [Session] (rmp #2977).
//
// Layer: short.
//
// The contract is docs/isolation-design.md, "Commit visibility and the session
// contract": every entry point gives snapshot isolation, and only a Session also
// guarantees that its next operation observes the commits it has made. The
// visible frontier is contiguous, so a commit whose instant lies above a commit
// still in flight is acknowledged before it is visible. Without a UNIQUE
// constraint, two MERGEs of one key whose snapshots both precede both commits
// each create a node, and that is permitted (docs/mvcc-scenario-catalogue.md
// §0.1, F10 and F11).
//
// The interleaving below is constructed, never waited for. The sessionless and
// Session halves held an in-flight commit through the in-memory engine's
// commit-decided seam, deleted with that engine (D642); the
// both-snapshots-precede-both-commits half remains.

import (
	"context"
	"testing"
)

// mergeContractCount returns how many :L nodes carry s = v, by scan.
func mergeContractCount(t *testing.T, eng *Engine, v string) int64 {
	t.Helper()
	return commitStateCount(t, eng, `MATCH (n:L) WHERE n.s + '' = '`+v+`' RETURN count(n) AS c`)
}

func TestMergeVisibility_SessionContract(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng := buildRaceEngine(t)

	// (1) Both snapshots precede both commits: two explicit transactions, each
	// opened before either MERGE runs. Neither can see the other's node, there is
	// no constraint, and the two nodes are distinct, so both commit and the key
	// has two nodes. Any other count is a lost write or a snapshot that saw an
	// uncommitted node.
	t1, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tx := range []*ExplicitTx{t1, t2} {
		res, err := tx.ExecAny(`MERGE (:L {s: 'concurrent'})`, nil)
		if err != nil {
			t.Fatal(err)
		}
		for res.Next() {
		}
		_ = res.Close()
	}
	for i, tx := range []*ExplicitTx{t1, t2} {
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit %d: %v", i+1, err)
		}
	}
	if c := mergeContractCount(t, eng, "concurrent"); c != 2 {
		t.Fatalf("two MERGEs whose snapshots precede both commits left %d nodes, want 2", c)
	}
}
