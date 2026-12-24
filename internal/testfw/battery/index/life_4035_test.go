package index_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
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
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// lifeValues is the number of values the nodes of one writer take, few so that a value is
// written again while it is there.
const lifeValues = 6

// lifeNode is a node of the model: its value, and that of its relationship to itself, -1 for none.
type lifeNode struct{ v, u int64 }

// lifeWriter changes nodes that only it touches, and knows what they must be.
type lifeWriter struct {
	r     *rand.Rand
	eng   *cypher.Engine
	g     *paged.Graph[string, float64]
	model map[int64]lifeNode
	id    int64
	next  int64 // the next unused node number
	reads *atomic.Int64
}

type lifeRun func(q string, params map[string]expr.Value) (*cypher.Result, error)

// text runs q and returns its rows, sorted.
func (run lifeRun) text(q string, params map[string]int64) ([]string, error) {
	ps := make(map[string]expr.Value, len(params))
	for k, v := range params {
		ps[k] = expr.IntegerValue(v)
	}
	res, err := run(q, ps)
	if err != nil {
		return nil, err
	}
	var out []string
	for res.Next() {
		parts := make([]string, len(res.Columns()))
		for i := range parts {
			parts[i] = res.ValueAt(i).String()
		}
		out = append(out, strings.Join(parts, " "))
	}
	slices.Sort(out)
	return out, errors.Join(res.Err(), res.Close())
}

// change runs one statement and does the same to m.
func (w *lifeWriter) change(run lifeRun, m map[int64]lifeNode) error {
	r := w.r
	keys := slices.Sorted(maps.Keys(m))
	p := map[string]int64{"v": w.id*1000 + r.Int64N(lifeValues), "to": w.id*1000 + r.Int64N(lifeValues), "w": w.id, "j": w.next, "i": -1}
	if len(keys) > 0 {
		p["i"] = keys[r.IntN(len(keys))]
	}
	i, v, was := p["i"], p["v"], m[p["i"]]
	var q string
	switch op := r.IntN(10); {
	case i < 0 || op == 0 && len(m) < 20:
		q = "CREATE (:X {w:$w, i:$j, v:$v})"
		m[w.next] = lifeNode{v, -1}
		w.next++
	case op == 1:
		q = "MATCH (n:X {w:$w, i:$i}) DETACH DELETE n"
		delete(m, i)
	case op == 2: // the second and the third row must find what the first one made
		q = "UNWIND [$v, $v, $v] AS v MERGE (n:X {v:v}) ON CREATE SET n.w = $w, n.i = $j"
		if !slices.ContainsFunc(slices.Collect(maps.Values(m)), func(n lifeNode) bool { return n.v == v }) {
			m[w.next] = lifeNode{v, -1}
			w.next++
		}
	case op == 3:
		q = "MATCH (n:X {w:$w, i:$i}) MERGE (n)-[r:R]->(n) SET r.u = $v"
		m[i] = lifeNode{was.v, v}
	case op == 4: // away and back
		q = "MATCH (n:X {w:$w, i:$i})-[r:R]->(n) WITH r, r.u AS u SET r.u = $v SET r.u = u"
	case op == 5: // away and back
		q = "MATCH (n:X {w:$w, i:$i}) REMOVE n:X SET n:X"
	case op == 6:
		q = "MATCH (n:X {v:$v}) SET n.v = $to"
		for j, n := range m {
			if n.v == v {
				m[j] = lifeNode{p["to"], n.u}
			}
		}
	default:
		q = "MATCH (n:X {w:$w, i:$i}) SET n.v = $v"
		m[i] = lifeNode{v, was.u}
	}
	if _, err := run.text(q, p); err != nil {
		return fmt.Errorf("%s %v: %w", q, p, err)
	}
	return nil
}

// compare reads the nodes by a value or a range and returns an error of kind errLife when
// they are not those of m.
func (w *lifeWriter) compare(run lifeRun, m map[int64]lifeNode) error {
	v := w.id*1000 + w.r.Int64N(lifeValues)
	hi := v + w.r.Int64N(3)
	k := w.r.IntN(4)
	q := []string{
		"MATCH (n:X {v:$v}) RETURN n.i, n.v",
		"MATCH (n:X) WHERE n.v >= $v AND n.v <= $hi RETURN n.i, n.v",
		"MATCH (n:X)-[r:R {u:$v}]->() RETURN n.i, n.v",
		"MATCH (n:X)-[r:R]->() WHERE r.u >= $v AND r.u <= $hi RETURN n.i, n.v",
	}[k]
	var want []string
	for i, n := range m {
		if [4]bool{n.v == v, n.v >= v && n.v <= hi, n.u == v, n.u >= v && n.u <= hi}[k] {
			want = append(want, fmt.Sprintf("%d %d", i, n.v))
		}
	}
	slices.Sort(want)
	got, err := run.text(q, map[string]int64{"v": v, "hi": hi})
	if err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	w.reads.Add(1)
	if !slices.Equal(got, want) {
		return fmt.Errorf("%w: %s with v = %d, hi = %d finds %v, want %v", errLife, q, v, hi, got, want)
	}
	return nil
}

var errLife = errors.New("wrong rows")

// step runs one transaction of one to six statements, reads after each of them, ends it
// either way, and reads again.
func (w *lifeWriter) step(ctx context.Context) error {
	m := maps.Clone(w.model)
	tx, err := w.eng.BeginTx(ctx)
	if err != nil {
		return err
	}
	run := lifeRun(func(q string, p map[string]expr.Value) (*cypher.Result, error) { return tx.Exec(q, p) })
	for range 1 + w.r.IntN(6) {
		if err = w.change(run, m); err == nil {
			err = w.compare(run, m)
		}
		if err != nil {
			break
		}
		if w.r.IntN(4) == 0 {
			time.Sleep(time.Duration(w.r.IntN(2000)) * time.Microsecond) // a build goes on meanwhile
		}
	}
	if err != nil || w.r.IntN(2) == 0 {
		if err := errors.Join(err, tx.Rollback()); err != nil {
			return err
		}
	} else if err := tx.Commit(); err != nil {
		return err
	} else {
		w.model = m
	}
	// The commit of this transaction may be published after one that is still being
	// written, and a snapshot taken before that does not see it.
	if err := w.g.AwaitVisible(ctx, w.g.Components().Clock.Allocated()); err != nil {
		return err
	}
	if err := w.compare(func(q string, p map[string]expr.Value) (*cypher.Result, error) { return w.eng.Run(ctx, q, p) }, w.model); err != nil {
		return fmt.Errorf("after the transaction: %w", err)
	}
	return nil
}

// TestIndexLife_4035: writers, each with nodes of its own and a model of them, read their
// writes by value inside and after their transactions, half of which roll back, while the
// indexes on those values are created and dropped without pause. Whatever a read finds by an
// index it must find without one: a build that relies on an entry of a transaction in flight
// loses it with the rollback. The close of the store checks the indexes against the records.
func TestIndexLife_4035(t *testing.T) {
	env := testfw.Begin(t)
	ctx, cancel := context.WithCancel(ctxFor(t))
	defer cancel()
	s := storetest.Open[string, float64](t, env)
	defer closeStore(ctx, t, s)
	eng := newEngine(t, env, s)
	steps := testfw.AtLeast(env.Rand(), 250)

	var (
		writers, ddl sync.WaitGroup
		reads, built atomic.Int64
		stop         = make(chan struct{})
	)
	for id := range 4 {
		w := &lifeWriter{r: env.Fork(), eng: eng, g: s.Graph(), model: map[int64]lifeNode{}, id: int64(id), reads: &reads}
		writers.Go(func() {
			for i := range steps {
				if ctx.Err() != nil {
					return
				}
				if err := w.step(ctx); err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
					t.Errorf("writer %d, transaction %d: %v", id, i, err)
					cancel()
					return
				}
			}
		})
	}
	for i, on := range []string{"(n:X) ON (n.v)", "()-[r:R]-() ON (r.u)"} {
		r := env.Fork()
		ddl.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := runTx(ctx, eng, fmt.Sprintf("CREATE INDEX life%d FOR %s", i, on)); err != nil {
					if ctx.Err() == nil {
						t.Error(err)
					}
					return
				}
				built.Add(1)
				time.Sleep(time.Duration(r.IntN(4000)) * time.Microsecond)
				if err := runTx(ctx, eng, fmt.Sprintf("DROP INDEX life%d", i)); err != nil {
					if ctx.Err() == nil {
						t.Error(err)
					}
					return
				}
			}
		})
	}
	writers.Wait()
	close(stop)
	ddl.Wait()
	t.Logf("%d reads beside %d builds", reads.Load(), built.Load())
	if !t.Failed() && (reads.Load() == 0 || built.Load() == 0) {
		t.Error("nothing was read beside a build")
	}
}
