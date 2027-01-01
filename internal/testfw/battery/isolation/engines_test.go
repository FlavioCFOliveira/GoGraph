package isolation_test

// Histories through Cypher: two engines and Bolt sessions over one store (TestEnginesHistory).
// Cypher shows no start or commit instants, so the order of the versions comes from the content:
// a register is a list to which every write appends a value of its own (Elle, Kingsbury and
// Alvaro, VLDB 2020), in a node or in a relationship of a dense hub, and a set is the
// relationships of a hub, which writers add to without a conflict.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/config"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// The keys 0 to nodeLists-1 are lists in nodes, the next relLists lists in relationships, and
// the rest sets.
const (
	nodeLists  = 4
	relLists   = 3
	setKeys    = 2
	engineKeys = nodeLists + relLists + setKeys
	// localSessions use an engine each in turn; boltSessions a driver.
	localSessions = 5
	boltSessions  = 4
)

func isSet(key int) bool { return key >= nodeLists+relLists }

// access returns the statement that reads key $k, or adds $v to it and reads it.
func access(key int, add bool) string {
	switch {
	case isSet(key) && add:
		return "MATCH (h:H {k: $k}), (z:Z) CREATE (h)-[:S {v: $v}]->(z) WITH h MATCH (h)-[r:S]->() RETURN collect(r.v)"
	case isSet(key):
		return "MATCH (h:H {k: $k})-[r:S]->() RETURN collect(r.v)"
	}
	q := "MATCH (n:K {k: $k})"
	if key >= nodeLists {
		q = "MATCH (:HUB)-[n:E {k: $k}]->()"
	}
	if add {
		q += " SET n.l = n.l + $v"
	}
	return q + " RETURN n.l"
}

// step is one statement of a transaction: what it added, 0 for a read, and what it read.
type step struct {
	key, add int
	read     []int
	done     bool // the statement returned
}

// fate is how a transaction ended.
type fate uint8

const (
	committed fate = iota
	aborted
	unknown // its context ended during the commit
)

// trans is one recorded transaction of a session, the seq-th of it.
type trans struct {
	id, session, seq int
	how              string
	fate             fate
	steps            []step
}

// ask runs an access and returns the values it reads.
type ask func(ctx context.Context, key, add int) ([]int, error)

type cypherRun func(q string, p map[string]expr.Value) (*cypher.Result, error)

func (run cypherRun) ask(_ context.Context, key, add int) ([]int, error) {
	res, err := run(access(key, add > 0), map[string]expr.Value{"k": expr.IntegerValue(key), "v": expr.IntegerValue(add)})
	if err != nil {
		return nil, err
	}
	var out []int
	n := 0
	for ; res.Next(); n++ {
		l, _ := res.ValueAt(0).(expr.ListValue)
		for _, v := range l {
			i, _ := v.(expr.IntegerValue)
			out = append(out, int(i))
		}
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, fmt.Errorf("key %d gives %d rows", key, n)
	}
	return out, nil
}

type boltRun func(ctx context.Context, q string, p map[string]any) (neo4j.ResultWithContext, error)

func (run boltRun) ask(ctx context.Context, key, add int) ([]int, error) {
	res, err := run(ctx, access(key, add > 0), map[string]any{"k": key, "v": add})
	if err != nil {
		return nil, err
	}
	rec, err := res.Single(ctx)
	if err != nil {
		return nil, err
	}
	l, _ := rec.Values[0].([]any)
	out := make([]int, 0, len(l))
	for _, v := range l {
		i, _ := v.(int64)
		out = append(out, int(i))
	}
	return out, nil
}

// refused reports a transaction that the engine refused and a client may repeat.
func refused(err error) bool {
	var ne *neo4j.Neo4jError
	return retryable(err) || errors.As(err, &ne) && ne.Classification() == "TransientError"
}

// field is the store with its engines and what the sessions record.
type field struct {
	a, b  *cypher.Engine
	drv   neo4j.DriverWithContext
	value atomic.Int64 // the last value handed out
	made  atomic.Int64 // committed transactions
	stop  atomic.Bool
	// outside is the detector's defect: reads of a transaction that has not written the key
	// go around its snapshot.
	outside bool

	mu  sync.Mutex
	txs []*trans
	err error
}

func (f *field) record(t *trans, end fate) {
	t.fate = end
	f.mu.Lock()
	defer f.mu.Unlock()
	t.id = len(f.txs)
	f.txs = append(f.txs, t)
}

func (f *field) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = err
	}
	f.stop.Store(true)
}

// ended records t by the error of its commit, or of the statement that is its commit.
func (f *field) ended(t *trans, err error) {
	switch {
	case err == nil:
		f.record(t, committed)
		f.made.Add(1)
	case refused(err):
		f.record(t, aborted)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		f.record(t, unknown)
	default:
		f.fail(fmt.Errorf("session %d, %s: %w", t.session, t.how, err))
	}
}

// step runs one access and adds it to t.
func (f *field) step(ctx context.Context, t *trans, a ask, key int, add bool) error {
	s := step{key: key}
	if add {
		s.add = int(f.value.Add(1))
	}
	if f.outside && !add && !slices.ContainsFunc(t.steps, func(x step) bool { return x.key == key && x.add > 0 }) {
		a = cypherRun(func(q string, p map[string]expr.Value) (*cypher.Result, error) { return f.b.Run(ctx, q, p) }).ask
	}
	var err error
	s.read, err = a(ctx, key, s.add)
	s.done = err == nil
	t.steps = append(t.steps, s)
	return err
}

// body runs 1 to 5 random accesses.
func (f *field) body(ctx context.Context, r *rand.Rand, t *trans, a ask) error {
	for range testfw.IntBetween(r, 1, 5) {
		if err := f.step(ctx, t, a, r.IntN(engineKeys), r.IntN(2) == 0); err != nil {
			return err
		}
		if r.IntN(4) == 0 {
			time.Sleep(time.Duration(r.IntN(3)) * time.Millisecond)
		}
	}
	return nil
}

// local runs transactions of session s on one engine: explicit ones, read transactions and
// statements of their own, some with a context that ends.
func (f *field) local(ctx context.Context, r *rand.Rand, s int) {
	eng := []*cypher.Engine{f.a, f.b}[s%2]
	sess := eng.NewSession()
	for seq := 0; !f.stop.Load(); seq++ {
		time.Sleep(time.Duration(r.IntN(10)) * time.Millisecond) // room for the sessions behind the network
		t := &trans{session: s, seq: seq}
		switch r.IntN(4) {
		case 0:
			t.how = "a statement"
			c, cancel := context.WithCancel(ctx)
			if r.IntN(4) == 0 {
				time.AfterFunc(time.Duration(r.IntN(1500))*time.Microsecond, cancel)
			}
			err := f.step(c, t, cypherRun(func(q string, p map[string]expr.Value) (*cypher.Result, error) { return sess.RunInTx(c, q, p) }).ask, r.IntN(engineKeys), true)
			cancel()
			f.ended(t, err)
		case 1:
			t.how = "a read transaction"
			tx, err := sess.BeginReadTx(ctx)
			for range testfw.IntBetween(r, 3, 10) {
				if err != nil {
					break
				}
				err = f.step(ctx, t, cypherRun(tx.Exec).ask, r.IntN(engineKeys), false)
			}
			if err == nil {
				err = tx.Commit()
			}
			f.ended(t, err)
		default:
			t.how = "an explicit transaction"
			tx, err := sess.BeginTx(ctx)
			if err != nil {
				f.fail(err)
				return
			}
			if err := f.body(ctx, r, t, cypherRun(tx.Exec).ask); err != nil || r.IntN(8) == 0 {
				if err != nil && !refused(err) {
					f.fail(err)
				}
				_ = tx.Rollback() // a refused transaction may be rolled back already
				f.record(t, aborted)
				continue
			}
			f.ended(t, tx.Commit())
		}
	}
}

// bolt runs transactions of session s through the driver: explicit ones, managed ones, which
// the driver repeats, and statements of their own.
func (f *field) bolt(ctx context.Context, r *rand.Rand, s int) {
	sess := f.drv.NewSession(ctx, neo4j.SessionConfig{})
	defer func() { _ = sess.Close(ctx) }() // the driver's Close reports what matters
	for seq := 0; !f.stop.Load(); seq++ {
		t := &trans{session: s, seq: seq}
		switch r.IntN(8) {
		case 0:
			t.how = "a managed transaction over Bolt"
			_, err := sess.ExecuteWrite(ctx, func(tx neo4j.ManagedTransaction) (any, error) {
				if len(t.steps) > 0 { // the attempt before this one was not committed
					before := *t
					f.record(&before, aborted)
					t.steps = nil
				}
				return nil, f.body(ctx, r, t, boltRun(tx.Run).ask)
			})
			f.ended(t, err)
		case 1, 2:
			t.how = "a statement over Bolt"
			f.ended(t, f.step(ctx, t, boltRun(func(ctx context.Context, q string, p map[string]any) (neo4j.ResultWithContext, error) {
				return sess.Run(ctx, q, p)
			}).ask, r.IntN(engineKeys), true))
		default:
			t.how = "an explicit transaction over Bolt"
			tx, err := sess.BeginTransaction(ctx)
			if err != nil {
				f.fail(err)
				return
			}
			if err := f.body(ctx, r, t, boltRun(tx.Run).ask); err != nil {
				_ = tx.Close(ctx) // the server has ended it
				f.ended(t, err)
				continue
			}
			f.ended(t, tx.Commit(ctx))
		}
	}
}

// enginesHistory opens a store, records about commits committed transactions of all sessions
// beside index changes, and returns what is wrong with their history.
func enginesHistory(ctx context.Context, env *testfw.Env, commits int64, outside bool) (found []string, summary string, err error) {
	o, err := store.OpenPagedCtx(ctx, filepath.Join(env.TempDir(), "engines"),
		store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{PageCacheBytes: 128 * 16384, CheckpointWALBytes: 1 << 20})
	if err != nil {
		return nil, "", err
	}
	f := &field{a: cypher.NewEngineWithOpened(o), b: cypher.NewEngineWithOpened(o), outside: outside}
	served := cypher.NewEngineWithOpened(o)
	defer func() { err = errors.Join(err, f.a.Close(), f.b.Close(), served.Close(), o.CloseCtx(ctx)) }()
	auto := func(q string) error {
		res, err := f.a.RunInTx(ctx, q, nil)
		if err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
		return errors.Join(res.Err(), res.Close())
	}
	for _, q := range []string{
		"UNWIND range(0, 3) AS k CREATE (:K {k: k, l: []})",
		"CREATE (h:HUB) WITH h UNWIND range(4, 400) AS k CREATE (h)-[:E {k: k, l: []}]->(:Y)",
		"CREATE (:Z)", "UNWIND [7, 8] AS k CREATE (:H {k: k})", "MATCH (h:H), (z:Z) CREATE (h)-[:S {v: 0}]->(z)",
	} {
		if err := auto(q); err != nil {
			return nil, "", err
		}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	srv, err := server.NewServer(served, server.Options{Auth: server.NoAuthHandler{}})
	if err != nil {
		return nil, "", errors.Join(err, ln.Close())
	}
	ends := make(chan error, 1)
	go func() { ends <- srv.Serve(ctx, ln) }()
	defer func() { err = errors.Join(err, srv.Shutdown(ctx), <-ends) }()
	f.drv, err = neo4j.NewDriverWithContext("bolt://"+ln.Addr().String(), neo4j.NoAuth(), func(c *config.Config) { c.MaxTransactionRetryTime = 20 * time.Second })
	if err != nil {
		return nil, "", err
	}
	defer func() { err = errors.Join(err, f.drv.Close(ctx)) }()
	// The driver (v5.28.4) sets a field of its connector at the first connection without a lock:
	// make that one before the sessions run together.
	if err := f.drv.VerifyConnectivity(ctx); err != nil {
		return nil, "", err
	}

	var wg sync.WaitGroup
	for s := range localSessions + boltSessions {
		r := env.Fork()
		wg.Go(func() {
			if s < localSessions {
				f.local(ctx, r, s)
			} else {
				f.bolt(ctx, r, s)
			}
		})
	}
	r := env.Fork()
	wg.Go(func() { // indexes under the keys come and go
		for !f.stop.Load() {
			if err := auto(testfw.Pick(r, []string{
				"CREATE INDEX i1 IF NOT EXISTS FOR (n:K) ON (n.k)", "DROP INDEX i1 IF EXISTS",
				"CREATE INDEX i2 IF NOT EXISTS FOR ()-[r:E]-() ON (r.k)", "DROP INDEX i2 IF EXISTS",
				"CREATE INDEX i3 IF NOT EXISTS FOR ()-[r:S]-() ON (r.v)", "DROP INDEX i3 IF EXISTS",
			})); err != nil && !refused(err) {
				f.fail(err)
			}
			time.Sleep(15 * time.Millisecond)
		}
	})
	for f.made.Load() < commits && !f.stop.Load() && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	f.stop.Store(true)
	wg.Wait()
	if f.err != nil {
		return nil, "", f.err
	}
	final := make([][]int, engineKeys)
	last := cypherRun(func(q string, p map[string]expr.Value) (*cypher.Result, error) { return f.a.RunInTx(ctx, q, p) })
	for k := range final {
		if final[k], err = last.ask(ctx, k, 0); err != nil {
			return nil, "", err
		}
	}
	found = judgeHistory(f.txs, final)
	by := map[string]int{}
	for _, t := range f.txs {
		if t.fate == committed {
			by[t.how]++
		}
	}
	for how, n := range by {
		summary += fmt.Sprintf(" %s %d,", how, n)
	}
	if !outside && len(by) < 6 {
		return found, summary, fmt.Errorf("only %d kinds of transaction committed: %v", len(by), by)
	}
	return found, fmt.Sprintf("%d transactions; committed:%s", len(f.txs), strings.TrimSuffix(summary, ",")), nil
}

// place names a value of a key; every value is added once.
type place struct{ key, value int }

// judgeHistory returns what txs did that snapshot isolation, with sessions that see their own
// commits, forbids. final is the content of every key at the end, whose order is the order of
// the writes of a list.
func judgeHistory(txs []*trans, final [][]int) (found []string) {
	bad := func(format string, a ...any) { found = append(found, fmt.Sprintf(format, a...)) }
	writer, at := map[place]*trans{}, map[place]int{}
	for k, l := range final {
		for i, v := range l {
			if _, twice := at[place{k, v}]; twice {
				bad("key %d holds %d twice: a transaction was applied twice", k, v)
			}
			at[place{k, v}] = i
		}
	}
	adds := make([]map[int][]int, len(txs)) // by transaction and key
	for _, t := range txs {
		adds[t.id] = map[int][]int{}
		there := false
		for _, s := range t.steps {
			if s.add > 0 {
				writer[place{s.key, s.add}] = t
				adds[t.id][s.key] = append(adds[t.id][s.key], s.add)
				_, in := at[place{s.key, s.add}]
				there = there || in
			}
		}
		if t.fate == unknown { // the content tells; a part of it is found below
			t.fate = aborted
			if there {
				t.fate = committed
			}
		}
		for k, vs := range adds[t.id] {
			for _, v := range vs {
				if _, in := at[place{k, v}]; in != (t.fate == committed) {
					bad("transaction %d (%s) committed=%t, and its value %d is in key %d: %t", t.id, t.how, t.fate == committed, v, k, in)
				}
			}
		}
	}
	// dep holds the write, read and session dependencies, anti the anti-dependencies.
	dep, anti := make([]map[int]bool, len(txs)), make([]map[int]bool, len(txs))
	for i := range txs {
		dep[i], anti[i] = map[int]bool{}, map[int]bool{}
	}
	edge := func(m []map[int]bool, from, to *trans) {
		if from != nil && to != nil && from != to {
			m[from.id][to.id] = true
		}
	}
	for k, l := range final {
		for i := 1; i < len(l) && !isSet(k); i++ {
			edge(dep, writer[place{k, l[i-1]}], writer[place{k, l[i]}])
		}
	}
	for _, t := range txs {
		own, seen := map[int][]int{}, map[int][]int{}
		for i, s := range t.steps {
			if s.add > 0 {
				own[s.key] = append(own[s.key], s.add)
			}
			if !s.done {
				continue
			}
			var mine, others []int
			for _, v := range s.read {
				switch {
				case v == 0: // the value a set begins with
				case writer[place{s.key, v}] == t:
					mine = append(mine, v)
				default:
					others = append(others, v)
				}
			}
			if isSet(s.key) {
				slices.Sort(mine)
				slices.Sort(others)
			}
			if !slices.Equal(mine, own[s.key]) {
				bad("transaction %d (%s), step %d: reads %v of its own writes to key %d, wrote %v", t.id, t.how, i, mine, s.key, own[s.key])
			}
			if before, again := seen[s.key]; again && !slices.Equal(before, others) {
				bad("transaction %d (%s) reads key %d twice and not the same: %d values, then %d", t.id, t.how, s.key, len(before), len(others))
			}
			seen[s.key] = others
			readEdges(t, s.key, others, final[s.key], writer, adds, bad, func(w *trans) { edge(dep, w, t) }, func(w *trans) { edge(anti, t, w) })
		}
	}
	last := map[int]*trans{}
	inOrder := slices.Clone(txs)
	slices.SortStableFunc(inOrder, func(a, b *trans) int { return a.seq - b.seq })
	for _, t := range inOrder {
		if t.fate == committed {
			edge(dep, last[t.session], t)
			last[t.session] = t
		}
	}
	if c := forbiddenCycle(dep, anti); c != nil {
		bad("a cycle without two anti-dependencies in a row (lost update, G1c or G-single) over the transactions %v", c)
	}
	return found
}

// readEdges judges one read of key, others being the values of other transactions it shows,
// and reports whom the reader depends on and who overwrote what it read.
func readEdges(t *trans, key int, others, final []int, writer map[place]*trans, adds []map[int][]int, bad func(string, ...any), after, before func(*trans)) {
	shown := map[*trans]int{}
	for _, v := range others {
		w := writer[place{key, v}]
		if w == nil || w.fate != committed {
			bad("transaction %d (%s) reads %d in key %d, which nobody committed", t.id, t.how, v, key)
			continue
		}
		shown[w]++
	}
	for w, n := range shown {
		if want := len(adds[w.id][key]); n != want {
			bad("transaction %d (%s) reads %d of the %d writes of transaction %d to key %d", t.id, t.how, n, want, w.id, key)
		}
	}
	if isSet(key) {
		for w := range shown {
			after(w)
		}
		for _, v := range final {
			if w := writer[place{key, v}]; w != nil && shown[w] == 0 {
				before(w)
			}
		}
		return
	}
	if len(others) > len(final) || !slices.Equal(others, final[:len(others)]) {
		bad("transaction %d (%s) reads key %d in another order than the final one", t.id, t.how, key)
		return
	}
	if len(others) > 0 {
		after(writer[place{key, others[len(others)-1]}])
	}
	if len(others) < len(final) {
		before(writer[place{key, final[len(others)]}])
	}
}

// forbiddenCycle returns a cycle in which no two anti-dependencies follow each other, which
// snapshot isolation forbids (Fekete et al., TODS 2005), or nil. It looks for a cycle in the
// graph whose edges are a dependency, or a dependency and an anti-dependency after it.
func forbiddenCycle(dep, anti []map[int]bool) []int {
	next := make([][]int, len(dep))
	for a := range dep {
		to := map[int]bool{}
		for b := range dep[a] {
			to[b] = true
			for c := range anti[b] {
				to[c] = true
			}
		}
		if to[a] {
			return []int{a}
		}
		for b := range to {
			next[a] = append(next[a], b)
		}
	}
	mark := make([]uint8, len(dep)) // 1 on the path, 2 done
	var path []int
	var visit func(int) []int
	visit = func(a int) []int {
		mark[a] = 1
		path = append(path, a)
		for _, b := range next[a] {
			if mark[b] == 1 {
				return slices.Clone(path[slices.Index(path, b):])
			}
			if mark[b] == 0 {
				if c := visit(b); c != nil {
					return c
				}
			}
		}
		path = path[:len(path)-1]
		mark[a] = 2
		return nil
	}
	for a := range dep {
		if mark[a] == 0 {
			if c := visit(a); c != nil {
				return c
			}
		}
	}
	return nil
}

// enginesCommits is the number of committed transactions of one history.
const enginesCommits = 500

// TestEnginesHistory records histories of transactions of every kind that a client has, through
// two engines and Bolt sessions over one store, and requires snapshot isolation of them, with
// sessions that see their own commits; nothing lost, nothing applied twice.
func TestEnginesHistory(t *testing.T) {
	testfw.Begin(t)
	n := 1
	switch {
	case testfw.Layer() >= testfw.Nightly:
		n = 200
	case testfw.Layer() >= testfw.Soak:
		n = 25
	}
	for i := range n {
		t.Run(fmt.Sprintf("store=%d", i), func(t *testing.T) {
			env := testfw.Begin(t)
			found, summary, err := enginesHistory(ctxFor(t), env, enginesCommits, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range found[:min(len(found), 10)] {
				t.Error(p)
			}
			t.Log(summary)
		})
	}
}

// TestEnginesHistoryDetector: when reads of a transaction go around its snapshot, the judge
// reports it.
func TestEnginesHistoryDetector(t *testing.T) {
	env := testfw.Begin(t)
	found, _, err := enginesHistory(ctxFor(t), env, enginesCommits, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) == 0 {
		t.Fatal("reads outside of the snapshot went unreported")
	}
	t.Logf("reported %d times, for example: %s", len(found), found[0])
}
