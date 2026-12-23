package paged_test

// keyrevive_3708_test.go — regression tests of task 3708: purge of a committed
// node delete must not release the node id while its user key names it again.
//
// CreateKeyedNode is two steps: UserKeyStore.Intern revives the key's
// ID_BY_KEY entry (same node id), then writeNode writes the node revival over
// the delete stamp. Purge of the delete may run between them: the user-key
// purge then skips (the key's head is the revival), and before the fix node
// purge, whose guard read only the node head (still the delete stamp), zeroed
// the slot and released the id, so the node write failed with
// record.ErrInvalidNode "revived node … carries no delete stamp". A reviver
// that rolled back after Intern restored the key's delete stamp over the
// released id the same way.

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// reviveKey is the user key of the revived node.
const reviveKey = 1

// TestKeyedReviveSurvivesPurgeBetweenInternAndNodeWrite runs the purge of a
// committed keyed-node delete between the two steps of a revival, then
// completes and commits the revival: the node keeps its id and key, its id is
// never released, and a reader after the commit sees it under its key.
func TestKeyedReviveSurvivesPurgeBetweenInternAndNodeWrite(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	pg, id, rev := reviveAcrossPurge(t)

	if err := paged.ReviveNodeForTest(ctx, rev, id); err != nil {
		t.Fatalf("node revival after the purge: %v", err)
	}
	if err := rev.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	checkKeyed(t, pg, id)
}

// TestKeyedReviveRolledBackAfterPurgeKeepsID runs the same purge between the
// key revival and a rollback of the reviver: the restored delete stamp of the
// key still names an allocated, delete-stamped node, so a later
// CreateKeyedNode revives it under the same id.
func TestKeyedReviveRolledBackAfterPurgeKeepsID(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	pg, id, rev := reviveAcrossPurge(t)

	if err := rev.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	again, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = again.Rollback(ctx) }() // no-op once committed
	got, created, err := again.CreateKeyedNode(ctx, reviveKey, []string{"L"}, nil)
	if err != nil || !created || got != id {
		t.Fatalf("CreateKeyedNode after the rolled-back revival: id %d created %v, %v; want id %d created", got, created, err, id)
	}
	if err := again.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	checkKeyed(t, pg, id)
}

// reviveAcrossPurge opens an in-memory graph closed at the test's end,
// creates and commits the node keyed reviveKey, deletes it in a committed
// transaction that purge cannot reach yet, interns the key in a new
// transaction (InternRevived), lets purge go on, waits
// until purge has purged the delete, and checks that the node id is still
// allocated. It returns the graph, the node id and the in-flight reviver,
// rolled back at the test's end unless it ended.
func reviveAcrossPurge(t *testing.T) (*paged.Graph[int, int64], uint64, *paged.Tx[int, int64]) {
	t.Helper()
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := pg.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	c := pg.Components()

	create, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, created, err := create.CreateKeyedNode(ctx, reviveKey, []string{"L"}, nil)
	if err != nil || !created {
		t.Fatalf("CreateKeyedNode: id %d created %v, %v", id, created, err)
	}
	if err := create.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// A reader older than the delete keeps purge from it until the key is revived.
	old := pg.BeginRead()
	held := true
	defer func() {
		if held {
			pg.EndRead(old)
		}
	}()
	del, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := del.DeleteNode(ctx, id); err != nil {
		t.Fatal(err)
	}
	delTS, err := del.CommitTS(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// The reviver's snapshot follows the delete's commit, so the delete is
	// below the purge horizon while the reviver runs.
	rev, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Registered after Close's cleanup, so it runs first; a no-op once the
	// reviver ended.
	t.Cleanup(func() { _ = rev.Rollback(context.Background()) })
	got, out, err := paged.InternKeyForTest(ctx, rev, reviveKey)
	if err != nil || out != record.InternRevived || got != id {
		t.Fatalf("intern of the deleted key: id %d outcome %d, %v; want id %d InternRevived", got, out, err, id)
	}

	// Purge of the delete runs now, between the key revival and the node
	// revival.
	pg.EndRead(old)
	held = false
	waitPurgedThrough(t, c, delTS)
	free, err := c.FreeIDs.IsFree(ctx, pagefile.IDNode, id)
	if err != nil {
		t.Fatal(err)
	}
	if free {
		t.Fatalf("purge released node id %d while its key's revival is in flight", id)
	}
	return pg, id, rev
}

// checkKeyed checks, in a fresh transaction, that reviveKey resolves to node
// id and that id carries a key.
func checkKeyed(t *testing.T, pg *paged.Graph[int, int64], id uint64) {
	t.Helper()
	ctx := t.Context()
	rd, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rd.Rollback(ctx) }() // read-only
	nid, ok, err := rd.NodeID(ctx, reviveKey)
	if err != nil || !ok || nid != id {
		t.Fatalf("NodeID(%d) after the revival = %d %v, %v; want %d", reviveKey, nid, ok, err, id)
	}
	if _, ok, err := rd.NodeKey(ctx, id); err != nil || !ok {
		t.Fatalf("NodeKey(%d) after the revival: present %v, %v", id, ok, err)
	}
}

// waitPurgedThrough nudges purge until it has purged every transaction
// committed at or below ts, failing the test on a purge error or after 10 s.
func waitPurgedThrough(t *testing.T, c *paged.Components, ts uint64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.Purger.PurgedThrough() < ts {
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("purge never reached commit ts %d: %+v", ts, c.Purger.Stats())
		}
		c.Purger.Notify()
		time.Sleep(time.Millisecond)
	}
}
