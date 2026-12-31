package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

// absent4164 is the value of a node that is not there.
const absent4164 = int64(-1)

// writer4164 owns the nodes whose id it was given, and knows for each the values it may have after a crash: one
// when the last write was answered, two when its fate is unknown.
type writer4164 struct {
	may  map[int64][]int64
	next int64 // the next value, of this writer alone
	step int64
	ids  []int64
	acks int
	err  error // what ended it, if not the number of its writes
}

func (w *writer4164) run(ctx context.Context, r *rand.Rand, e *cypher.Engine, unique bool, stop, crashed *atomic.Bool) {
	value := func() int64 {
		if w.next += w.step; unique {
			return w.next
		}
		return r.Int64N(20)
	}
	for range 2000 {
		if stop.Load() {
			return
		}
		want := map[int64]int64{}
		var q string
		i := w.ids[r.IntN(len(w.ids))]
		j := w.ids[r.IntN(len(w.ids))]
		a, b := w.may[i][0], w.may[j][0]
		switch k := r.IntN(8); {
		case a == absent4164:
			want[i] = value()
			q = fmt.Sprintf("CREATE (:R {id: %d, p: %d})", i, want[i])
		case k == 0:
			want[i] = absent4164
			q = fmt.Sprintf("MATCH (n:R {id: %d}) DELETE n", i)
		case k < 3 && i != j && b != absent4164: // the two exchange their values
			want[i], want[j] = b, a
			q = fmt.Sprintf("MATCH (x:R {id: %d}), (y:R {id: %d}) SET x.p = null SET y.p = %d SET x.p = %d", i, j, a, b)
		default:
			want[i] = value()
			q = fmt.Sprintf("MATCH (n:R {id: %d}) SET n.p = %d", i, want[i])
		}
		err := sfRun(ctx, e, q)
		fate := sfFate(err)
		if crashed.Load() {
			// A host without power tells nobody anything. The simulated process lives on, and an
			// fsync that the crash cut can return nil there.
			fate = "unknown"
		}
		switch fate {
		case "nil", "committed":
			for id, v := range want {
				w.may[id] = []int64{v}
			}
			w.acks++
		case "unknown":
			for id, v := range want {
				w.may[id] = append(w.may[id], v)
			}
		}
		if fate == "unknown" || err != nil && (fate == "committed" || w.acks > 0 && r.IntN(4) == 0 && !errors.Is(err, pagecache.ErrCacheExhausted)) {
			w.err = err
			return
		}
	}
}

// ints4164 runs q and returns its rows of integers.
func ints4164(t *testing.T, e *cypher.Engine, q string, params map[string]expr.Value) [][]int64 {
	t.Helper()
	res, err := e.Run(t.Context(), q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	var rows [][]int64
	cols := res.Columns()
	for res.Next() {
		row := make([]int64, len(cols))
		for i, c := range cols {
			v, ok := res.Record()[c].(expr.IntegerValue)
			if !ok {
				t.Fatalf("%s: %v", q, res.Record())
			}
			row[i] = int64(v)
		}
		rows = append(rows, row)
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return rows
}

// tally4164 says what the rounds have met.
type tally4164 struct{ rounds, acked, refused, online, dropped, full, during, noFrame int }

// round4164 creates an index or a UNIQUE constraint beside writers. At a drawn moment the host loses power, or
// the disk is full, and with some draws the page cache is too small for the work. The store opens again, and has
// every write that was answered; a definition that was answered is in force; and one that is in force lacks nothing.
func round4164(t *testing.T, r *rand.Rand, sum *tally4164) {
	const dir = "/r/store"
	ctx := t.Context()
	d := simdisk.NewDisk(r.Uint64(), 0)
	if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
		t.Fatal(err)
	}
	unique, full := r.IntN(3) > 0, r.IntN(3) == 0
	opts := portDOptions()
	if r.IntN(3) == 0 {
		opts.PageCacheBytes = 1 << 20
	}
	var left atomic.Int64 // steps of commits until it happens
	var happened, crashed, building, during atomic.Bool
	happen := func(uint64, uint64) {
		if left.Load() <= 0 || left.Add(-1) != 0 {
			return
		}
		during.Store(building.Load())
		happened.Store(true)
		if !full {
			crashed.Store(true)
			d.CrashHost()
		}
	}
	open := func() (*store.Opened[string, float64], *cypher.Engine) {
		o, err := store.OpenPagedCtx(ctx, dir, opts, &paged.Options{FS: d.PageFS(), WALFS: d.WALFS(),
			CommitHooks: &commithold.Hooks{AfterDurable: happen, AfterPublish: happen}})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		return o, cypher.NewEngineWithOpened(o)
	}
	o, e := open()
	n := int64(20 + r.IntN(1200))
	if err := sfRun(ctx, e, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:R {id: i, p: i})", n-1)); err != nil {
		t.Fatal(err)
	}
	if err := sfRun(ctx, e, "CREATE INDEX id FOR (n:R) ON (n.id)"); err != nil {
		t.Fatal(err)
	}
	ws := make([]*writer4164, 3)
	for i := range ws {
		ws[i] = &writer4164{may: map[int64][]int64{}, next: 1_000_000 + int64(i), step: int64(len(ws))}
	}
	for id := range n + 30 {
		w := ws[id%int64(len(ws))]
		w.ids = append(w.ids, id)
		w.may[id] = []int64{id}
		if id >= n {
			w.may[id][0] = absent4164
		}
	}
	if full {
		d.SetCapacity(d.Bytes()+r.Int64N(600<<10), r.IntN(2) == 0)
		if r.IntN(2) == 0 { // and the power fails too
			full = false
		}
		sum.full++
	}
	runCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for _, w := range ws {
		wr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64())) //nolint:gosec // G404: drawn from the seed of the test
		wg.Go(func() { w.run(runCtx, wr, e, unique, &stop, &crashed) })
	}
	stmt := "CREATE INDEX x FOR (n:R) ON (n.p)"
	if unique {
		stmt = "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE"
	}
	time.Sleep(time.Duration(r.IntN(3000)) * time.Microsecond)
	building.Store(true)
	after := r.IntN(3) == 0 // it happens when the definition is in force
	if !after {
		left.Store(1 + r.Int64N(60))
	}
	cerr := sfRun(runCtx, e, stmt)
	building.Store(false)
	blind := crashed.Load() // nobody heard the answer
	if after {
		left.Store(1 + r.Int64N(60))
	}
	if !blind && cerr == nil && sfState(t, o, "x") != sfOnline {
		t.Errorf("UNTRUE success: state %q", sfState(t, o, "x"))
	}
	for end := time.Now().Add(time.Second); !happened.Load() && time.Now().Before(end) && o.Paged().Health() == nil; {
		time.Sleep(20 * time.Microsecond)
	}
	time.Sleep(time.Duration(r.IntN(500)) * time.Microsecond)
	stop.Store(true)
	wg.Wait()
	left.Store(0)
	if !full {
		crashed.Store(true)
		d.CrashHost()
	}
	_ = o.Close()
	d.SetCapacity(0, false)

	o, e = open()
	st := sfState(t, o, "x")
	what := fmt.Sprintf("unique %t, full %t, %d nodes, CREATE: %v, state %q", unique, full, n, cerr, st)
	sum.rounds++
	if during.Load() {
		sum.during++
	}
	switch fate := sfFate(cerr); {
	case st != "" && st != sfOnline:
		t.Errorf("a definition is left: %s", what)
	case fate == "nil" && !blind && st != sfOnline:
		t.Errorf("LOST definition: %s", what)
	case fate == "nothing" && !blind && st == sfOnline:
		t.Errorf("UNTRUE refusal: %s", what)
	case cerr != nil && st == "":
		sum.dropped++
	}
	byValue := nodes4164(t, e, ws, sum, what)
	if st == sfOnline {
		sum.online++
		complete4164(t, e, byValue, unique, what)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		t.Errorf("the check of the files: %v, %v: %s", rep, err, what)
	}
}

// nodes4164 compares the nodes with what the writers were answered, and returns the number of nodes with each value.
func nodes4164(t *testing.T, e *cypher.Engine, ws []*writer4164, sum *tally4164, what string) map[int64]int64 {
	t.Helper()
	have, byValue := map[int64]int64{}, map[int64]int64{}
	for _, row := range ints4164(t, e, "MATCH (n:R) RETURN n.id AS id, n.p AS p", nil) {
		if _, twice := have[row[0]]; twice {
			t.Errorf("DOUBLE node %d: %s", row[0], what)
		}
		have[row[0]] = row[1]
		byValue[row[1]]++
	}
	for _, w := range ws {
		sum.acked += w.acks
		if w.err != nil {
			sum.refused++
		}
		for id, may := range w.may {
			v, there := have[id]
			if !there {
				v = absent4164
			}
			if ok := v == may[0] || len(may) > 1 && v == may[1]; !ok {
				t.Errorf("WRONG node %d: %d, want one of %v (writer: %v): %s", id, v, may, w.err, what)
			}
		}
	}
	return byValue
}

// complete4164 compares the index in force with the scan byValue, the number of nodes with each value, and tries
// some values again when it is of a UNIQUE constraint. It takes 60 values, in the order of a map.
func complete4164(t *testing.T, e *cypher.Engine, byValue map[int64]int64, unique bool, what string) {
	t.Helper()
	again := 0
	for v, c := range byValue {
		if again >= 60 {
			break // the check of the files compares every entry
		}
		if got := ints4164(t, e, "MATCH (n:R) WHERE n.p = $v RETURN count(n) AS c", map[string]expr.Value{"v": expr.IntegerValue(v)})[0][0]; got != c {
			t.Errorf("LOST entry: the index finds %d nodes with %d, a scan %d: %s", got, v, c, what)
		}
		again++
		if unique && again <= 8 {
			if err := sfRun(t.Context(), e, fmt.Sprintf("CREATE (:R {id: -1, p: %d})", v)); err == nil {
				t.Errorf("LOST entry: a second node with %d is accepted: %s", v, what)
			}
		}
	}
}

// TestSchemaBuildCutBesideWriters_4164: see round4164.
func TestSchemaBuildCutBesideWriters_4164(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	n := 25
	if testfw.Layer() >= testfw.Soak {
		n = 1000
	}
	var sum tally4164
	for range n {
		round4164(t, env.Fork(), &sum)
		if t.Failed() {
			break
		}
	}
	t.Logf("%+v", sum)
}

// frames4164 creates an index or a UNIQUE constraint beside writers over data some six times as large as the page
// cache, while the data files take no writes for some milliseconds at a time: no frame can be freed, and the build and
// the writers are refused one. A CREATE that is refused leaves nothing, and is tried again; in the end every answer is
// true, in the running store and in the one that opens after a power failure.
func frames4164(t *testing.T, r *rand.Rand, sum *tally4164) {
	const dir, n = "/r/store", 1500
	ctx := t.Context()
	d := simdisk.NewDisk(r.Uint64(), 0)
	if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
		t.Fatal(err)
	}
	var noSpace atomic.Bool
	data := faultfs.NewController(faultfs.Config{Rand: rand.New(rand.NewPCG(r.Uint64(), r.Uint64()))}) //nolint:gosec // G404: drawn from the seed of the test
	data.FailOn(func(op faultfs.Op) error {
		if noSpace.Load() && op.Kind == faultfs.KindWrite {
			return &os.PathError{Op: "write", Path: op.Path, Err: syscall.ENOSPC}
		}
		return nil
	})
	opts := portDOptions()
	opts.PageCacheBytes = paged.MinPageCacheBytes
	open := func() (*store.Opened[string, float64], *cypher.Engine) {
		o, err := store.OpenPagedCtx(ctx, dir, opts, &paged.Options{FS: data.PageFS(d.PageFS()), WALFS: d.WALFS()})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		return o, cypher.NewEngineWithOpened(o)
	}
	o, e := open()
	for from := 0; from < n; from += 100 { // in parts, for one transaction needs frames too
		if err := sfRun(ctx, e, fmt.Sprintf("UNWIND range(%d, %d) AS i CREATE (:R {id: i, p: i, s: reduce(s = 'text', x IN range(1, 9) | s + s)})", from, from+99)); err != nil {
			t.Fatal(err)
		}
	}
	if err := sfRun(ctx, e, "CREATE INDEX id FOR (n:R) ON (n.id)"); err != nil {
		t.Fatal(err)
	}
	ws := make([]*writer4164, 3)
	for i := range ws {
		ws[i] = &writer4164{may: map[int64][]int64{}, next: 1_000_000 + int64(i), step: int64(len(ws))}
	}
	for id := range int64(n) {
		w := ws[id%int64(len(ws))]
		w.ids = append(w.ids, id)
		w.may[id] = []int64{id}
	}
	unique := r.IntN(2) == 0
	var stop, crashed atomic.Bool
	var wg sync.WaitGroup
	for _, w := range ws {
		wr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64())) //nolint:gosec // G404: drawn from the seed of the test
		wg.Go(func() { w.run(ctx, wr, e, unique, &stop, &crashed) })
	}
	exhausted := func() uint64 { return o.Paged().Components().Evictor.Stats().Exhausted }
	fr := rand.New(rand.NewPCG(r.Uint64(), r.Uint64())) //nolint:gosec // G404: drawn from the seed of the test
	wg.Go(func() {
		for range 8 { // then the space stays: the store recovers
			before := exhausted()
			noSpace.Store(true)
			for end := time.Now().Add(300 * time.Millisecond); exhausted() == before && time.Now().Before(end); {
				time.Sleep(50 * time.Microsecond)
			}
			time.Sleep(time.Duration(fr.IntN(3000)) * time.Microsecond)
			noSpace.Store(false)
			time.Sleep(time.Duration(fr.IntN(60_000)) * time.Microsecond)
		}
	})
	time.Sleep(time.Duration(r.IntN(300)) * time.Millisecond)
	stmt := "CREATE INDEX x FOR (n:R) ON (n.p)"
	if unique {
		stmt = "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE"
	}
	var cerr error
	for try := 0; try < 200; try++ {
		if cerr = sfRun(ctx, e, stmt); cerr == nil {
			break
		}
		sum.refused++
		// Refused for want of a frame, or on a slow host because the writers never let it through.
		if !errors.Is(cerr, pagecache.ErrCacheExhausted) && !errors.Is(cerr, mvcc.ErrWaitBudgetExceeded) {
			t.Errorf("CREATE: %v", cerr)
			break
		}
	}
	time.Sleep(20 * time.Millisecond) // writes beside the definition in force
	stop.Store(true)
	wg.Wait()
	noSpace.Store(false)
	sum.rounds++
	sum.noFrame += int(exhausted())
	what := fmt.Sprintf("unique %t, CREATE: %v", unique, cerr)
	for _, w := range ws {
		if w.err != nil {
			t.Errorf("a writer ended: %v", w.err)
		}
	}
	for _, w := range ws {
		sum.acked += w.acks
	}
	verify := func(when string) {
		st := sfState(t, o, "x")
		if (cerr == nil) != (st == sfOnline) || cerr != nil && st != "" {
			t.Errorf("%s: state %q: %s", when, st, what)
		}
		byValue := nodes4164(t, e, ws, new(tally4164), when+": "+what)
		if st == sfOnline {
			sum.online++
			complete4164(t, e, byValue, unique, when+": "+what)
		}
	}
	verify("running")
	d.CrashHost()
	_ = o.Close()
	o, e = open()
	verify("after a power failure")
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		t.Errorf("the check of the files: %v, %v: %s", rep, err, what)
	}
}

// TestSchemaBuildWithoutFrames_4164: see frames4164.
func TestSchemaBuildWithoutFrames_4164(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	n := 3
	if testfw.Layer() >= testfw.Soak {
		n = 100
	}
	var sum tally4164
	// More rounds when no frame was wanted yet: that takes a write beside the others at the right time.
	for i := 0; i < n || i < 5*n && sum.noFrame == 0; i++ {
		frames4164(t, env.Fork(), &sum)
		if t.Failed() {
			break
		}
	}
	t.Logf("%+v", sum)
	if sum.noFrame == 0 && !t.Failed() {
		t.Error("no frame was ever wanted: the test shows nothing")
	}
}
