package isolation_test

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// valKey is the property the replay workload reads and writes.
const valKey = "val"

// kv is one read or write of the replay workload.
type kv struct {
	key string
	val int64
}

// replayTx is one recorded transaction of the replay workload: a committed
// writer (ts is its commit timestamp, writes non-empty) or a read-only
// transaction (ts is its snapshot's start, writes empty).
type replayTx struct {
	ts     uint64
	reads  []kv
	writes []kv
}

// replayRun is the shared state of one level of the replay workload.
type replayRun struct {
	g    *graphT
	keys []string
	ids  map[string]uint64
	tok  *atomic.Int64
	out  [][]replayTx // goroutine i appends only to out[i]
}

// readVals reads valKey of picks through v.
func (p *replayRun) readVals(ctx context.Context, v *viewT, picks []string) ([]kv, error) {
	reads := make([]kv, 0, len(picks))
	for _, k := range picks {
		n, ok, err := readInt(ctx, v, p.ids[k], valKey)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("key %q has no %q property", k, valKey)
		}
		reads = append(reads, kv{k, n})
	}
	return reads, nil
}

// pick returns n random keys of p, repetitions allowed.
func (p *replayRun) pick(r *rand.Rand, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = p.keys[r.IntN(len(p.keys))]
	}
	return out
}

// step runs one transaction: 30 % read-only, otherwise a writer whose write
// set contains every key it read (so no anti-dependency stands alone and
// snapshot isolation equals serializability on this workload).
func (p *replayRun) step(ctx context.Context, r *rand.Rand) (replayTx, bool, error) {
	if r.IntN(10) < 3 {
		s := p.g.BeginRead()
		defer p.g.EndRead(s)
		v, err := snapView(p.g, s)
		if err != nil {
			return replayTx{}, false, err
		}
		reads, err := p.readVals(ctx, v, p.pick(r, testfw.IntBetween(r, 1, len(p.keys))))
		return replayTx{ts: s.StartTS(), reads: reads}, err == nil, err
	}
	tx, err := p.g.Begin(ctx)
	if err != nil {
		return replayTx{}, false, err
	}
	reads, err := p.readVals(ctx, tx.View(), p.pick(r, testfw.IntBetween(r, 1, min(3, len(p.keys)))))
	if err != nil {
		return replayTx{}, false, rollback(ctx, tx, err)
	}
	keys := make([]string, 0, len(reads)+2)
	for _, rd := range reads {
		keys = append(keys, rd.key)
	}
	keys = append(keys, p.pick(r, r.IntN(3))...)
	testfw.Shuffle(r, keys)
	writes := make([]kv, 0, len(keys))
	for _, k := range keys {
		w := kv{k, p.tok.Add(1)}
		if err := tx.SetNodeProperty(ctx, p.ids[k], valKey, value.Int64Value(w.val)); err != nil {
			if retryable(err) {
				return replayTx{}, false, rollback(ctx, tx, nil)
			}
			return replayTx{}, false, rollback(ctx, tx, err)
		}
		writes = append(writes, w)
	}
	ts, err := tx.CommitTS(ctx)
	if err != nil {
		if retryable(err) {
			return replayTx{}, false, nil
		}
		return replayTx{}, false, err
	}
	return replayTx{ts: ts, reads: reads, writes: writes}, true, p.g.AwaitVisible(ctx, ts)
}

// worker is the stress workload of one level.
func (p *replayRun) worker(ctx context.Context, gr *stress.Goroutine) error {
	for range gr.Ops {
		if stopping(ctx, gr) {
			return nil
		}
		rec, ok, err := p.step(ctx, gr.Rand)
		if err != nil {
			if stopping(ctx, gr) {
				return nil
			}
			return err
		}
		if ok {
			p.out[gr.Index] = append(p.out[gr.Index], rec)
		}
	}
	return nil
}

// TestSerialReplay is the TestStressIndexing2 analogue: a concurrent workload
// on which snapshot isolation equals serializability is replayed serially in
// commit-timestamp order into the reference model. Every writer's reads must
// equal the serial state just before it, every read-only transaction's reads
// the serial state at its snapshot, and the concurrent store must equal the
// replayed model (model.AssertEqual, and storetest's crash epilogue compares
// the recovered store with it again).
func TestSerialReplay(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env, storetest.WithModel())
		g, m := s.Graph(), s.Model()
		var tok atomic.Int64
		for _, level := range stress.Levels(env) {
			p := &replayRun{g: g, ids: map[string]uint64{}, tok: &tok, out: make([][]replayTx, level)}
			for i := range testfw.IntBetween(r, 4, 10) {
				p.keys = append(p.keys, fmt.Sprintf("l%d-k%d", level, i))
			}
			seedKeys(ctx, t, s, p)
			stress.Run(t, env, stress.Config{Workers: []stress.Worker{p.worker}, Ops: testfw.AtLeast(r, 48), Levels: []int{level}})
			writers, readers := replayCheck(t, s, p, level)
			if writers == 0 {
				t.Fatalf("level %d: no writer committed; the replay checks nothing", level)
			}
			t.Logf("level %d: replayed %d writers and %d read-only transactions", level, writers, readers)
		}
		snap := g.BeginRead()
		model.AssertEqual(ctx, t, m, m.Version(), g, snap)
		g.EndRead(snap)
		closeStore(ctx, t, s)
	})
}

// seedKeys creates p's keys in the engine and mirrors them into the model.
func seedKeys(ctx context.Context, t *testing.T, s *storetest.Store[string, int64], p *replayRun) {
	t.Helper()
	tx, err := p.g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mtx := s.Model().Begin()
	for _, k := range p.keys {
		props := prop(valKey, p.tok.Add(1))
		id, created, err := tx.CreateKeyedNode(ctx, k, nil, props)
		if err != nil || !created {
			mtx.Rollback()
			t.Fatal(rollback(ctx, tx, fmt.Errorf("create %q: created=%v: %w", k, created, err)))
		}
		if _, _, err := mtx.CreateKeyedNode(id, k, nil, props); err != nil {
			mtx.Rollback()
			t.Fatal(rollback(ctx, tx, err))
		}
		p.ids[k] = id
	}
	ts, err := tx.CommitTS(ctx)
	if err != nil {
		mtx.Rollback()
		t.Fatal(err)
	}
	s.Ack(mtx.Commit())
	if err := p.g.AwaitVisible(ctx, ts); err != nil {
		t.Fatal(err)
	}
}

// replayCheck replays p's committed writers into the model in commit order,
// checking every recorded read against the serial state, and returns the
// numbers of writers and read-only transactions replayed.
func replayCheck(t *testing.T, s *storetest.Store[string, int64], p *replayRun, level int) (writers, readers int) {
	t.Helper()
	m := s.Model()
	var all []replayTx
	for _, o := range p.out {
		all = append(all, o...)
	}
	// A writer at commit c precedes a read-only transaction that started at
	// c: the snapshot of start S holds every commit at or below S.
	slices.SortStableFunc(all, func(a, b replayTx) int {
		if c := cmp.Compare(a.ts, b.ts); c != 0 {
			return c
		}
		return cmp.Compare(len(b.writes), len(a.writes))
	})
	for i, rec := range all {
		view, _ := m.At(m.Version())
		for _, rd := range rec.reads {
			node, ok := view.Node(p.ids[rd.key])
			got, _ := node.Props[valKey].Int64()
			if !ok || got != rd.val {
				t.Fatalf("level %d: transaction %d (ts %d, writer=%t) read %s=%d, the serial state holds %d",
					level, i, rec.ts, len(rec.writes) > 0, rd.key, rd.val, got)
			}
		}
		if len(rec.writes) == 0 {
			readers++
			continue
		}
		mtx := m.Begin()
		for _, w := range rec.writes {
			if err := mtx.SetNodeProperty(p.ids[w.key], valKey, value.Int64Value(w.val)); err != nil {
				mtx.Rollback()
				t.Fatalf("level %d: replay write %s: %v", level, w.key, err)
			}
		}
		s.Ack(mtx.Commit())
		writers++
	}
	return writers, readers
}
