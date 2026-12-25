package cypher_test

// durable_then_visible_test.go — regression tests for task #1281: the Cypher
// autocommit write path ([Engine.RunInTx]) must fsync the WAL BEFORE its
// mutations become visible to concurrent readers — durable-then-visible. (This
// named lpg.Graph.View readers; rmp #2344 removed that method, and a reader now
// reads at an MVCC snapshot.)
//
// Before the fix the WAL fsync (the deleted txn.Tx.CommitWALOnly) ran later, in
// [cypher.Result.Close], AFTER the visibility barrier (visMu) was released. A
// concurrent reader could observe (and act on) a CREATE'd row, yet a crash
// before Close lost it though it had been observed — a Durability violation and
// a breach of the all-or-nothing intent. The fix moves the fsync inside the
// barrier (commitUnderBarrier): the transaction becomes durable and visible as
// one atomic step.
//
// These tests drive the PUBLIC Cypher engine over a durable paged store.
// DurableThenVisible_ConcurrentReader: under -race, concurrent readers
// hammering the graph during a stream of CREATEs never observe a torn or
// partially-applied write, and every committed write is durable afterwards
// (the store is reopened and recovery must return every node).
//
// The old engine's in-process crash models (reading the WAL without closing
// its writer; closing the writer to fail the next fsync) were deleted with
// that engine (rmp #3532): the paged store holds its directory exclusively,
// and durability under kill -9 and fsync failure is proven by the crash
// battery (internal/crashinject) and the paged store's own failure tests.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// recoveredPersonNames reopens s and returns the set of :Person node "name"
// properties found in the recovered graph. It is the durability oracle the
// #1281 AC turns on: a write that became visible must be found here.
func recoveredPersonNames(t *testing.T, s *portIStore) map[string]bool {
	t.Helper()
	s.Reopen()
	rg := s.Graph()
	names := make(map[string]bool)
	portIWalk(t, rg, func(_ graph.NodeID, key string) bool {
		if !rg.HasNodeLabel(key, "Person") {
			return true
		}
		if v, ok := rg.GetNodeProperty(key, "name"); ok {
			if s, sok := v.String(); sok {
				names[s] = true
			}
		}
		return true
	})
	return names
}

// TestRunInTx_DurableThenVisible_ConcurrentReader is the -race assertion the AC
// asks for: a concurrent reader must never observe a write before it is durable.
//
// Post-fix the durability fsync runs inside the write bracket, before the
// transaction's commit record is published when the bracket unwinds; every
// write of the transaction resolves through that one record, so a snapshot
// reader observes either none of a transaction's writes or all of them — and
// any write it observes is already durable. The test runs many concurrent MATCH readers against the live engine
// while a writer streams CREATEs; under -race it proves the in-barrier fsync
// does not introduce a torn read, and afterwards it proves every committed write
// is durable by reopening the store. A reader that observes a node must observe a
// CONSISTENT node (correct label + name), never a half-built one.
func TestRunInTx_DurableThenVisible_ConcurrentReader(t *testing.T) {
	t.Parallel()
	eng, _, st := walEngineWithGraph(t)
	ctx := context.Background()

	const nWrites = 60
	const nReaders = 8

	var (
		wg       sync.WaitGroup
		writeErr atomic.Pointer[error]
		readErr  atomic.Pointer[error]
		written  atomic.Int64 // highest index whose CREATE has fully returned
	)

	// Writer: stream CREATEs, each fully drained and closed (autocommit).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < nWrites; i++ {
			q := fmt.Sprintf(`CREATE (n:Person {name: "p%d", idx: %d})`, i, i)
			if err := runWrite(t, eng, q); err != nil {
				e := fmt.Errorf("CREATE %d: %w", i, err)
				writeErr.CompareAndSwap(nil, &e)
				return
			}
			written.Store(int64(i + 1))
		}
	}()

	// Readers: repeatedly count Person nodes and spot-check that any observed
	// node is fully consistent. The whole loop runs under -race against the
	// writer's in-barrier mutations.
	for r := 0; r < nReaders; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for done := false; !done; {
				if written.Load() >= nWrites {
					done = true // one final pass after the writer finishes
				}
				res, err := eng.Run(ctx, `MATCH (n:Person) RETURN n.name AS name, n.idx AS idx`, nil)
				if err != nil {
					e := fmt.Errorf("reader Run: %w", err)
					readErr.CompareAndSwap(nil, &e)
					return
				}
				for res.Next() {
					rec := res.Record()
					// A consistent node has name "p<idx>" AND idx == <idx>. A torn
					// read — the :Person label visible but a property still missing
					// or mismatched — would surface as a null/absent value or a
					// name/idx that do not agree. Post-fix the write is durable and
					// visible as one atomic step, so neither can occur.
					name, nameOK := rec["name"].(expr.StringValue)
					idx, idxOK := rec["idx"].(expr.IntegerValue)
					if !nameOK || !idxOK {
						e := fmt.Errorf("reader observed a partial Person: name=%T idx=%T", rec["name"], rec["idx"])
						readErr.CompareAndSwap(nil, &e)
						continue
					}
					if string(name) != fmt.Sprintf("p%d", int64(idx)) {
						e := fmt.Errorf("reader observed an inconsistent Person: name=%q idx=%d", string(name), int64(idx))
						readErr.CompareAndSwap(nil, &e)
					}
				}
				if derr := res.Err(); derr != nil {
					e := fmt.Errorf("reader drain: %w", derr)
					readErr.CompareAndSwap(nil, &e)
				}
				_ = res.Close()
			}
		}()
	}

	wg.Wait()
	if ep := writeErr.Load(); ep != nil {
		t.Fatalf("writer failed: %v", *ep)
	}
	if ep := readErr.Load(); ep != nil {
		t.Fatalf("reader observed inconsistency: %v", *ep)
	}

	// Every committed write must be durable: reopen the store and confirm all
	// nWrites Person nodes are present (durable-then-visible end-to-end).
	names := recoveredPersonNames(t, st)
	for i := 0; i < nWrites; i++ {
		want := fmt.Sprintf("p%d", i)
		if !names[want] {
			t.Errorf("recovered graph missing durable node %q", want)
		}
	}
}
