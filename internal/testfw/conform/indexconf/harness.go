package indexconf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// Caps declares the optional contracts an implementation claims. A claimed
// contract the implementation does not satisfy fails the suite rather than
// being skipped, so a wrapper cannot hide one by accident.
type Caps struct {
	// Serializable claims index.Serializer: a round trip restores the
	// content, and a corrupted payload is refused with
	// index.ErrIndexCorrupted leaving the receiver in its previous state.
	Serializable bool
}

// subject describes one index kind to the generic contract tests. C is the
// brute-force content the model expects the index to hold.
type subject[S index.Subscriber, C any] struct {
	// fresh returns a new, empty index bound to w.
	fresh func(w *world) (S, error)
	// expect evaluates the content the index must hold over st.
	expect func(st *state) C
	// check compares every read of idx with want, drawing probes from r.
	check func(r *rand.Rand, idx S, want C) error
	// load backfills idx from st, as an index build scans a snapshot.
	load func(idx S, st *state) error
	// begin starts the build log of idx on m.
	begin func(m *index.Manager, w *world, idx S) *index.BuildLog
	kind  string
	// awaitsBuildLog, when set, names the open task of a known product defect
	// in the build-log replay; the build-log rows are then gated with
	// testfw.AwaitsFix (Lucene @AwaitsFix) until that task removes it.
	awaitsBuildLog string
	fam            family
	caps           Caps
	// stableBytes declares Serialize a function of the content alone, so
	// two indexes holding the same content serialise to the same bytes.
	stableBytes bool
}

// Workload sizes of the short layer, scaled by the testfw multiplier.
const (
	poolNodes   = 40
	maxTxOps    = 6
	maintainTxs = 60
	buildTxs    = 10
	concurTxs   = 40
	tailOps     = 8
)

// history keeps the last transactions applied, for failure messages.
type history struct{ lines []string }

func (h *history) add(ts uint64, tx []op) {
	parts := make([]string, len(tx))
	for i, o := range tx {
		parts[i] = o.String()
	}
	h.lines = append(h.lines, fmt.Sprintf("  commit %d: %s", ts, strings.Join(parts, "; ")))
	if len(h.lines) > tailOps {
		h.lines = h.lines[1:]
	}
}

func (h *history) String() string { return "last transactions:\n" + strings.Join(h.lines, "\n") }

// runContracts runs the contract tests every bound index shares.
func runContracts[S index.Subscriber, C any](t *testing.T, sub subject[S, C]) {
	t.Helper()
	t.Run("maintenance", func(t *testing.T) { testMaintenance(t, testfw.Begin(t), sub) })
	t.Run("build-log", func(t *testing.T) {
		env := testfw.Begin(t)
		if sub.awaitsBuildLog != "" {
			testfw.AwaitsFix(t, sub.awaitsBuildLog)
		}
		testBuildLog(t, env, sub)
	})
	t.Run("duplicate-registration", func(t *testing.T) { testDuplicate(t, testfw.Begin(t), sub) })
	t.Run("serializer", func(t *testing.T) {
		env := testfw.Begin(t)
		if !sub.caps.Serializable {
			if _, ok := any(newIndex(t, sub, newWorld())).(index.Serializer); ok {
				t.Logf("%s implements index.Serializer but Caps.Serializable is false; not checked", sub.kind)
			}
			return
		}
		testSerializer(t, env, sub)
	})
	t.Run("concurrent-readers", func(t *testing.T) { testConcurrent(t, testfw.Begin(t), sub) })
}

// newIndex builds an index through the factory, failing t on error.
func newIndex[S index.Subscriber, C any](t *testing.T, sub subject[S, C], w *world) S {
	t.Helper()
	idx, err := sub.fresh(w)
	if err != nil {
		t.Fatalf("indexconf: %s factory: %v", sub.kind, err)
	}
	return idx
}

// testMaintenance commits random transactions through the manager and
// compares the index with the brute-force content after every commit.
func testMaintenance[S index.Subscriber, C any](t *testing.T, env *testfw.Env, sub subject[S, C]) {
	r := env.Rand()
	w := newWorld()
	idx := newIndex(t, sub, w)
	if err := w.m.CreateIndex("subject", idx); err != nil {
		t.Fatalf("indexconf: CreateIndex: %v", err)
	}
	g := newGen(r, sub.fam, poolNodes)
	var h history
	for range testfw.AtLeast(r, maintainTxs) {
		tx, _ := g.tx(r, maxTxOps)
		ts := w.commit(tx)
		h.add(ts, tx)
		if err := sub.check(r, idx, sub.expect(w.st)); err != nil {
			t.Fatalf("indexconf: %s after commit %d: %v\n%s", sub.kind, ts, err, &h)
		}
	}
}

// testBuildLog builds an index from a snapshot while transactions commit,
// registers it through the build log, and requires it to equal both the
// brute-force content and an index built directly from the final state.
func testBuildLog[S index.Subscriber, C any](t *testing.T, env *testfw.Env, sub subject[S, C]) {
	r := env.Rand()
	w := newWorld()
	g := newGen(r, sub.fam, poolNodes)
	var h history
	for range buildTxs {
		tx, _ := g.tx(r, maxTxOps)
		h.add(w.commit(tx), tx)
	}
	idx := newIndex(t, sub, w)
	log := sub.begin(w.m, w, idx)
	defer w.m.AbandonBuild(log)
	snap := w.st.clone()
	// The commits must change what the index holds: an index that loses them would be
	// right otherwise, which some seeds gave (rmp #3922).
	atSnapshot := sub.expect(snap)
	for i := 0; i < buildTxs || reflect.DeepEqual(sub.expect(w.st), atSnapshot); i++ {
		if i == 100*buildTxs {
			t.Fatalf("indexconf: %s: %d commits left the content as it was; the test is vacuous", sub.kind, i)
		}
		tx, _ := g.tx(r, maxTxOps)
		h.add(w.commit(tx), tx)
	}
	if log.Len() == 0 {
		t.Fatalf("indexconf: %s: the build log recorded nothing over %d commits; the test is vacuous", sub.kind, buildTxs)
	}
	if err := sub.load(idx, snap); err != nil {
		t.Fatalf("indexconf: %s backfill: %v", sub.kind, err)
	}
	if err := w.m.FinishBuild(log, func(reg index.RegisterFunc) error { return reg("built", idx) }); err != nil {
		t.Fatalf("indexconf: FinishBuild: %v", err)
	}
	want := sub.expect(w.st)
	if err := sub.check(r, idx, want); err != nil {
		t.Fatalf("indexconf: %s after the build-log replay: %v\n(commits after the snapshot were lost or misapplied)\n%s", sub.kind, err, &h)
	}
	ref := newIndex(t, sub, w)
	if err := sub.load(ref, w.st); err != nil {
		t.Fatalf("indexconf: %s reference backfill: %v", sub.kind, err)
	}
	if err := sub.check(r, ref, want); err != nil {
		t.Fatalf("indexconf: %s backfilled from the final state: %v", sub.kind, err)
	}
	if sub.caps.Serializable && sub.stableBytes {
		a, b := serialize(t, idx), serialize(t, ref)
		if !bytes.Equal(a, b) {
			t.Fatalf("indexconf: %s: the replayed index serialises to %d bytes differing from the index built from the final state (%d bytes); the replay must rebuild an identical index", sub.kind, len(a), len(b))
		}
	}
	for range buildTxs {
		tx, _ := g.tx(r, maxTxOps)
		ts := w.commit(tx)
		h.add(ts, tx)
		if err := sub.check(r, idx, sub.expect(w.st)); err != nil {
			t.Fatalf("indexconf: %s registered by the build, after commit %d: %v\n%s", sub.kind, ts, err, &h)
		}
	}
}

// testDuplicate registers an index twice under one name, directly and
// through a build, and requires ErrIndexExists with the first registration
// intact and the second index never maintained.
func testDuplicate[S index.Subscriber, C any](t *testing.T, env *testfw.Env, sub subject[S, C]) {
	r := env.Rand()
	w := newWorld()
	first, second := newIndex(t, sub, w), newIndex(t, sub, w)
	if err := w.m.CreateIndex("dup", first); err != nil {
		t.Fatalf("indexconf: CreateIndex: %v", err)
	}
	if err := wantErr("second CreateIndex(\"dup\")", w.m.CreateIndex("dup", second), index.ErrIndexExists); err != nil {
		t.Fatalf("indexconf: %v", err)
	}
	log := w.m.BeginBuild(nil)
	err := w.m.FinishBuild(log, func(reg index.RegisterFunc) error { return reg("dup", second) })
	if err := wantErr("FinishBuild registering \"dup\" again", err, index.ErrIndexExists); err != nil {
		t.Fatalf("indexconf: %v", err)
	}
	if n, names := w.m.Count(), w.m.ListIndexes(); n != 1 || len(names) != 1 || names[0] != "dup" {
		t.Fatalf("indexconf: after the refused registrations Count = %d, ListIndexes = %v; want 1, [dup]", n, names)
	}
	g := newGen(r, sub.fam, poolNodes)
	for range buildTxs {
		tx, _ := g.tx(r, maxTxOps)
		w.commit(tx)
	}
	if err := sub.check(r, first, sub.expect(w.st)); err != nil {
		t.Fatalf("indexconf: %s: the first registration is no longer maintained: %v", sub.kind, err)
	}
	if err := sub.check(r, second, sub.expect(newState())); err != nil {
		t.Fatalf("indexconf: %s: the refused index received changes: %v", sub.kind, err)
	}
}

// wantErr reports an error unless err matches want under errors.Is.
func wantErr(what string, err, want error) error {
	if !errors.Is(err, want) {
		return fmt.Errorf("%s: error %s, want %w", what, errString(err), want)
	}
	return nil
}

// errString renders a possibly nil error for a message.
func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// serialize returns the serialised form of idx, failing t when it does not
// implement index.Serializer or the write fails.
func serialize(t *testing.T, idx any) []byte {
	t.Helper()
	s, ok := idx.(index.Serializer)
	if !ok {
		t.Fatalf("indexconf: %T claims Caps.Serializable but does not implement index.Serializer", idx)
	}
	var buf bytes.Buffer
	if err := s.Serialize(&buf); err != nil {
		t.Fatalf("indexconf: Serialize: %v", err)
	}
	return buf.Bytes()
}

// deserialize restores idx from b, failing t when idx does not implement
// index.Serializer.
func deserialize(t *testing.T, idx any, b []byte) error {
	t.Helper()
	s, ok := idx.(index.Serializer)
	if !ok {
		t.Fatalf("indexconf: %T claims Caps.Serializable but does not implement index.Serializer", idx)
	}
	return s.Deserialize(bytes.NewReader(b))
}

// testSerializer checks the round trip and the corruption contract: a
// receiver holding an older state refuses every corrupted form of a newer one
// with ErrIndexCorrupted and keeps its older state.
func testSerializer[S index.Subscriber, C any](t *testing.T, env *testfw.Env, sub subject[S, C]) {
	r := env.Rand()
	w := newWorld()
	idx := newIndex(t, sub, w)
	if err := w.m.CreateIndex("subject", idx); err != nil {
		t.Fatalf("indexconf: CreateIndex: %v", err)
	}
	g := newGen(r, sub.fam, poolNodes)
	commit := func() {
		for range buildTxs {
			tx, _ := g.tx(r, maxTxOps)
			w.commit(tx)
		}
	}
	commit()
	older, olderBytes := sub.expect(w.st), serialize(t, idx)
	commit()
	newer, newerBytes := sub.expect(w.st), serialize(t, idx)

	restored := newIndex(t, sub, w)
	if err := deserialize(t, restored, newerBytes); err != nil {
		t.Fatalf("indexconf: %s: Deserialize of a valid payload: %v", sub.kind, err)
	}
	if err := sub.check(r, restored, newer); err != nil {
		t.Fatalf("indexconf: %s after a Serialize/Deserialize round trip: %v", sub.kind, err)
	}
	if sub.stableBytes {
		if again := serialize(t, restored); !bytes.Equal(again, newerBytes) {
			t.Fatalf("indexconf: %s: a round trip changed the serialised form (%d bytes, was %d)", sub.kind, len(again), len(newerBytes))
		}
	}

	target := newIndex(t, sub, w)
	if err := deserialize(t, target, olderBytes); err != nil {
		t.Fatalf("indexconf: %s: Deserialize of the older payload: %v", sub.kind, err)
	}
	for i, bad := range corruptions(r, newerBytes) {
		err := deserialize(t, target, bad.b)
		if err := wantErr(fmt.Sprintf("Deserialize of corruption %d (%s)", i, bad.what), err, index.ErrIndexCorrupted); err != nil {
			t.Fatalf("indexconf: %s: %v", sub.kind, err)
		}
		if err := sub.check(r, target, older); err != nil {
			t.Fatalf("indexconf: %s: a refused Deserialize (%s) changed the receiver's state: %v", sub.kind, bad.what, err)
		}
	}
}

// corruption is one damaged serialised form.
type corruption struct {
	what string
	b    []byte
}

// corruptions returns an empty payload, two truncations and three single-byte
// flips of b, at random positions.
func corruptions(r *rand.Rand, b []byte) []corruption {
	out := make([]corruption, 0, 6)
	out = append(out, corruption{"empty payload", nil})
	for range 2 {
		n := r.IntN(len(b))
		out = append(out, corruption{fmt.Sprintf("truncated to %d of %d bytes", n, len(b)), b[:n]})
	}
	for range 3 {
		c := bytes.Clone(b)
		i := r.IntN(len(c))
		c[i] ^= byte(1) << r.UintN(8)
		out = append(out, corruption{fmt.Sprintf("byte %d of %d flipped", i, len(c)), c})
	}
	return out
}

// testConcurrent runs, at each published level, one writer committing a
// pre-planned sequence and level-1 readers comparing the index with the
// content of the snapshot they read at. A read counts when
// Manager.DescribesSnapshot proves the index described that snapshot; every
// reader makes one read after the writer finished, which is always proved.
// It then requires identical answers from concurrent readers at the final
// commit (stress.SameAsSerial).
func testConcurrent[S index.Subscriber, C any](t *testing.T, env *testfw.Env, sub subject[S, C]) {
	r := env.Rand()
	for _, level := range stress.Levels(env) {
		level = max(level, 2)
		g := newGen(r, sub.fam, poolNodes)
		txs := make([][]op, concurTxs)
		hist := make([]C, concurTxs+1)
		hist[0] = sub.expect(g.plan)
		for i := range txs {
			txs[i], _ = g.tx(r, maxTxOps)
			hist[i+1] = sub.expect(g.plan)
		}
		w := newWorld()
		idx := newIndex(t, sub, w)
		if err := w.m.CreateIndex("subject", idx); err != nil {
			t.Fatalf("indexconf: CreateIndex: %v", err)
		}
		var done atomic.Bool
		var verified atomic.Int64
		stress.Run(t, env, stress.Config{
			Levels: []int{level},
			Workers: []stress.Worker{func(_ context.Context, gr *stress.Goroutine) error {
				if gr.Index == 0 {
					defer done.Store(true)
					for _, tx := range txs {
						if gr.Stopped() {
							return nil
						}
						w.commit(tx)
						runtime.Gosched()
					}
					return nil
				}
				for !gr.Stopped() {
					fin := done.Load()
					s := w.frontier.Load()
					err := sub.check(gr.Rand, idx, hist[s])
					if w.m.DescribesSnapshot(s) {
						verified.Add(1)
						if err != nil {
							return fmt.Errorf("%s: reader %d at snapshot %d, proved described by Manager.DescribesSnapshot: %w", sub.kind, gr.Index, s, err)
						}
					}
					if fin {
						return nil
					}
				}
				return nil
			}},
		})
		if t.Failed() {
			return
		}
		if v := verified.Load(); v < int64(level-1) {
			t.Fatalf("indexconf: %s: %d proved reads at level %d, want at least %d", sub.kind, v, level, level-1)
		}
		final := hist[concurTxs]
		if err := sub.check(r, idx, final); err != nil {
			t.Fatalf("indexconf: %s at the final commit: %v", sub.kind, err)
		}
		stress.SameAsSerial(t, env, min(level, stress.MaxShortLevel), func(r *rand.Rand, _ int) string {
			if err := sub.check(r, idx, final); err != nil {
				return err.Error()
			}
			return ""
		}, func(a, b string) bool { return a == b })
	}
}
