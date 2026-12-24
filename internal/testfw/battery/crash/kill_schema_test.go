package crash_test

// Real SIGKILLs of a process that changes its schema and its hubs while it writes. The kills of
// TestKillLoop land in plain writes; these land in index builds, drops, the rollbacks beside
// them, and the moves of the relationships of a node to the dense tree.
//
// Layer: short (3 kills of one store); soak (60); nightly (300).

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

const (
	// schemaChildMode is the subproc mode of the child.
	schemaChildMode = "crash-battery-kill-schema"
	schemaWriters   = 3
	// schemaValues is the number of values of n.k and r.u of one writer.
	schemaValues = 40
)

// schemaChanges are the schema statements of the child.
var schemaChanges = []string{
	"CREATE INDEX ix IF NOT EXISTS FOR (n:D) ON (n.k)", "DROP INDEX ix IF EXISTS",
	"CREATE INDEX rx IF NOT EXISTS FOR ()-[r:R]-() ON (r.u)", "DROP INDEX rx IF EXISTS",
	"CREATE CONSTRAINT c IF NOT EXISTS FOR (n:D) REQUIRE n.k IS UNIQUE", "DROP CONSTRAINT c IF EXISTS",
}

// schemaWrites are the writes of the child: $i and $k belong to the writer, hub $h to all.
var schemaWrites = []string{
	"CREATE (:D {i:$i, k:$k})",
	"MATCH (n:D {i:$i}) SET n.k = $k",
	"MATCH (n:D {i:$i}) DETACH DELETE n",
	"MATCH (n:D {i:$i}) REMOVE n:D SET n:D",
	"MERGE (n:D {k:$k}) ON CREATE SET n.i = $i",
	"MATCH (n:D {i:$i}) MATCH (h:H {h:$h}) CREATE (n)-[:R {u:$k}]->(h)",
	"MATCH (n:D {i:$i})-[r:R]->() SET r.u = $k",
	"UNWIND range(1, 60) AS x MATCH (h:H {h:$h}) CREATE (:L)-[:R {u:x}]->(h)",
	"MATCH (l:L)-[r:R]->(:H {h:$h}) WITH l LIMIT 100 DETACH DELETE l",
}

func schemaStoreOptions() store.Options[string, float64] {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// drain runs q and returns its rows as text, sorted.
func drain(run func(string, map[string]expr.Value) (*cypher.Result, error), q string, params map[string]int64) ([]string, error) {
	ps := make(map[string]expr.Value, len(params))
	for k, v := range params {
		ps[k] = expr.IntegerValue(v)
	}
	res, err := run(q, ps)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	var out []string
	for res.Next() {
		parts := make([]string, len(res.Columns()))
		for i := range parts {
			parts[i] = res.ValueAt(i).String()
		}
		out = append(out, strings.Join(parts, " "))
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return nil, fmt.Errorf("%s: %w", q, err)
	}
	slices.Sort(out)
	return out, nil
}

// expected reports whether err is one the statements of the child may end with.
func expected(err error) bool {
	return errors.Is(err, mvcc.ErrSerializationConflict) || errors.Is(err, exec.ErrConstraintViolation)
}

// runSchemaChild is the child: args are the store directory, the seed and the checkpoint
// trigger in bytes. It prints "ready" once the store is open. Each writer raises a counter of
// its own in every transaction, a third of which roll back, and prints "ack <writer> <counter>"
// after each commit, until the process is killed. An error it does not expect ends it with
// status childFailed.
func runSchemaChild(args []string) int {
	if len(args) != 3 {
		fmt.Fprintf(os.Stderr, "schema child: want 3 arguments, got %q\n", args)
		return childFailed
	}
	seed, err1 := strconv.ParseUint(args[1], 10, 64)
	cp, err2 := strconv.ParseInt(args[2], 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		fmt.Fprintf(os.Stderr, "schema child: %v\n", err)
		return childFailed
	}
	ctx, cancel := context.WithTimeout(context.Background(), childLife)
	defer cancel()
	o, err := store.OpenPagedCtx(ctx, args[0], schemaStoreOptions(), &paged.Options{CheckpointWALBytes: cp})
	if err != nil {
		fmt.Fprintf(os.Stderr, "schema child: open: %v\n", err)
		return childFailed
	}
	if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
		fmt.Fprintf(os.Stderr, "schema child: journal: %v\n", err)
		return childFailed
	}
	eng := cypher.NewEngineWithOpened(o)
	auto := func(q string, p map[string]expr.Value) (*cypher.Result, error) { return eng.RunInTx(ctx, q, p) }
	for w := range schemaWriters {
		if _, err := drain(auto, "MERGE (c:C {w:$w}) ON CREATE SET c.n = 0 MERGE (:H {h:$h})", map[string]int64{"w": int64(w), "h": int64(w % 2)}); err != nil {
			fmt.Fprintf(os.Stderr, "schema child: %v\n", err)
			return childFailed
		}
	}
	failed := make(chan error, schemaWriters+1)
	var wg sync.WaitGroup
	for w := range schemaWriters {
		r := rand.New(rand.NewPCG(seed, uint64(w))) //nolint:gosec // G404: test workload, seeded by the parent
		wg.Go(func() {
			for ctx.Err() == nil {
				if err := schemaChildStep(ctx, eng, r, w); err != nil && !expected(err) && ctx.Err() == nil {
					failed <- fmt.Errorf("writer %d: %w", w, err)
					cancel()
					return
				}
			}
		})
	}
	r := rand.New(rand.NewPCG(seed, schemaWriters)) //nolint:gosec // G404: test workload, seeded by the parent
	wg.Go(func() {
		for ctx.Err() == nil {
			_, err := drain(auto, testfw.Pick(r, schemaChanges), nil)
			if errors.Is(err, exec.ErrConstraintViolation) { // make room for the constraint
				_, err = drain(auto, "MATCH (n:D) DETACH DELETE n", nil)
			}
			if err != nil && !expected(err) && ctx.Err() == nil {
				failed <- err
				cancel()
				return
			}
			time.Sleep(time.Duration(r.IntN(3000)) * time.Microsecond)
		}
	})
	wg.Wait()
	close(failed)
	for err := range failed {
		fmt.Fprintf(os.Stderr, "schema child: %v\n", err)
		return childFailed
	}
	return childSurvived
}

// schemaChildStep runs one transaction of writer w.
func schemaChildStep(ctx context.Context, eng *cypher.Engine, r *rand.Rand, w int) error {
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		return err
	}
	n, err := drain(tx.Exec, "MATCH (c:C {w:$w}) SET c.n = c.n + 1 RETURN c.n", map[string]int64{"w": int64(w)})
	for range r.IntN(5) {
		if err != nil {
			break
		}
		base := int64(w * 100)
		_, err = drain(tx.Exec, testfw.Pick(r, schemaWrites), map[string]int64{"i": base + r.Int64N(30), "k": base + r.Int64N(schemaValues), "h": r.Int64N(2)})
	}
	if err != nil || r.IntN(3) == 0 {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// One write: a whole line reaches the pipe.
	_, err = fmt.Fprintf(os.Stdout, "ack %d %s\n", w, n[0])
	return err
}

// TestKillBesideSchemaChanges kills a process again and again while it builds and drops indexes
// and a constraint beside writers, rollbacks and hubs, and opens the same store after each
// kill. Every acknowledged commit is there and at most the one in flight besides, a read by an
// index finds what a scan finds, a UNIQUE constraint in force holds, and the closed store passes
// storecheck at level 3. A kill can also cut the creation of the store: the open then says that
// it was never committed, which is right as long as no child has had the store open, and the next
// child gets a new directory.
func TestKillBesideSchemaChanges(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	kills := 3
	switch {
	case testfw.Layer() >= testfw.Nightly:
		kills = 300
	case testfw.Layer() >= testfw.Soak:
		kills = 60
	}
	dir, opened, cut := filepath.Join(env.TempDir(), "store"), false, 0
	last := map[int]int64{}
	commits := int64(0)
	// On a slow machine a kill may come before the first commit. Then the next one comes later,
	// and a few more follow when no child got that far.
	i := 0
	for ; i < kills || commits == 0 && i < 3*kills; i++ {
		cp := int64(testfw.IntBetween(r, 32<<10, 1<<20))
		delay := time.Duration(testfw.IntBetween(r, killDelayMinMs, killDelayMaxMs)) * time.Millisecond
		if commits == 0 {
			delay <<= min(i, 5)
		}
		seed := r.Uint64()
		ctx, cancel := context.WithTimeout(t.Context(), delay) // SIGKILL at the deadline
		stdout, stderr, err := subproc.RunCtx(ctx, t, schemaChildMode, dir, strconv.FormatUint(seed, 10), strconv.FormatInt(cp, 10))
		cancel()
		if !killedBySIGKILL(err) {
			t.Fatalf("kill %d (seed %d, delay %v): the child was not killed by SIGKILL (err %v)\nstderr:\n%s", i, seed, delay, err, stderr)
		}
		before := last[0] + last[1] + last[2]
		sc := bufio.NewScanner(bytes.NewReader(stdout))
		for sc.Scan() {
			opened = opened || sc.Text() == "ready"
			var w int
			var n int64
			if _, err := fmt.Sscanf(sc.Text(), "ack %d %d", &w, &n); err == nil {
				last[w] = max(last[w], n)
			}
		}
		if !verifySchemaKill(t, dir, opened, last) {
			cut++
			dir = filepath.Join(env.TempDir(), fmt.Sprintf("store%d", i+1))
			continue
		}
		opened = true
		if t.Failed() {
			t.Fatalf("after kill %d of %d (seed %d, delay %v, checkpoint at %d bytes)", i+1, kills, seed, delay, cp)
		}
		commits += last[0] + last[1] + last[2] - before
	}
	t.Logf("%d kills, %d of them in the creation of the store, %d commits verified", i, cut, commits)
	if commits == 0 {
		t.Error("no child acknowledged a commit: the kills test nothing")
	}
}

// verifySchemaKill opens the store, compares it with the counters last, which it raises to
// what it finds, and checks the closed store. opened reports that a child has had the store
// open. It returns false when the kill cut the creation of the store.
func verifySchemaKill(t *testing.T, dir string, opened bool, last map[int]int64) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	requireSoundUnopened(ctx, t, dir, opened)
	o, err := store.OpenPagedCtx(ctx, dir, schemaStoreOptions(), &paged.Options{})
	if !opened && errors.Is(err, store.ErrUncommittedStore) {
		return false
	}
	if err != nil {
		t.Errorf("open (a child had the store open: %t): %v", opened, err)
		return true
	}
	eng := cypher.NewEngineWithOpened(o)
	read := func(q string, p map[string]int64) []string {
		got, err := drain(func(q string, ps map[string]expr.Value) (*cypher.Result, error) { return eng.Run(ctx, q, ps) }, q, p)
		if err != nil {
			t.Error(err)
		}
		return got
	}
	for w := range schemaWriters {
		got := read("MATCH (c:C {w:$w}) RETURN c.n", map[string]int64{"w": int64(w)})
		n := int64(0)
		if len(got) == 1 {
			n, _ = strconv.ParseInt(got[0], 10, 64)
		}
		if n < last[w] || n > last[w]+1 {
			t.Errorf("writer %d: counter %v, the last acknowledged one is %d and one commit may be in flight", w, got, last[w])
		}
		last[w] = n
	}
	if strings.Contains(strings.Join(read("SHOW CONSTRAINTS", nil), "\n"), "UNIQUE") {
		if twice := read("MATCH (n:D) WHERE n.k IS NOT NULL WITH [n.k][0] AS k, count(*) AS c WHERE c > 1 RETURN k, c", nil); len(twice) > 0 {
			t.Errorf("the UNIQUE constraint is in force, and values are held more than once: %v", twice)
		}
	}
	for w := range schemaWriters {
		for v := range int64(schemaValues) {
			p := map[string]int64{"v": int64(w*100) + v}
			for _, q := range [][2]string{
				{"MATCH (n:D {k:$v}) RETURN n.i", "MATCH (n:D) WHERE [n.k][0] = $v RETURN n.i"},
				{"MATCH ()-[r:R {u:$v}]->() RETURN count(*)", "MATCH ()-[r:R]->() WHERE [r.u][0] = $v RETURN count(*)"},
			} {
				if a, b := read(q[0], p), read(q[1], p); !slices.Equal(a, b) {
					t.Errorf("value %d: %s finds %v, a scan %v", p["v"], q[0], a, b)
				}
			}
		}
	}
	awaitRollbacks(ctx, t, o.Paged())
	if err := errors.Join(eng.Close(), o.CloseCtx(ctx)); err != nil {
		t.Errorf("close after recovery: %v", err)
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
	switch {
	case err != nil:
		t.Errorf("storecheck: %v", err)
	case !rep.OK():
		t.Errorf("the recovered store fails storecheck level 3:\n%s", rep)
	}
	return true
}

// requireSoundUnopened checks, with check.Verify, the store in dir as a kill left it: it is
// sound before an open has recovered it (rmp #4049). opened reports that a child has had the
// store open; without that the kill may have cut its creation.
func requireSoundUnopened(ctx context.Context, t *testing.T, dir string, opened bool) {
	t.Helper()
	for _, cross := range []bool{false, true} {
		rep, err := check.Verify(ctx, dir, check.VerifyOptions{CrossReferences: cross})
		if !opened && (errors.Is(err, store.ErrUncommittedStore) || errors.Is(err, fs.ErrNotExist)) {
			return
		}
		if err != nil || !rep.OK() {
			t.Errorf("Verify of the killed store (a child had it open: %t, cross %t) = %+v, %v; want a sound one", opened, cross, rep, err)
		}
	}
}
