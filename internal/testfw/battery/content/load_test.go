package content_test

// The load: concurrent writers, a reader of snapshots and a changer of the schema.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// itemsOf is the number of item ids of one writer, and linkIDs that of its relationship ids.
const (
	itemsOf = 1000
	linkIDs = 10_000_000
	// maxLinks is the number of relationships above which a writer deletes instead of adding
	// many at once.
	maxLinks = 450
)

// load is the writers and what the environment of a test allows them to meet.
type load struct {
	ctx     context.Context //nolint:containedctx // a load lives for one test and every goroutine of it runs under this context
	writers []*writer
	// long adds values of up to 40 kB, and heavy deadlines and transactions over every item.
	long, heavy bool

	// crashed: the machine or the process is gone; what an operation returns says nothing.
	crashed atomic.Bool
	// mayStop: a failed fsync or a full log may stop the store.
	mayStop atomic.Bool
	// noRoom: the data files are full. The store must refuse and go on.
	noRoom atomic.Bool
	stop   atomic.Bool

	commits, refused, unknown, snapshots atomic.Int64

	mu  sync.Mutex
	err error // the first defect
}

func newLoad(ctx context.Context, env *testfw.Env, writers int) *load {
	l := &load{ctx: ctx}
	for i := range writers {
		l.writers = append(l.writers, &writer{id: i, r: env.Fork(), link: i * linkIDs, hist: history{states: []*state{newState()}}})
	}
	return l
}

// fail keeps the first defect and ends the load.
func (l *load) fail(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err == nil {
		l.err = fmt.Errorf(format, a...)
	}
	l.stop.Store(true)
}

func (l *load) defect() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *load) ending() bool { return l.stop.Load() || l.crashed.Load() || l.ctx.Err() != nil }

// setup creates the hubs, unless they are there.
func setup(ctx context.Context, eng *cypher.Engine) error {
	_, err := rows(auto(ctx, eng), "UNWIND range(0, $n) AS h MERGE (x:H {h: h}) ON CREATE SET x.c = 0", params{"n": integer(hubs - 1)})
	return err
}

// auto runs statements of their own.
func auto(ctx context.Context, eng *cypher.Engine) runner {
	return func(q string, p params) (*cypher.Result, error) { return eng.RunInTx(ctx, q, p) }
}

// refusal reports whether err says that nothing was done and a later try may succeed.
func (l *load) refusal(err error) bool {
	for _, e := range []error{
		mvcc.ErrSerializationConflict, mvcc.ErrNoUndoStream, mvcc.ErrSnapshotTooOld, undo.ErrUndoSpace,
		undo.ErrTxUndoLimit, store.ErrNoWriteSlot, store.ErrCacheExhausted,
	} {
		if errors.Is(err, e) {
			return true
		}
	}
	return l.noRoom.Load() && errors.Is(err, store.ErrDiskFull)
}

func ended(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// writer runs one transaction after the other on its own items and on the hubs. It belongs
// to one goroutine.
type writer struct {
	id   int
	r    *rand.Rand
	link int // the last relationship id used
	hist history
	// lost: the last commit is unknown and nothing tells, since only counters of hubs differ.
	lost atomic.Bool
}

// run writes until the load ends.
func (w *writer) run(l *load, eng *cypher.Engine) {
	sess := eng.NewSession()
	for !l.ending() && !w.lost.Load() {
		w.transaction(l, sess)
	}
}

// transaction runs one autocommit statement or one explicit transaction of a few.
func (w *writer) transaction(l *load, sess *cypher.Session) {
	next := w.hist.last().clone()
	ctx := l.ctx
	if l.heavy && w.r.IntN(4) == 0 {
		c, cancel := context.WithTimeout(ctx, time.Duration(testfw.IntBetween(w.r, 2, 400))*time.Millisecond)
		defer cancel()
		ctx = c
	}
	if w.r.IntN(3) == 0 {
		st := w.statement(l, next)
		w.hist.offer(next) // before the commit can be seen
		_, err := rows(func(q string, p params) (*cypher.Result, error) { return sess.RunInTx(ctx, q, p) }, st.q, st.p)
		w.outcome(l, sess, next, true, st.q, err)
		return
	}
	tx, err := sess.BeginTx(ctx)
	if err != nil {
		w.outcome(l, sess, next, false, "BEGIN", err)
		return
	}
	last := ""
	for range testfw.IntBetween(w.r, 1, 5) {
		st := w.statement(l, next)
		last = st.q
		if _, err = rows(tx.Exec, st.q, st.p); err != nil {
			break
		}
		if w.r.IntN(10) == 0 {
			var got string
			if got, err = viewWriter(tx.Exec, w.id); err != nil {
				break
			}
			if d, n := difference(next.render(), got, 12); n > 0 {
				l.fail("writer %d: a transaction does not see its own changes, the last by %s:\n%s", w.id, last, d)
			}
		}
	}
	if err == nil && w.r.IntN(5) > 0 {
		w.hist.offer(next)
		w.outcome(l, sess, next, true, last, tx.Commit())
		return
	}
	rerr := tx.Rollback()
	if err == nil && rerr != nil && !l.crashed.Load() && !errors.Is(rerr, errCut) && !l.mayStop.Load() && !l.refusal(rerr) && !ended(rerr) {
		l.fail("writer %d: rollback: %w", w.id, rerr)
	}
	if err != nil {
		w.outcome(l, sess, next, false, last, err)
	}
}

// outcome settles the history after a transaction that would make next. offered says that a
// commit was tried.
func (w *writer) outcome(l *load, sess *cypher.Session, next *state, offered bool, what string, err error) {
	crashed := l.crashed.Load()
	revert := func() {
		if offered {
			w.hist.settle(w.hist.last())
		}
	}
	switch {
	case crashed, errors.Is(err, errCut):
		l.unknown.Add(1)
		l.stop.Store(true)
	case err == nil:
		w.hist.settle(next)
		l.commits.Add(1)
	case errors.Is(err, store.ErrStoreUnavailable):
		if !l.mayStop.Load() {
			l.fail("writer %d: the store stopped: %s: %w", w.id, clip(what), err)
			return
		}
		l.unknown.Add(1)
		l.stop.Store(true)
	case l.heavy && ended(err):
		if offered {
			w.resolve(l, sess, next, err)
		}
	case l.refusal(err):
		l.refused.Add(1)
		revert()
	case errors.Is(err, exec.ErrConstraintViolation):
		revert()
		if !next.holdsTwice() {
			l.fail("writer %d: %s refused, and no value is held twice: %w", w.id, clip(what), err)
		}
	default:
		l.fail("writer %d: %s: unexpected error: %w", w.id, clip(what), err)
	}
}

// resolve reads whether the commit of next, whose context ended, was made.
func (w *writer) resolve(l *load, sess *cypher.Session, next *state, cause error) {
	prev := w.hist.last()
	if prev.content() == next.content() {
		w.lost.Store(true)
		return
	}
	for !l.ending() {
		got, err := viewWriter(func(q string, p params) (*cypher.Result, error) { return sess.RunInTx(l.ctx, q, p) }, w.id)
		switch {
		case err != nil:
			if errors.Is(err, store.ErrStoreUnavailable) && !l.mayStop.Load() && !l.crashed.Load() {
				l.fail("writer %d: the store stopped: %w", w.id, err)
			}
			time.Sleep(20 * time.Millisecond)
			continue
		case got == next.content():
			w.hist.settle(next)
		case got == prev.content():
			w.hist.settle(prev)
		default:
			d, _ := difference(next.content(), got, 12)
			l.fail("writer %d: a commit that ended with %v was made in part:\n%s", w.id, cause, d)
		}
		return
	}
}

// statement is a Cypher statement with its parameters.
type statement struct {
	q string
	p params
}

// text returns a string: often one of a few, sometimes long.
func (l *load) text(r *rand.Rand) expr.Value {
	sizes := []int{0, 3, 3, 10, 40, 200, 900}
	if l.long {
		sizes = append(sizes, 2100, 4000+r.IntN(200), 9000, 17000, 40000)
	}
	n := testfw.Pick(r, sizes)
	if n <= 3 {
		return expr.StringValue(string("pqrstuvw"[r.IntN(8)]) + strings.Repeat("x", n))
	}
	return expr.StringValue(randText(r, n))
}

func randText(r *rand.Rand, n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789éß漢"
	al := []rune(letters)
	var b strings.Builder
	for b.Len() < n {
		b.WriteRune(al[r.IntN(len(al))])
	}
	return b.String()
}

// value returns a value of any type a property may have.
func (l *load) value(r *rand.Rand) expr.Value {
	switch r.IntN(12) {
	case 0, 1:
		return integer(r.IntN(20) - 10)
	case 2:
		return expr.IntegerValue(testfw.Pick(r, []int64{math.MaxInt64, math.MinInt64, 1<<53 + 1, 1 << 53, 1<<62 + 1}))
	case 3:
		return expr.FloatValue(testfw.Pick(r, []float64{0.5, math.Copysign(0, -1), 1 << 53, math.Inf(1), math.Inf(-1), math.NaN(), 3, 5e-324, 1e300}))
	case 4:
		return expr.BoolValue(r.IntN(2) == 0)
	case 5:
		return expr.NewDate(1990+r.IntN(5), 1+r.IntN(12), 1+r.IntN(28))
	case 6:
		return expr.NewDateTime(2020, 1, 1, r.IntN(4), 0, 0, 0, time.FixedZone("", 3600*r.IntN(4)))
	case 7:
		return expr.NewDuration(int64(r.IntN(3)), int64(r.IntN(40)), int64(r.IntN(100000)), 0)
	case 8:
		return expr.ListValue{integer(r.IntN(3)), integer(r.IntN(3))}
	default:
		return l.text(r)
	}
}

// anItem returns an item id of w, mostly one that s has.
func (w *writer) anItem(s *state) int {
	if len(s.items) == 0 || w.r.IntN(12) == 0 {
		return w.id*itemsOf + w.r.IntN(60)
	}
	return testfw.Pick(w.r, slices.Sorted(maps.Keys(s.items)))
}

// aLink returns a relationship id of s, or one that nobody has.
func (w *writer) aLink(s *state) int {
	if len(s.links) == 0 {
		return -1
	}
	return testfw.Pick(w.r, slices.Sorted(maps.Keys(s.links)))
}

// statement draws a statement and changes next as it changes the store.
func (w *writer) statement(l *load, next *state) statement {
	if l.heavy && w.r.IntN(12) == 0 { // more pages than a small cache has
		v := expr.StringValue(randText(w.r, testfw.IntBetween(w.r, 9000, 39000)))
		for id := range next.items {
			next.setItem(id, func(it *item) { it.props["s"] = v })
		}
		return statement{"MATCH (n:N) WHERE n.w = $w SET n.s = $s", params{"w": integer(w.id), "s": v}}
	}
	if w.r.IntN(24) < 13 {
		return w.onItem(l, next)
	}
	return w.onLinks(l, next)
}

func (w *writer) unique() expr.Value {
	return expr.StringValue(fmt.Sprintf("u%d-%d", w.id, w.r.IntN(150)))
}

// onItem draws a statement on one node, or a few.
func (w *writer) onItem(l *load, next *state) statement {
	r, me := w.r, integer(w.id)
	id := w.anItem(next)
	p := params{"i": integer(id)}
	switch r.IntN(13) {
	case 0, 1, 2, 3:
		id = w.id*itemsOf + r.IntN(200)
		for next.items[id] != nil {
			id++
		}
		it := &item{labels: uint8(r.IntN(8)), props: params{"w": me, "i": integer(id), "k": integer(r.IntN(40)), "s": l.text(r), "t": l.value(r), "u": w.unique()}}
		next.items[id] = it
		q := "CREATE (n:N"
		for b, name := range itemLabels {
			if it.labels&(1<<b) != 0 {
				q += ":" + name
			}
		}
		return statement{q + " {w: $w, i: $i, k: $k, s: $s, t: $t, u: $u})", maps.Clone(it.props)}
	case 4, 5:
		p["k"] = integer(r.IntN(40))
		next.setItem(id, func(it *item) { it.props["k"] = p["k"] })
		return statement{"MATCH (n:N {i: $i}) SET n.k = $k", p}
	case 6:
		p["s"], p["t"] = l.text(r), l.value(r)
		next.setItem(id, func(it *item) { it.props["s"], it.props["t"] = p["s"], p["t"]; delete(it.props, "x") })
		return statement{"MATCH (n:N {i: $i}) SET n += {s: $s, t: $t, x: null}", p}
	case 7:
		p["t"] = l.value(r)
		next.setItem(id, func(it *item) { it.props["x"] = p["t"]; delete(it.props, "t") })
		return statement{"MATCH (n:N {i: $i}) SET n.x = $t REMOVE n.t", p}
	case 8:
		b, verb := r.IntN(len(itemLabels)), "SET"
		next.setItem(id, func(it *item) { it.labels ^= 1 << b })
		if it := next.items[id]; it != nil && it.labels&(1<<b) == 0 {
			verb = "REMOVE"
		}
		return statement{"MATCH (n:N {i: $i}) " + verb + " n:" + itemLabels[b], p}
	case 9:
		next.dropItem(id)
		return statement{"MATCH (n:N {i: $i}) DETACH DELETE n", p}
	case 10:
		p["w"], p["k"], p["s"] = me, integer(r.IntN(40)), l.text(r)
		if next.items[id] == nil {
			next.items[id] = &item{labels: labelD, props: params{"w": me, "i": p["i"], "k": p["k"]}}
		} else {
			next.setItem(id, func(it *item) { it.props["k"], it.props["s"] = p["k"], p["s"] })
		}
		return statement{"MERGE (n:N {i: $i}) ON CREATE SET n:D, n.w = $w, n.k = $k ON MATCH SET n.k = $k, n.s = $s", p}
	case 11:
		p["u"] = w.unique()
		next.setItem(id, func(it *item) { it.props["u"] = p["u"] })
		return statement{"MATCH (n:N {i: $i}) SET n.u = $u", p}
	default:
		lo := w.id*itemsOf + r.IntN(200)
		for i := lo; i < lo+4; i++ {
			next.dropItem(i)
		}
		return statement{"MATCH (n:N) WHERE n.i >= $a AND n.i < $b DETACH DELETE n", params{"a": integer(lo), "b": integer(lo + 4)}}
	}
}

// onLinks draws a statement on relationships and hubs.
func (w *writer) onLinks(l *load, next *state) statement {
	r, me := w.r, integer(w.id)
	id, h, k := w.anItem(next), r.IntN(hubs), integer(r.IntN(30))
	there := next.items[id] != nil
	p := params{"i": integer(id), "h": integer(h), "w": me, "u": k}
	fresh := func(n int) int { // the first of n new ids
		first := w.link + 1
		w.link += n
		p["rid"] = integer(first)
		return first
	}
	switch r.IntN(11) {
	case 0, 1, 2:
		typ, v, rid := testfw.Pick(r, []string{"R", "S"}), l.value(r), fresh(1)
		p["v"] = v
		if there {
			next.links[rid] = &link{typ, id, -1 - h, params{"w": me, "rid": p["rid"], "u": k, "v": v}}
		}
		return statement{"MATCH (n:N {i: $i}) MATCH (h:H {h: $h}) CREATE (n)-[:" + typ + " {w: $w, rid: $rid, u: $u, v: $v}]->(h)", p}
	case 3:
		to, rid := w.anItem(next), fresh(1)
		if r.IntN(4) == 0 {
			to = id
		}
		p["j"] = integer(to)
		if there && next.items[to] != nil {
			next.links[rid] = &link{"R", id, to, params{"w": me, "rid": p["rid"], "u": k}}
		}
		return statement{"MATCH (n:N {i: $i}) MATCH (m:N {i: $j}) CREATE (n)-[:R {w: $w, rid: $rid, u: $u}]->(m)", p}
	case 4:
		rid, v := w.aLink(next), l.value(r)
		next.setLink(rid, func(x *link) { x.props["u"], x.props["v"] = k, v })
		return statement{"MATCH (:N)-[r {rid: $rid}]->() SET r.u = $u, r.v = $v", params{"rid": integer(rid), "u": k, "v": v}}
	case 5:
		rid := w.aLink(next)
		delete(next.links, rid)
		return statement{"MATCH (:N)-[r {rid: $rid}]->() DELETE r", params{"rid": integer(rid)}}
	case 6:
		if len(next.links) > maxLinks {
			maps.DeleteFunc(next.links, func(_ int, x *link) bool { return x.from == id })
			return statement{"MATCH (n:N {i: $i})-[r]->() DELETE r", p}
		}
		n := testfw.IntBetween(r, 20, 300) // some of these make the type dense
		first := fresh(n)
		p["n"] = integer(n)
		for x := 0; there && x < n; x++ {
			next.links[first+x] = &link{"R", id, -1 - h, params{"w": me, "rid": integer(first + x), "u": integer(x % 30)}}
		}
		return statement{"MATCH (n:N {i: $i}) MATCH (h:H {h: $h}) UNWIND range(0, $n - 1) AS x CREATE (n)-[:R {w: $w, rid: $rid + x, u: x % 30}]->(h)", p}
	case 7, 8:
		next.inc[h]++
		return statement{"MATCH (h:H {h: $h}) SET h.c = h.c + 1", p}
	case 9:
		first := fresh(3)
		if there {
			next.inc[h]++
			for x := range 3 {
				next.links[first+x] = &link{"S", id, -1 - h, params{"w": me, "rid": integer(first + x)}}
			}
			next.setItem(id, func(it *item) { it.props["f"] = integer(first + 2) })
		}
		return statement{"MATCH (n:N {i: $i}) MATCH (h:H {h: $h}) SET h.c = h.c + 1 FOREACH (x IN [0, 1, 2] | CREATE (n)-[:S {w: $w, rid: $rid + x}]->(h) SET n.f = $rid + 2)", p}
	default:
		rid, found := fresh(1), false
		for have, x := range next.links {
			if x.typ == "M" && x.from == id && x.to == -1-h {
				found = true
				next.setLink(have, func(x *link) { x.props["u"] = k })
			}
		}
		if there && !found {
			next.links[rid] = &link{"M", id, -1 - h, params{"w": me, "rid": p["rid"], "u": k}}
		}
		return statement{"MATCH (n:N {i: $i}) MATCH (h:H {h: $h}) MERGE (n)-[r:M]->(h) ON CREATE SET r.w = $w, r.rid = $rid, r.u = $u ON MATCH SET r.u = $u", p}
	}
}

// schemaChanges come and go beside the writers. Only the UNIQUE constraint on u can meet data
// that violates it.
var schemaChanges = [...]string{
	"CREATE INDEX nk IF NOT EXISTS FOR (n:D) ON (n.k)", "DROP INDEX nk IF EXISTS",
	"CREATE INDEX nb IF NOT EXISTS FOR (n:D) ON (n.k) OPTIONS {indexType: 'bsi'}", "DROP INDEX nb IF EXISTS",
	"CREATE INDEX ns IF NOT EXISTS FOR (n:D) ON (n.s) OPTIONS {indexType: 'btree'}", "DROP INDEX ns IF EXISTS",
	"CREATE INDEX nt IF NOT EXISTS FOR (n:N) ON (n.t)", "DROP INDEX nt IF EXISTS",
	"CREATE INDEX ni IF NOT EXISTS FOR (n:N) ON (n.i)", "DROP INDEX ni IF EXISTS",
	"CREATE INDEX ru IF NOT EXISTS FOR ()-[r:R]-() ON (r.u)", "DROP INDEX ru IF EXISTS",
	"CREATE INDEX rv IF NOT EXISTS FOR ()-[r:S]-() ON (r.v) OPTIONS {indexType: 'btree'}", "DROP INDEX rv IF EXISTS",
	uniqueU, "DROP CONSTRAINT cu IF EXISTS",
	"CREATE CONSTRAINT ci IF NOT EXISTS FOR (n:N) REQUIRE n.i IS UNIQUE", "DROP CONSTRAINT ci IF EXISTS",
	"CREATE CONSTRAINT cw IF NOT EXISTS FOR (n:N) REQUIRE n.w IS NOT NULL", "DROP CONSTRAINT cw IF EXISTS",
}

const uniqueU = "CREATE CONSTRAINT cu IF NOT EXISTS FOR (n:D) REQUIRE n.u IS UNIQUE"

// changeSchema runs one schema statement.
func (l *load) changeSchema(eng *cypher.Engine, r *rand.Rand) {
	q := schemaChanges[r.IntN(len(schemaChanges))]
	_, err := rows(auto(l.ctx, eng), q, nil)
	switch {
	case err == nil, l.crashed.Load(), errors.Is(err, errCut), l.refusal(err), q == uniqueU && errors.Is(err, exec.ErrConstraintViolation):
	case errors.Is(err, store.ErrStoreUnavailable) && l.mayStop.Load():
	default:
		l.fail("%s: %w", q, err)
	}
}

// readSnapshot reads everything twice in one read transaction: both times the same, and one
// instant of the histories.
func (l *load) readSnapshot(eng *cypher.Engine, r *rand.Rand) error {
	from := make([]int, len(l.writers))
	for i, w := range l.writers {
		// An engine without a session may start a little below the last acknowledged commit.
		acked, _ := w.hist.bounds()
		from[i] = acked - readBack
	}
	tx, err := eng.BeginReadTx(l.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a read transaction has nothing to lose
	to := make([]int, len(l.writers))
	hs := make([]*history, len(l.writers))
	for i, w := range l.writers {
		_, to[i] = w.hist.bounds()
		hs[i] = &w.hist
	}
	a, err := view(tx.Exec, len(l.writers))
	if err != nil {
		return err
	}
	if _, err := choose(hs, from, to, a); err != nil {
		return fmt.Errorf("a snapshot: %w", err)
	}
	time.Sleep(time.Duration(r.IntN(20)) * time.Millisecond)
	b, err := view(tx.Exec, len(l.writers))
	if err != nil {
		return err
	}
	if a.hubs != b.hubs || !slices.Equal(a.content, b.content) {
		return errors.New("a snapshot reads something else the second time")
	}
	if err := indexesAgree(tx.Exec, r, 1); err != nil {
		return err
	}
	l.snapshots.Add(1)
	return nil
}

// tolerates reports whether a read may fail with err in the environment of the load.
func (l *load) tolerates(err error) bool {
	return l.crashed.Load() || errors.Is(err, errCut) || l.refusal(err) || l.mayStop.Load() && errors.Is(err, store.ErrStoreUnavailable)
}

// start runs the load on two engines over one store; wait returns when every goroutine has
// ended, which ending() makes them do.
func (l *load) start(env *testfw.Env, a, b *cypher.Engine) (wait func()) {
	var wg sync.WaitGroup
	for i, w := range l.writers {
		eng := a
		if i%2 == 1 {
			eng = b
		}
		wg.Go(func() { w.run(l, eng) })
	}
	schema, reader := env.Fork(), env.Fork()
	wg.Go(func() {
		for !l.ending() {
			l.changeSchema(a, schema)
			time.Sleep(time.Duration(schema.IntN(8)) * time.Millisecond)
		}
	})
	wg.Go(func() {
		for !l.ending() {
			if err := l.readSnapshot(b, reader); err != nil && !l.tolerates(err) {
				l.fail("%w", err)
			}
			time.Sleep(time.Duration(reader.IntN(120)) * time.Millisecond)
		}
	})
	return wg.Wait
}

// verify compares the store with the histories and settles the commits that were unknown. from
// and to bound the states, as for a backup; nil means the last acknowledged state and those
// after it.
func (l *load) verify(eng *cypher.Engine, r *rand.Rand, from, to []int) error {
	tx, err := eng.BeginReadTx(l.ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a read transaction has nothing to lose
	s, err := view(tx.Exec, len(l.writers))
	if err != nil {
		return err
	}
	now := from == nil
	if now {
		from, to = l.bounds()
	}
	hs := make([]*history, len(l.writers))
	for i, w := range l.writers {
		hs[i] = &w.hist
	}
	chosen, err := choose(hs, from, to, s)
	if err != nil {
		return err
	}
	if now {
		for i, w := range l.writers {
			w.hist.settle(chosen[i])
			w.lost.Store(false)
		}
	}
	return errors.Join(indexesAgree(tx.Exec, r, byLayer(2, 8, 8)), uniqueHolds(tx.Exec))
}

func (l *load) bounds() (acked, end []int) {
	for _, w := range l.writers {
		a, e := w.hist.bounds()
		acked, end = append(acked, a), append(end, e)
	}
	return acked, end
}

// indexed are the reads that an index may serve: the pattern, the value and the identity.
var indexed = [...]struct{ pattern, value, id string }{
	{"(n:D)", "n.k", "n.i"}, {"(n:D)", "n.s", "n.i"}, {"(n:D)", "n.u", "n.i"}, {"(n:N)", "n.t", "n.i"}, {"(n:N)", "n.i", "n.i"},
	{"(:N)-[n:R]->()", "n.u", "n.rid"}, {"(:N)-[n:S]->()", "n.v", "n.rid"},
}

// indexesAgree compares reads that an index may serve with reads of the same snapshot that
// none can, for some values each.
func indexesAgree(run runner, r *rand.Rand, values int) error {
	for _, x := range indexed {
		vs, err := rows(run, "MATCH "+x.pattern+" WHERE "+x.value+" IS NOT NULL RETURN DISTINCT ["+x.value+"][0]", nil)
		if err != nil {
			return err
		}
		testfw.Shuffle(r, vs)
		vs = append(vs[:min(len(vs), values)], []expr.Value{integer(5)}, []expr.Value{expr.StringValue("p")})
		for _, v := range vs {
			ops := []string{"="}
			switch v[0].(type) {
			case expr.IntegerValue, expr.FloatValue, expr.StringValue:
				ops = append(ops, "<", ">=")
			}
			for _, op := range ops {
				p := params{"v": v[0]}
				fast, err := rows(run, "MATCH "+strings.Replace(x.pattern, "(:N)-", "()-", 1)+" WHERE "+x.value+" "+op+" $v RETURN "+x.id+", "+x.value, p)
				if err != nil {
					return err
				}
				slow, err := rows(run, "MATCH "+x.pattern+" WHERE ["+x.value+"][0] "+op+" $v RETURN "+x.id+", "+x.value, p)
				if err != nil {
					return err
				}
				if d, n := difference(strings.Join(sortedRows(slow), "\n"), strings.Join(sortedRows(fast), "\n"), 12); n > 0 {
					return fmt.Errorf("%s with %s %s %s: a read by an index differs from the scan:\n%s", x.pattern, x.value, op, clip(canon(v[0])), d)
				}
			}
		}
	}
	return nil
}

// uniqueHolds checks the UNIQUE constraints in force by scans.
func uniqueHolds(run runner) error {
	cs, err := rows(run, "SHOW CONSTRAINTS", nil)
	if err != nil {
		return err
	}
	for _, c := range cs {
		var q string
		switch toText(c[0]) {
		case "cu":
			q = "MATCH (n:D) WITH [n.u][0] AS v, count(*) AS c WHERE c > 1 AND v IS NOT NULL RETURN v, c"
		case "ci":
			q = "MATCH (n:N) WITH [n.i][0] AS v, count(*) AS c WHERE c > 1 RETURN v, c"
		default:
			continue
		}
		twice, err := rows(run, q, nil)
		if err != nil {
			return err
		}
		if len(twice) > 0 {
			return fmt.Errorf("constraint %s is in force, and values are held more than once: %v", toText(c[0]), sortedRows(twice))
		}
	}
	return nil
}
