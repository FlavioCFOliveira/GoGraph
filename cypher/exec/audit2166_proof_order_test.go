package exec

// audit2166_proof_order_test.go — storage-engine audit of rmp #2166.
//
// SnapshotProof's contract (index_snapshot.go, graph/index.Manager
// DescribesSnapshot) is that the proof is asked AFTER the index read it
// vouches for: a delivery that starts between the proof and the read is
// otherwise invisible to the proof. The relationship index access paths ask it
// BEFORE Fetch (rel_index_scan.go init). This test models a commit-time
// delivery that begins after the proof is asked and before Fetch returns: the
// index answer then names a relationship the reader's snapshot cannot see, and
// the operator must run its fallback instead.

import (
	"context"
	"sync/atomic"
	"testing"
)

// auditProof reports true until a delivery has started.
type auditProof struct{ delivering atomic.Bool }

func (p *auditProof) DescribesSnapshot(uint64) bool { return !p.delivering.Load() }

// auditFallback emits nothing: the reader's snapshot holds no matching row.
type auditFallback struct{ inited bool }

func (f *auditFallback) Init(context.Context) error { f.inited = true; return nil }
func (f *auditFallback) Next(*Row) (bool, error)    { return false, nil }
func (f *auditFallback) Close() error               { return nil }

func TestAudit2166_RelIndexScanAsksProofAfterFetch(t *testing.T) {
	proof := &auditProof{}
	fb := &auditFallback{}
	op := NewDirectedRelationshipIndexSeek(&RelIndexScanConfig{
		Fallback: fb,
		Proof:    proof,
		StartTS:  1,
		Fetch: func() []RelIndexHit {
			// A concurrent commit's delivery reconciles the index while the
			// reader reads it; the entry it adds is not in the reader's snapshot.
			proof.delivering.Store(true)
			return []RelIndexHit{{Handle: 99, Start: 1, End: 2}}
		},
	})
	if err := op.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var row Row
	ok, err := op.Next(&row)
	if err != nil {
		t.Fatal(err)
	}
	_ = op.Close()
	if ok {
		t.Fatalf("the operator emitted %v from an index read the proof never vouched for "+
			"(proof asked before Fetch; fallback ran: %v)", row, fb.inited)
	}
}
