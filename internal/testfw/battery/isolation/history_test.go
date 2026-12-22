package isolation_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/anomaly"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// histRound is one round of the history checker: a fresh key set over a shared
// store and the recorder of every transaction run on it.
type histRound struct {
	g    *graphT
	keys []string
	ids  map[string]uint64
	// ver mints version tokens; tx mints transaction ids. Both are shared by
	// every round of a test, so tokens and ids are unique per store.
	ver *atomic.Uint64
	tx  *atomic.Uint64
	rec *anomaly.Recorder
	// commits counts committed writers, aborts refused ones.
	commits, aborts atomic.Int64
}

// newRound creates keys in one recorded transaction: every key gets its first
// version token, so every later read has a writer in the history.
func newRound(ctx context.Context, g *graphT, keys []string, ver, tx *atomic.Uint64) (*histRound, error) {
	h := &histRound{g: g, keys: keys, ids: make(map[string]uint64, len(keys)), ver: ver, tx: tx, rec: &anomaly.Recorder{}}
	t, err := g.Begin(ctx)
	if err != nil {
		return nil, err
	}
	setup := anomaly.Txn{ID: anomaly.TxID(tx.Add(1)), Start: t.StartTS()}
	for _, k := range keys {
		tok := ver.Add(1)
		id, created, err := t.CreateKeyedNode(ctx, k, nil, prop(verKey, int64(tok)))
		if err != nil || !created {
			return nil, rollback(ctx, t, fmt.Errorf("create key %q: created=%v: %w", k, created, err))
		}
		h.ids[k] = id
		setup.Ops = append(setup.Ops, anomaly.Op{Kind: anomaly.Write, Key: k, Ver: anomaly.Version(tok)})
	}
	ts, err := t.CommitTS(ctx)
	if err != nil {
		return nil, fmt.Errorf("commit the round's keys: %w", err)
	}
	if err := g.AwaitVisible(ctx, ts); err != nil {
		return nil, err
	}
	setup.Commit = ts
	h.rec.Record(setup)
	return h, nil
}

// reader reads the version token of a key.
type reader func(ctx context.Context, key string) (uint64, error)

// readKeys reads picks in order through read and records them in ops; a key
// read twice must show the same version (snapshot stability).
func readKeys(ctx context.Context, read reader, picks []string, ops []anomaly.Op) ([]anomaly.Op, error) {
	seen := make(map[string]uint64, len(picks))
	for _, k := range picks {
		v, err := read(ctx, k)
		if err != nil {
			return ops, err
		}
		if prev, ok := seen[k]; ok && prev != v {
			return ops, fmt.Errorf("%w: key %q read as version %d, then %d, in one snapshot", errUnstable, k, prev, v)
		}
		seen[k] = v
		ops = append(ops, anomaly.Op{Kind: anomaly.Read, Key: k, Ver: anomaly.Version(v)})
	}
	return ops, nil
}

// errUnstable marks a snapshot whose repeated read changed.
var errUnstable = errors.New("snapshot unstable")

// viewReader reads keys through v.
func (h *histRound) viewReader(v *viewT) reader {
	return func(ctx context.Context, k string) (uint64, error) {
		n, ok, err := readInt(ctx, v, h.ids[k], verKey)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("key %q has no %q property", k, verKey)
		}
		return uint64(n), nil
	}
}

// newestReader is the detector row's broken reader: every read opens a fresh
// snapshot, so it returns the newest committed value instead of the
// transaction snapshot's.
func (h *histRound) newestReader() reader {
	return func(ctx context.Context, k string) (uint64, error) {
		s := h.g.BeginRead()
		defer h.g.EndRead(s)
		v, err := snapView(h.g, s)
		if err != nil {
			return 0, err
		}
		return h.viewReader(v)(ctx, k)
	}
}

// picks returns n random keys, repetitions allowed.
func (h *histRound) picks(r *rand.Rand, n int) []string {
	p := make([]string, n)
	for i := range p {
		p[i] = h.keys[r.IntN(len(h.keys))]
	}
	return p
}

// readOnly runs one read-only transaction on a snapshot of its own.
func (h *histRound) readOnly(ctx context.Context, r *rand.Rand, sh *anomaly.Shard) error {
	s := h.g.BeginRead()
	defer h.g.EndRead(s)
	v, err := snapView(h.g, s)
	if err != nil {
		return err
	}
	ops, err := readKeys(ctx, h.viewReader(v), h.picks(r, testfw.IntBetween(r, 1, 2*len(h.keys))), nil)
	if err != nil {
		return err
	}
	sh.Record(anomaly.Txn{ID: anomaly.TxID(h.tx.Add(1)), Start: s.StartTS(), Commit: s.StartTS(), Ops: ops})
	return nil
}

// readWrite runs one explicit transaction: reads, then writes of fresh version
// tokens (rarely two to one key, so an intermediate version exists), then a
// commit. A refusal by first-updater-wins rolls back and is recorded aborted.
func (h *histRound) readWrite(ctx context.Context, r *rand.Rand, sh *anomaly.Shard) error {
	tx, err := h.g.Begin(ctx)
	if err != nil {
		return err
	}
	rec := anomaly.Txn{ID: anomaly.TxID(h.tx.Add(1)), Start: tx.StartTS()}
	rec.Ops, err = readKeys(ctx, h.viewReader(tx.View()), h.picks(r, r.IntN(len(h.keys)+1)), nil)
	if err != nil {
		return rollback(ctx, tx, err)
	}
	writes := h.picks(r, testfw.IntBetween(r, 1, len(h.keys)))
	if testfw.Rarely(r) || r.IntN(10) == 0 {
		writes = append(writes, writes[0])
	}
	for _, k := range writes {
		tok := h.ver.Add(1)
		if err := tx.SetNodeProperty(ctx, h.ids[k], verKey, value.Int64Value(int64(tok))); err != nil {
			if retryable(err) {
				h.aborts.Add(1)
				rec.Aborted = true
				sh.Record(rec)
				return rollback(ctx, tx, nil)
			}
			return rollback(ctx, tx, fmt.Errorf("write %q: %w", k, err))
		}
		rec.Ops = append(rec.Ops, anomaly.Op{Kind: anomaly.Write, Key: k, Ver: anomaly.Version(tok)})
	}
	ts, err := tx.CommitTS(ctx)
	if err != nil {
		if retryable(err) {
			h.aborts.Add(1)
			rec.Aborted = true
			sh.Record(rec)
			return nil
		}
		return fmt.Errorf("commit: %w", err)
	}
	rec.Commit = ts
	sh.Record(rec)
	h.commits.Add(1)
	// D577: a client that needs its own commit visible to its next
	// transaction waits for it.
	return h.g.AwaitVisible(ctx, ts)
}

// worker is the stress workload: 30 % read-only transactions, 70 % read-write.
func (h *histRound) worker(ctx context.Context, gr *stress.Goroutine) error {
	sh := h.rec.Shard(gr.Ops)
	for range gr.Ops {
		if stopping(ctx, gr) {
			return nil
		}
		var err error
		if gr.Rand.IntN(10) < 3 {
			err = h.readOnly(ctx, gr.Rand, sh)
		} else {
			err = h.readWrite(ctx, gr.Rand, sh)
		}
		if err != nil {
			if stopping(ctx, gr) {
				return nil
			}
			return err
		}
	}
	return nil
}

// historyRounds is the number of rounds per level and historyOps the
// transactions of one round: small enough for the cycle search to stay
// exhaustive, large enough for concurrent overlap at level 8.
const (
	historyRounds = 3
	historyOps    = 36
)

// TestHistorySnapshotIsolation runs randomised concurrent histories at every
// level of the layer and requires each round's history to show no phenomenon
// snapshot isolation forbids (write skew is reported as permitted).
func TestHistorySnapshotIsolation(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env)
		g := s.Graph()
		var ver, txs atomic.Uint64
		var permitted, commits, aborts int64
		for _, level := range stress.Levels(env) {
			for round := range testfw.AtLeast(r, historyRounds) {
				n := testfw.IntBetween(r, 3, 8)
				keys := make([]string, n)
				for i := range keys {
					keys[i] = fmt.Sprintf("l%d-r%d-k%d", level, round, i)
				}
				h, err := newRound(ctx, g, keys, &ver, &txs)
				if err != nil {
					t.Fatalf("level %d round %d: %v", level, round, err)
				}
				stress.Run(t, env, stress.Config{Workers: []stress.Worker{h.worker}, Ops: testfw.AtLeast(r, historyOps), Levels: []int{level}})
				hist := h.rec.History()
				v, err := classify(&hist)
				if err != nil {
					t.Fatalf("level %d round %d: classify: %v", level, round, err)
				}
				failVerdict(t, env, fmt.Sprintf("level%d-round%d", level, round), &hist, v)
				permitted += int64(len(v.permitted))
				commits += h.commits.Load()
				aborts += h.aborts.Load()
				if h.commits.Load() == 0 {
					t.Fatalf("level %d round %d: no writer committed; the history checks nothing", level, round)
				}
			}
		}
		t.Logf("committed writers %d, refused %d, permitted write-skew cycles %d", commits, aborts, permitted)
		closeStore(ctx, t, s)
	})
}

// TestHistoryDetector is the detector row: a scripted interleaving in which a
// writer commits between two reads of one reader. Read through its snapshot
// the reader's history is clean; read through a reader that returns the newest
// committed value (a fresh snapshot per read) the checker reports a forbidden
// cycle and the repeated read reports an unstable snapshot.
func TestHistoryDetector(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	var ver, txs atomic.Uint64
	for round := range testfw.AtLeast(r, 4) {
		for _, newest := range []bool{false, true} {
			label := fmt.Sprintf("round%d-newest=%t", round, newest)
			n := testfw.IntBetween(r, 2, 6)
			keys := make([]string, n)
			for i := range keys {
				keys[i] = fmt.Sprintf("d%d-%t-k%d", round, newest, i)
			}
			h, err := newRound(ctx, g, keys, &ver, &txs)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			unstable := detectorScript(ctx, t, r, h, newest)
			hist := h.rec.History()
			v, err := classify(&hist)
			if err != nil {
				t.Fatalf("%s: classify: %v", label, err)
			}
			if !newest {
				failVerdict(t, env, label, &hist, v)
				if unstable {
					t.Errorf("%s: the snapshot reader saw an unstable snapshot", label)
				}
				continue
			}
			if len(v.violations) == 0 {
				t.Errorf("%s: the checker reported no violation for a reader that reads the newest committed value:\n%s", label, v.report)
			}
			if !unstable {
				t.Errorf("%s: the repeated read did not report an unstable snapshot", label)
			}
		}
	}
	closeStore(ctx, t, s)
}

// detectorScript runs the detector interleaving on the test goroutine: the
// reader reads the keys in a random order; before its second read a writer
// commits new versions of the first and last key read (and random others);
// more writers commit between later reads; finally the reader re-reads its
// first key. It records the reader and every writer, and reports whether the
// reader saw an unstable snapshot.
func detectorScript(ctx context.Context, t *testing.T, r *rand.Rand, h *histRound, newest bool) bool {
	t.Helper()
	order := append([]string(nil), h.keys...)
	testfw.Shuffle(r, order)
	s := h.g.BeginRead()
	defer h.g.EndRead(s)
	v, err := snapView(h.g, s)
	if err != nil {
		t.Fatal(err)
	}
	read := h.viewReader(v)
	if newest {
		read = h.newestReader()
	}
	sh := h.rec.Shard(len(order) + 2)
	rec := anomaly.Txn{ID: anomaly.TxID(h.tx.Add(1)), Start: s.StartTS(), Commit: s.StartTS()}
	write := func(keys ...string) {
		tx, err := h.g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w := anomaly.Txn{ID: anomaly.TxID(h.tx.Add(1)), Start: tx.StartTS()}
		for _, k := range keys {
			tok := h.ver.Add(1)
			if err := tx.SetNodeProperty(ctx, h.ids[k], verKey, value.Int64Value(int64(tok))); err != nil {
				t.Fatal(rollback(ctx, tx, err))
			}
			w.Ops = append(w.Ops, anomaly.Op{Kind: anomaly.Write, Key: k, Ver: anomaly.Version(tok)})
		}
		ts, err := tx.CommitTS(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.g.AwaitVisible(ctx, ts); err != nil {
			t.Fatal(err)
		}
		w.Commit = ts
		sh.Record(w)
	}
	for i, k := range order {
		switch {
		case i == 1:
			keys := []string{order[0], order[len(order)-1]}
			for _, o := range order[1 : len(order)-1] {
				if r.IntN(2) == 0 {
					keys = append(keys, o)
				}
			}
			write(keys...)
		case i > 1 && r.IntN(2) == 0:
			write(order[r.IntN(len(order))])
		}
		if rec.Ops, err = readKeys(ctx, read, []string{k}, rec.Ops); err != nil {
			t.Fatal(err)
		}
	}
	again, err := read(ctx, order[0]) // the repeated read of the first key
	if err != nil {
		t.Fatal(err)
	}
	sh.Record(rec)
	return again != uint64(rec.Ops[0].Ver)
}
