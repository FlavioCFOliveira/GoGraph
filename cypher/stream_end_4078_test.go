package cypher

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStreamEndsWithItsSnapshot_4078: the snapshot of a streamed Result is revoked after its first
// row, in the middle, and after the last row but before Next has reported the end, and what it
// read is deleted and purged. The iteration ends with ErrSnapshotTooOld, and never as if the rows
// had all been there. After the last row too: a revoked snapshot cannot tell that no row is left.
func TestStreamEndsWithItsSnapshot_4078(t *testing.T) {
	testfw.Begin(t).Parallel()
	const rows = 300
	for _, q := range []string{
		"MATCH (n:N) RETURN n.i",
		"MATCH (n:N) RETURN n",
		"MATCH (n:N) WHERE n.c > 0 RETURN n.i",
		"MATCH (n:N)-[r:R]->() RETURN r.k",
		"MATCH (:N)-[r]->(m) RETURN r, m",
		"MATCH (n:N) RETURN n.i ORDER BY n.i",
		"UNWIND range(1, 300) AS i MATCH (n:N {i: i}) RETURN n.i",
		"MATCH (n:N) RETURN n.i UNION ALL MATCH (n:M) RETURN n.i",
		"MATCH (n:N) OPTIONAL MATCH (n)-[r]->() RETURN n.i, r.k",
		"MATCH (n:N) RETURN n.i, count(*)",
	} {
		for _, first := range []int{1, rows / 2, rows} {
			direct := first > 1 // the entities are read when the row is read
			part := NewScope(t) // 30 open graphs hold some 200 MiB
			e := NewEngine(lpgtest.StringFloat64(part))
			run := func(q string) { t.Helper(); rows4072(t, q)(e.RunInTx(context.Background(), q, nil)) }
			run("UNWIND range(1, 300) AS i CREATE (:N {i: i, c: i})-[:R {k: i}]->(:M {i: -i})")
			run("CREATE (:Z {c: 0})")
			r, err := e.RunStreamed(t.Context(), q, nil)
			if err != nil {
				t.Fatal(err)
			}
			if direct {
				r.ReadEntitiesDirectly()
			}
			for i := range first {
				if !r.Next() || r.CheckRow() != nil {
					t.Fatalf("%s: no row %d: %v", q, i, r.Err())
				}
			}
			run("MATCH (n) WHERE n:N OR n:M DETACH DELETE n")
			portCSetRetention(e.g, 1)
			for i := 0; portCRevoked(e.g) == 0; i++ {
				if i == 200_000 {
					t.Fatal("the snapshot is not revoked")
				}
				run("MATCH (n:Z) SET n.c = n.c + 1")
			}
			portCSetRetention(e.g, 0)
			for range 100 { // purge frees what the snapshot held
				run("MATCH (n:Z) SET n.c = n.c + 1")
			}
			n := first
			for r.Next() {
				if r.CheckRow() != nil {
					break
				}
				n++
			}
			if !errors.Is(r.Err(), mvcc.ErrSnapshotTooOld) {
				t.Errorf("THE END without the right error: %s: %d rows before the revocation, %d in all of 300, error %v", q, first, n, r.Err())
			}
			if r.Next() || !errors.Is(r.Close(), nil) || !errors.Is(r.Err(), mvcc.ErrSnapshotTooOld) {
				t.Errorf("%s: after the end: %v", q, r.Err())
			}
			part.End()
		}
	}
	// A result that is read to its end before the revocation is complete, and stays so.
	e := NewEngine(lpgtest.StringFloat64(t))
	rows4072(t, "seed")(e.RunInTx(t.Context(), "UNWIND range(1, 300) AS i CREATE (:N {i: i})", nil))
	r, err := e.RunStreamed(t.Context(), "MATCH (n:N) RETURN n.i", nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for r.Next() {
		n++
	}
	portCSetRetention(e.g, 1)
	for range 2_000 { // the end was reported, so the budget no longer concerns this reader
		rows4072(t, "write")(e.RunInTx(t.Context(), "MERGE (z:Z) SET z.c = 1", nil))
	}
	if n != rows || r.Err() != nil || r.Next() || r.Err() != nil || r.Close() != nil {
		t.Errorf("%d rows of an undisturbed stream, error %v", n, r.Err())
	}
}
