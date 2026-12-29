package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// relCountOp is the plan operator that answers a count of relationships from
// the count store (rmp #3582).
const relCountOp = "PagedRelCount"

// exec3582 runs one statement: of an engine or of an explicit transaction.
type exec3582 func(q string) (*cypher.Result, error)

func engine3582(ctx context.Context, eng *cypher.Engine) exec3582 {
	return func(q string) (*cypher.Result, error) { return eng.Run(ctx, q, nil) }
}

func tx3582(tx *cypher.ExplicitTx) exec3582 {
	return func(q string) (*cypher.Result, error) { return tx.Exec(q, nil) }
}

// ints3582 runs q and returns the integers of its first column.
func ints3582(run exec3582, q string) (out []int64, err error) {
	res, err := run(q)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	defer func() { err = errors.Join(err, res.Close()) }()
	for res.Next() {
		v, ok := res.ValueAt(0).(expr.IntegerValue)
		if !ok {
			return nil, fmt.Errorf("%s: %T, want an integer", q, res.ValueAt(0))
		}
		out = append(out, int64(v))
	}
	return out, res.Err()
}

// agree3582 checks that the count of pattern, whose relationship is r, equals
// the number of rows the pattern has: the rows come from the expansion, the
// count from the plan under test.
func agree3582(run exec3582, pattern string) error {
	rows, err := ints3582(run, "MATCH "+pattern+" RETURN id(r) AS i")
	if err != nil {
		return err
	}
	got, err := ints3582(run, "MATCH "+pattern+" RETURN count(r) AS c")
	if err != nil {
		return err
	}
	if len(got) != 1 || got[0] != int64(len(rows)) {
		return fmt.Errorf("count of %s = %v, want %d", pattern, got, len(rows))
	}
	return nil
}

func mustAgree3582(t *testing.T, run exec3582, when string) {
	t.Helper()
	for _, p := range []string{
		"()-[r:T]->()", "()<-[r:T]-()", "()-[r:U]->()", "()-[r:T|U]->()", "()<-[r:U|T|U|Nope]-()", "()-[r:Nope]->()",
		"()-[r:T]-()", "(:A)-[r:T]->()", "()-[r:T]->(:B)",
	} {
		if err := agree3582(run, p); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
	}
}

// do3582 runs the writing statement q in its own transaction.
func do3582(t *testing.T, eng *cypher.Engine, q string) {
	t.Helper()
	res, err := eng.RunInTx(t.Context(), q, nil)
	if err == nil {
		err = res.Close()
	}
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// The plan reads the count store exactly for the patterns that have one row per
// relationship of the named types, and every count, rewritten or not, is the
// expected one (rmp #3582).
func TestRelCount_Shapes_3582(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	// T: a->b, a->b (parallel), b->a, a->a (loop), c->c (loop). U: a->c. W: b->c.
	do3582(t, eng, "CREATE (a:A {k: 1}), (b:B {k: 2}), (c {k: 3}), (a)-[:T {w: 1}]->(b), (a)-[:T]->(b), (b)-[:T]->(a), "+
		"(a)-[:T]->(a), (c)-[:T]->(c), (a)-[:U]->(c), (b)-[:W]->(c)")
	for _, tc := range []struct {
		q    string
		fast bool
		want int64
	}{
		{"MATCH ()-[r:T]->() RETURN count(r) AS c", true, 5},
		{"MATCH ()-[:T]->() RETURN count(*) AS c", true, 5},
		{"MATCH (a)-[r:T]->(b) RETURN count(a) AS c", true, 5},
		{"MATCH (a)-[r:T]->(b) RETURN count(b) AS c", true, 5},
		{"MATCH ()<-[r:T]-() RETURN count(r) AS c", true, 5},
		{"MATCH ()-[r:T|U]->() RETURN count(r) AS c", true, 6},
		{"MATCH ()-[r:T|U|T]->() RETURN count(r) AS c", true, 6},
		{"MATCH ()-[r:Nope]->() RETURN count(r) AS c", true, 0},
		{"MATCH ()-[r:Nope|U]->() RETURN count(r) AS c", true, 1},
		{"MATCH ()-[r:T]->() WITH count(r) AS n RETURN n + 1 AS c", true, 6},
		{"MATCH ()-[r:T]->() RETURN count(r) AS r", true, 5},
		// Undirected: two rows for a relationship, one for a loop.
		{"MATCH ()-[r:T]-() RETURN count(r) AS c", false, 8},
		// Something constrains an end or the relationship.
		{"MATCH (:A)-[r:T]->() RETURN count(r) AS c", false, 3},
		{"MATCH ()-[r:T]->(:B) RETURN count(r) AS c", false, 2},
		{"MATCH (:A)-[r:T]->(:B) RETURN count(r) AS c", false, 2},
		{"MATCH (a)-[r:T]->(a) RETURN count(r) AS c", false, 2},
		{"MATCH ({k: 1})-[r:T]->() RETURN count(r) AS c", false, 3},
		{"MATCH ()-[r:T {w: 1}]->() RETURN count(r) AS c", false, 1},
		{"MATCH ()-[r:T]->() WHERE r.w = 1 RETURN count(r) AS c", false, 1},
		{"MATCH (a)-[r:T]->(b) WHERE a <> b RETURN count(r) AS c", false, 3},
		{"MATCH (a:A) MATCH (a)-[r:T]->() RETURN count(r) AS c", false, 3},
		{"MATCH (a:A) CALL { WITH a MATCH (a)-[r:T]->() RETURN count(r) AS c } RETURN c", false, 3},
		// Another clause comes first.
		{"MATCH (n:A) CALL { MATCH ()-[r:T]->() RETURN count(r) AS c } RETURN c", false, 5},
		// The relationship variable is bound elsewhere.
		{"MATCH ()-[r:T {w: 1}]->() WITH r MATCH ()-[r:T]->() RETURN count(r) AS c", false, 1},
		{"MATCH ()-[r:U]->() WITH r MATCH ()-[r:T]->() RETURN count(r) AS c", false, 0},
		{"MATCH ()-[r:U]->() CALL { WITH r MATCH ()-[r:T]->() RETURN count(r) AS c } RETURN c", false, 0},
		// More than one hop, or a path.
		{"MATCH ()-[r:T]->()-[s:U]->() RETURN count(r) AS c", false, 2},
		{"MATCH ()-[r:T]->(), ()-[s:U]->() RETURN count(r) AS c", false, 5},
		{"MATCH ()-[r:T*1..1]->() RETURN count(r) AS c", false, 5},
		{"MATCH p = ()-[r:T]->() RETURN count(p) AS c", false, 5},
		// Another aggregate, or another argument.
		{"MATCH ()-[r:T]->() RETURN count(r.w) AS c", false, 1},
		{"MATCH (a)-[r:T]->() RETURN count(DISTINCT a) AS c", false, 3},
		{"MATCH ()-[r:T]->() RETURN sum(r.w) AS c", false, 1},
		{"MATCH ()-[r:T]->() RETURN count(r) AS c, count(r.w) AS d", false, 5},
		{"MATCH ()-[r:W]->() RETURN count(r) AS c, type(r) AS t", false, 1},
		{"OPTIONAL MATCH ()-[r:Nope]->() RETURN count(r) AS c", false, 0},
		// The pattern without a type is left as it was.
		{"MATCH ()-[r]->() RETURN count(r) AS c", false, 7},
	} {
		plan, err := eng.Explain(tc.q, nil)
		if err != nil {
			t.Errorf("explain %s: %v", tc.q, err)
			continue
		}
		if got := strings.Contains(plan, relCountOp); got != tc.fast {
			t.Errorf("%s: reads the count store %v, want %v:\n%s", tc.q, got, tc.fast, plan)
		}
		got, err := ints3582(engine3582(t.Context(), eng), tc.q)
		if err != nil || len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s = %v, %v; want %d", tc.q, got, err, tc.want)
		}
	}

	// PROFILE charges one read per type that exists, not one per node or
	// relationship.
	plan, err := eng.Profile(t.Context(), "MATCH ()-[r:T|U|Nope]->() RETURN count(r) AS c", nil)
	if err != nil {
		t.Fatal(err)
	}
	if rows, hits, known, found := profiledCells(plan, relCountOp); !found || !known || rows != 1 || hits != 2 {
		t.Errorf("PROFILE: found %v, rows %d, db hits %d (known %v); want 1 row and 2 hits:\n%s", found, rows, hits, known, plan)
	}
}

// write3582 is one random statement on the nodes labelled side; keys never
// repeat, so statements of two sides do not touch the same record.
func write3582(r *rand.Rand, side string) string {
	typ := testfw.Pick(r, []string{"T", "T", "U", "W"})
	k := r.IntN(12)
	switch r.IntN(8) {
	case 0:
		return fmt.Sprintf("CREATE (:%s:%s {k: %d})", side, testfw.Pick(r, []string{"A", "B"}), k)
	case 1:
		return fmt.Sprintf("MATCH (a:%s {k: %d}) CREATE (a)-[:%s]->(a)", side, k, typ)
	case 2:
		return fmt.Sprintf("MATCH (:%s {k: %d})-[x:%s]->() DELETE x", side, k, typ)
	case 3:
		return fmt.Sprintf("MATCH (a:%s {k: %d}) DETACH DELETE a", side, k)
	case 4:
		return fmt.Sprintf("MATCH (a:%s {k: %d}) SET a:A REMOVE a:B", side, k)
	default:
		return fmt.Sprintf("MATCH (a:%s {k: %d}), (b:%s {k: %d}) CREATE (a)-[:%s]->(b)", side, k, side, r.IntN(12), typ)
	}
}

// The count equals the rows of the expansion on random data at every kind of
// snapshot: the newest, one older than later commits, that of a transaction
// with uncommitted writes, and beside a transaction that has not ended or was
// rolled back (rmp #3582).
func TestRelCount_MatchesExpansion_3582(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	ctx := t.Context()
	eng := newEngine3040(t)
	for _, side := range []string{"M", "O"} {
		do3582(t, eng, "UNWIND range(0, 11) AS i CREATE (:"+side+" {k: i})")
		for range 30 {
			do3582(t, eng, write3582(r, side))
		}
	}
	mustAgree3582(t, engine3582(ctx, eng), "newest snapshot")

	exec := func(tx *cypher.ExplicitTx, q string) {
		t.Helper()
		if _, err := ints3582(tx3582(tx), q+" RETURN 1"); err != nil {
			t.Fatal(err)
		}
	}
	for range testfw.AtLeast(r, 4) {
		old, err := eng.BeginReadTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		other, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for range 6 {
			exec(other, write3582(r, "O"))
			exec(tx, write3582(r, "M"))
			mustAgree3582(t, tx3582(tx), "own uncommitted writes")
		}
		mustAgree3582(t, engine3582(ctx, eng), "beside two open transactions")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		mustAgree3582(t, tx3582(other), "a transaction older than a commit")
		if err := other.Rollback(); err != nil {
			t.Fatal(err)
		}
		mustAgree3582(t, engine3582(ctx, eng), "after a commit and a rollback")
		mustAgree3582(t, tx3582(old), "old snapshot")
		if err := old.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

// A statement counts its own writes made so far, once per row (rmp #3582).
func TestRelCount_SeesOwnStatement_3582(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	do3582(t, eng, "CREATE ()-[:T]->(), ()-[:T]->(), ()-[:U]->()")
	for _, tc := range []struct{ q, want string }{
		{"CREATE ()-[:T]->() WITH 1 AS x MATCH ()-[r:T]->() RETURN count(r) AS c", "[3]"},
		{"MATCH ()-[x:T]->() DELETE x WITH count(*) AS n MATCH ()-[r:T|U]->() RETURN count(r) AS c", "[1]"},
		{"UNWIND [1, 2, 3] AS i CREATE ()-[:T]->() WITH i CALL { MATCH ()-[r:T]->() RETURN count(r) AS c } RETURN c", ""},
		{"CREATE ()-[:T]->() RETURN 0 AS c UNION ALL MATCH ()-[r:T]->() RETURN count(r) AS c", "[0 3]"},
		{"MATCH ()-[r:T]->() WITH count(r) AS n CREATE ()-[:T]->() RETURN n AS c", "[2]"},
		{"UNWIND [1, 2, 3] AS i CALL { MATCH ()-[r:T]->() RETURN count(r) AS c } CREATE ()-[:T]->() RETURN c", ""},
	} {
		// The same statement counting the rows one by one is the reference: a
		// WHERE keeps it on the expansion.
		ref := strings.NewReplacer("() RETURN count(r)", "() WHERE id(r) >= 0 RETURN count(r)",
			"() WITH count(r)", "() WHERE id(r) >= 0 WITH count(r)").Replace(tc.q)
		var got [2][]int64
		for i, q := range []string{tc.q, ref} {
			tx, err := eng.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if got[i], err = ints3582(tx3582(tx), q); err != nil {
				t.Fatal(err)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
		}
		if g, w := fmt.Sprint(got[0]), fmt.Sprint(got[1]); g != w || (tc.want != "" && g != tc.want) {
			t.Errorf("%s = %s, want %s %s", tc.q, g, w, tc.want)
		}
	}
}

// Readers count at their snapshots while writers create, delete and roll back
// (rmp #3582).
func TestRelCount_ConcurrentWriters_3582(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	ctx := t.Context()
	eng := newEngine3040(t)
	const workers = 3
	for w := range workers {
		do3582(t, eng, fmt.Sprintf("UNWIND range(0, 11) AS i CREATE (:M%d {k: i})", w))
	}
	var writers, readers sync.WaitGroup
	done := make(chan struct{})
	for w := range workers {
		r := env.Fork()
		writers.Go(func() {
			for i := range 40 {
				tx, err := eng.BeginTx(ctx)
				if err != nil {
					t.Errorf("begin: %v", err)
					return
				}
				for range 1 + r.IntN(3) {
					if _, err = ints3582(tx3582(tx), write3582(r, fmt.Sprintf("M%d", w))+" RETURN 1"); err != nil {
						break
					}
				}
				if err == nil && i%4 != 0 {
					err = tx.Commit()
				} else {
					err = errors.Join(err, tx.Rollback())
				}
				if err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
					t.Errorf("writer %d: %v", w, err)
					return
				}
			}
		})
	}
	for range 2 {
		readers.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-done:
					if n > 0 {
						return
					}
				default:
				}
				tx, err := eng.BeginReadTx(ctx)
				if err != nil {
					t.Errorf("begin read: %v", err)
					return
				}
				err = errors.Join(agree3582(tx3582(tx), "()-[r:T]->()"), agree3582(tx3582(tx), "()<-[r:T|U]-()"), tx.Rollback())
				if err != nil {
					t.Errorf("reader: %v", err)
					return
				}
			}
		})
	}
	writers.Wait()
	close(done)
	readers.Wait()
	mustAgree3582(t, engine3582(ctx, eng), "after the writers")
}

// The counts hold after a crash and recovery (rmp #3582).
func TestRelCount_AfterCrash_3582(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	s := storetest.Open[string, float64](t, env)
	var dead atomic.Bool
	s.Faults().FailOn(func(op faultfs.Op) error {
		if op.Kind != faultfs.KindClose && dead.Load() {
			return errors.New("the process is dead")
		}
		return nil
	})
	eng := cypher.NewEngine(s.Opened().Graph())
	do3582(t, eng, "UNWIND range(0, 11) AS i CREATE (:M {k: i})")
	for range testfw.AtLeast(r, 25) {
		do3582(t, eng, write3582(r, "M"))
	}
	want, err := ints3582(engine3582(t.Context(), eng), "MATCH ()-[r:T|U]->() RETURN count(r) AS c")
	if err != nil {
		t.Fatal(err)
	}
	loser, err := eng.BeginTx(t.Context()) // in flight at the crash
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ints3582(tx3582(loser), "CREATE ()-[:T]->() RETURN 1"); err != nil {
		t.Fatal(err)
	}
	do3582(t, eng, "CREATE (:Flush)") // its commit makes the loser's records durable
	dead.Store(true)
	_ = loser.Rollback() // reaches no disk, only ends the handle
	s.Crash(storetest.CrashProcess)
	_ = eng.Close() // the store is gone
	dead.Store(false)
	if err := s.Reopen(t.Context()); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	eng = cypher.NewEngine(s.Opened().Graph())
	mustAgree3582(t, engine3582(t.Context(), eng), "after recovery")
	got, err := ints3582(engine3582(t.Context(), eng), "MATCH ()-[r:T|U]->() RETURN count(r) AS c")
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("count after recovery = %v, %v; want %v", got, err, want)
	}
	if losers := s.Opened().PagedRecovery().Losers; len(losers) != 1 {
		t.Errorf("recovery found %d losers, want 1", len(losers))
	}
	if err := errors.Join(eng.Close(), s.Close(context.Background())); err != nil {
		t.Errorf("close: %v", err)
	}
}
