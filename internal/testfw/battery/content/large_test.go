package content_test

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// parts is the number of writers of the ballast; item b belongs to part b % parts.
const parts = 2

// ballastText is the text of version v of ballast item b, 20 bytes to 40 kB.
func ballastText(b, v int) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d/%d", b, v) // a hash never fails
	s := h.Sum64()
	n := int(s % 9000)
	switch {
	case s%31 == 0:
		n = 40000
	case s%7 == 0:
		n = 10
	}
	return strings.Repeat(fmt.Sprintf("%016x-%d-%d.", s, b, v), n/20+1)
}

// ends is what a scan reads of a text: its length and both ends.
func ends(s string) string { return fmt.Sprint(len(s)) + s[:10] + s[len(s)-10:] }

// version says that from commit c of its part on an item has version v; 0 means deleted.
type version struct{ c, v int }

// part is the ballast of one writer. Its commits are numbered, and the store holds the number
// of the last one in the node (:C {b}).
type part struct {
	mu    sync.Mutex
	items map[int][]version
	acked int
}

func (p *part) at(b, c int) (v int) {
	for _, x := range p.items[b] {
		if x.c <= c {
			v = x.v
		}
	}
	return v
}

// ballast is the bulk of the store: (:BB {b, v, p})-[:Q {b, v}]->(:C) for every item.
type ballast struct {
	l     *load
	items int
	parts [parts]*part

	batches, refused, scans, revoked atomic.Int64
}

// write commits one batch of part p: the new version of each item, 0 to delete it.
func (x *ballast) write(ctx context.Context, eng *cypher.Engine, p int, batch map[int]int) {
	pt := x.parts[p]
	pt.mu.Lock()
	c := pt.acked + 1
	set, del := expr.ListValue{}, expr.ListValue{}
	for b, v := range batch {
		pt.items[b] = append(pt.items[b], version{c, v}) // a reader may see it before the commit returns
		if v == 0 {
			del = append(del, integer(b))
		} else {
			set = append(set, expr.MapValue{"b": integer(b), "v": integer(v), "p": expr.StringValue(ballastText(b, v))})
		}
	}
	pt.mu.Unlock()
	tx, err := eng.NewSession().BeginTx(ctx)
	if err == nil {
		for _, s := range []statement{
			{"MATCH (c:C {b: $b}) SET c.c = $c", params{"b": integer(p), "c": integer(c)}},
			{"UNWIND $l AS x MERGE (n:BB {b: x.b}) SET n.v = x.v, n.p = x.p WITH n, x OPTIONAL MATCH (n)-[r:Q]->() DELETE r WITH DISTINCT n, x MATCH (c:C {b: $b}) CREATE (n)-[:Q {b: x.b, v: x.v}]->(c)", params{"l": set, "b": integer(p)}},
			{"UNWIND $l AS b MATCH (n:BB {b: b}) DETACH DELETE n", params{"l": del}},
		} {
			if _, err = rows(tx.Exec, s.q, s.p); err != nil {
				break
			}
		}
		if err == nil {
			err = tx.Commit()
		} else {
			err = errors.Join(err, tx.Rollback())
		}
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	switch {
	case err == nil:
		pt.acked = c
		x.batches.Add(1)
	case x.l.refusal(err):
		x.refused.Add(1)
		for b := range batch {
			pt.items[b] = pt.items[b][:len(pt.items[b])-1]
		}
	default:
		x.l.fail("ballast: a batch of %d items: %w", len(batch), err)
	}
}

// scanAll reads the whole ballast in one snapshot, whatever the runner is.
const scanAll = `MATCH (c:C) RETURN 'c' AS a, c.b AS b, c.c AS c, '' AS d
UNION ALL MATCH (n:BB) RETURN 'n' AS a, n.b AS b, n.v AS c, toString(size(n.p)) + left(n.p, 10) + right(n.p, 10) AS d
UNION ALL MATCH ()-[r:Q]->() RETURN 'r' AS a, r.b AS b, r.v AS c, '' AS d`

// judge compares the rows of scanAll with the versions of the commits they name.
func (x *ballast) judge(rs [][]expr.Value) error {
	var at [parts]int
	items, links := map[int]int{}, map[int]int{}
	for _, r := range rs {
		b, v := toInt(r[1]), toInt(r[2])
		switch toText(r[0]) {
		case "c":
			at[b] = v
		case "r":
			if _, twice := links[b]; twice {
				return fmt.Errorf("ballast item %d has two relationships", b)
			}
			links[b] = v
		default:
			if _, twice := items[b]; twice {
				return fmt.Errorf("a scan shows ballast item %d twice", b)
			}
			items[b] = v
			if want, got := ends(ballastText(b, v)), toText(r[3]); got != want {
				return fmt.Errorf("ballast item %d, version %d: text %q, want %q", b, v, clip(got), want)
			}
		}
	}
	for p, pt := range x.parts {
		pt.mu.Lock()
		for b := range pt.items {
			if want := pt.at(b, at[p]); items[b] != want || links[b] != want {
				pt.mu.Unlock()
				return fmt.Errorf("ballast item %d at commit %d of part %d: version %d, its relationship %d, want %d", b, at[p], p, items[b], links[b], want)
			}
		}
		pt.mu.Unlock()
	}
	return nil
}

// batch draws the next batch of part p, now and then a large one.
func (x *ballast) batch(r *rand.Rand, p int) map[int]int {
	n := testfw.IntBetween(r, 1, 20)
	if r.IntN(15) == 0 {
		n = testfw.IntBetween(r, 200, 1100)
	}
	m := map[int]int{}
	for range n {
		b := r.IntN(x.items/parts)*parts + p
		m[b] = testfw.IntBetween(r, 1, 1<<30)
		if r.IntN(8) == 0 {
			m[b] = 0
		}
	}
	return m
}

// largeStats counts what a store of TestLargerThanCache went through.
type largeStats struct {
	pages                                     int64 // bytes of the data files at the end
	cache                                     int64 // the largest page cache a life had
	lives                                     int
	batches, refused, scans, revoked, commits int64
}

// TestLargerThanCache: the package documentation describes it.
func TestLargerThanCache(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	limits := []int64{3 << 20, testfw.Pick(r, []int64{16 << 20, 64 << 20})}
	if testfw.Layer() == testfw.Short {
		limits = limits[r.IntN(2):][:1]
	}
	for _, undoLimit := range limits {
		t.Run(fmt.Sprintf("undo=%dMiB", undoLimit>>20), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx, cancel := context.WithTimeout(context.Background(), 4*opTimeout)
			defer cancel()
			dur, items := byLayer(time.Second, 5*time.Minute, 20*time.Minute), byLayer(1000, 30_000, 30_000)
			st, err := large(ctx, env, filepath.Join(env.TempDir(), "store"), undoLimit, items, dur, noDefect)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%d lives, %d MiB of pages, caches up to %d KiB: %d batches, %d refused, %d scans, %d readers revoked, %d commits of the load",
				st.lives, st.pages>>20, st.cache>>10, st.batches, st.refused, st.scans, st.revoked, st.commits)
			if st.pages < 4*st.cache || st.scans == 0 || st.batches == 0 {
				t.Errorf("the store is not larger than its cache, or nothing was compared: %+v", st)
			}
		})
	}
}

// large loads a ballast and runs lives over it: batches, the load, and long readers, then a
// comparison, a close and a comparison after the open.
func large(ctx context.Context, env *testfw.Env, dir string, undoLimit int64, items int, dur time.Duration, d defect) (st largeStats, err error) {
	r := env.Rand()
	opts := &paged.Options{UndoSpaceLimit: undoLimit, MaxTxUndoBytes: undoLimit / 2, UndoRetentionBytes: undoLimit / 2, Streams: 16, CheckpointWALBytes: 8 << 20}
	cache := func() {
		opts.PageCacheBytes = testfw.Pick(r, []int64{64, 128, 256, 512}) * 16384
		st.cache = max(st.cache, opts.PageCacheBytes)
	}
	cache()
	g, err := newRig(env, dir, opts, false, d)
	if err != nil {
		return st, err
	}
	defer func() { _ = g.close(ctx) }() // after an error; closed already otherwise
	l := newLoad(ctx, env, 3)
	l.long = true
	x := &ballast{l: l, items: items}
	for p := range x.parts {
		x.parts[p] = &part{items: map[int][]version{}}
	}
	if err := g.open(ctx); err != nil {
		return st, fmt.Errorf("create: %w", err)
	}
	if err := x.fill(ctx, g, r); err != nil {
		return st, err
	}
	begin := time.Now()
	for time.Since(begin) < dur || st.lives == 0 {
		st.lives++
		if err := x.life(ctx, env, g, max(time.Second, dur/5)); err != nil {
			return st, fmt.Errorf("life %d: %w", st.lives, err)
		}
		for _, when := range []string{"before the close", "after the open"} {
			if when == "after the open" {
				if err := g.close(ctx); err != nil {
					return st, fmt.Errorf("close: %w", err)
				}
				cache()
				g.opts = *opts
				if err := g.open(ctx); err != nil {
					return st, fmt.Errorf("open: %w", err)
				}
			}
			if err := x.verify(ctx, g, r); err != nil {
				return st, fmt.Errorf("life %d, %s: %w", st.lives, when, err)
			}
		}
	}
	if err := g.close(ctx); err != nil {
		return st, fmt.Errorf("close: %w", err)
	}
	st.pages, err = pageBytes(dir)
	st.batches, st.refused, st.scans, st.revoked, st.commits = x.batches.Load(), x.refused.Load(), x.scans.Load(), x.revoked.Load(), l.commits.Load()
	return st, errors.Join(err, g.check(ctx))
}

func pageBytes(dir string) (n int64, err error) {
	files, err := filepath.Glob(filepath.Join(dir, "pages", "*"))
	for _, f := range files {
		fi, serr := statOS(f)
		if serr != nil {
			return n, serr
		}
		n += fi
	}
	return n, err
}

// fill creates the schema, the counters and version 1 of every ballast item.
func (x *ballast) fill(ctx context.Context, g *rig, r *rand.Rand) error {
	if err := prepare(ctx, g, x.l, r); err != nil {
		return err
	}
	eng := cypher.NewEngineWithOpened(g.o)
	for _, q := range []string{
		"CREATE (:C {b: 0, c: 0}), (:C {b: 1, c: 0})", "CREATE CONSTRAINT bb FOR (n:BB) REQUIRE n.b IS UNIQUE",
		"CREATE INDEX bv FOR (n:BB) ON (n.v)", "CREATE INDEX qv FOR ()-[r:Q]-() ON (r.v)",
	} {
		if _, err := rows(auto(ctx, eng), q, nil); err != nil {
			return errors.Join(fmt.Errorf("%s: %w", q, err), eng.Close())
		}
	}
	for from := 0; from < x.items; from += 40 {
		for p := range parts {
			m := map[int]int{}
			for b := from + p; b < from+40; b += parts {
				m[b] = 1
			}
			x.write(ctx, eng, p, m)
		}
	}
	return errors.Join(x.l.defect(), eng.Close())
}

// life runs everything at once for d.
func (x *ballast) life(ctx context.Context, env *testfw.Env, g *rig, d time.Duration) error {
	l := x.l
	l.crashed.Store(false)
	l.stop.Store(false)
	a, b := cypher.NewEngineWithOpened(g.o), cypher.NewEngineWithOpened(g.o)
	wait := l.start(env, a, b)
	var wg sync.WaitGroup
	for p := range parts {
		r := env.Fork()
		wg.Go(func() {
			for !l.ending() {
				x.write(ctx, a, p, x.batch(r, p))
			}
		})
	}
	short, long := env.Fork(), env.Fork()
	wg.Go(func() { // statements of their own, whose snapshots may be revoked
		for !l.ending() {
			x.scan(func(q string, p params) (*cypher.Result, error) { return a.Run(ctx, q, p) })
			time.Sleep(time.Duration(short.IntN(100)) * time.Millisecond)
		}
	})
	wg.Go(func() { // read transactions that stay open, which are never revoked
		for !l.ending() {
			tx, err := b.BeginReadTx(ctx)
			if err != nil {
				l.fail("begin a read transaction: %w", err)
				return
			}
			for range testfw.IntBetween(long, 1, 3) {
				x.scan(tx.Exec)
				time.Sleep(time.Duration(long.IntN(int(d.Milliseconds()/10)+1)) * time.Millisecond)
			}
			_ = tx.Rollback() // a read transaction has nothing to lose
			time.Sleep(time.Duration(long.IntN(200)) * time.Millisecond)
		}
	})
	for t0 := time.Now(); time.Since(t0) < d && !l.ending(); {
		time.Sleep(5 * time.Millisecond)
	}
	l.stop.Store(true)
	wait()
	wg.Wait()
	return errors.Join(l.defect(), a.Close(), b.Close())
}

func (x *ballast) scan(run runner) {
	rs, err := rows(run, scanAll, nil)
	switch {
	case err == nil:
		if err := x.judge(rs); err != nil {
			x.l.fail("a scan: %w", err)
		}
		x.scans.Add(1)
	case errors.Is(err, mvcc.ErrSnapshotTooOld):
		x.revoked.Add(1)
	case !x.l.refusal(err):
		x.l.fail("a scan: %w", err)
	}
}

// verify compares the ballast and the load at rest, and reads some versions by their indexes.
func (x *ballast) verify(ctx context.Context, g *rig, r *rand.Rand) error {
	eng := cypher.NewEngineWithOpened(g.o)
	run := auto(ctx, eng)
	rs, err := rows(run, scanAll, nil)
	if err == nil {
		err = x.judge(rs)
	}
	for _, row := range rs {
		if err == nil && toText(row[0]) == "c" && toInt(row[2]) != x.parts[toInt(row[1])].acked {
			err = fmt.Errorf("part %d of the ballast is at commit %d, acknowledged %d", toInt(row[1]), toInt(row[2]), x.parts[toInt(row[1])].acked)
		}
	}
	for i := 0; err == nil && i < 20; i++ {
		row := testfw.Pick(r, rs)
		if toText(row[0]) != "n" {
			continue
		}
		var found [][]expr.Value
		found, err = rows(run, "MATCH (n:BB {v: $v})-[r:Q {v: $v}]->(:C) WHERE n.b = $b RETURN n.p", params{"v": row[2], "b": row[1]})
		if err == nil && (len(found) != 1 || toText(found[0][0]) != ballastText(toInt(row[1]), toInt(row[2]))) {
			err = fmt.Errorf("ballast item %d, version %d: read by its version it is %d rows, or another text", toInt(row[1]), toInt(row[2]), len(found))
		}
	}
	if err == nil {
		err = x.l.verify(eng, r, nil, nil)
	}
	return errors.Join(err, eng.Close())
}
