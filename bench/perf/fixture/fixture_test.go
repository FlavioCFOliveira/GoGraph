package fixture

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

var specs = []Spec{
	{Generator: GenLDBC, Nodes: 300, Degree: 4, Seed: 11, Target: Store},
	{Generator: GenLDBCSNB, Nodes: 300, Degree: 4, Seed: 11, Target: Store},
	{Generator: GenRMAT, Nodes: 256, Degree: 4, Seed: 11, Target: Store},
	{Generator: GenErdosRenyi, Nodes: 200, Degree: 3, Seed: 11, Target: Store},
	{Generator: GenBarabasiAlbert, Nodes: 200, Degree: 3, Seed: 11, Target: Store},
}

func TestSameSeedBuildsIdenticalFixtures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, s := range specs {
		t.Run(s.Generator, func(t *testing.T) {
			t.Parallel()
			a, err := Build(ctx, t.TempDir(), s)
			if err != nil {
				t.Fatal(err)
			}
			b, err := Build(ctx, t.TempDir(), s)
			if err != nil {
				t.Fatal(err)
			}
			// Two builds hold the same logical content in the same set of
			// files. Their bytes differ: every paged store carries its own
			// random store id (pagefile.CreateOptions.StoreID), so layout is
			// controlled by copying one pristine build, never by rebuilding.
			if a.Logical == 0 || a.Logical != b.Logical || len(a.Files) == 0 || !slices.Equal(fileNames(a), fileNames(b)) {
				t.Fatalf("two builds differ:\n%+v\n%+v", a, b)
			}
			if a.PageSize < 1 {
				t.Fatalf("page size %d", a.PageSize)
			}
			other := s
			other.Seed++
			c, err := Build(ctx, t.TempDir(), other)
			if err != nil {
				t.Fatal(err)
			}
			if c.Logical == a.Logical {
				t.Fatalf("seed %d and %d share logical %016x", s.Seed, other.Seed, a.Logical)
			}
			// The memory target holds the same logical content.
			mem := s
			mem.Target = Memory
			f, err := Open(ctx, "", mem, OpenOptions{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := f.Close(); err != nil {
					t.Error(err)
				}
			})
			if f.Fingerprint().Logical != a.Logical || f.Dir() != "" || f.Opened() != nil {
				t.Fatalf("memory logical %016x, store %016x", f.Fingerprint().Logical, a.Logical)
			}
		})
	}
}

// fileNames returns the names of fp's files.
func fileNames(fp Fingerprint) []string {
	names := make([]string, len(fp.Files))
	for i, f := range fp.Files {
		names[i] = f.Name
	}
	return names
}

func TestCopiedFixtureReopensWithTheSameLogical(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	data := t.TempDir()
	s := specs[0]
	f, err := Open(ctx, data, s, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := f.Fingerprint().Logical
	if got, err := Logical(f.Graph()); err != nil || got != want {
		t.Fatalf("opened logical %016x (%v), want %016x", got, err, want)
	}
	if !strings.HasPrefix(f.Dir(), ProcDir(data)) {
		t.Fatalf("private copy %s outside %s", f.Dir(), ProcDir(data))
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Copy the private copy elsewhere and reopen that copy.
	moved := filepath.Join(t.TempDir(), "moved")
	if _, err := copyTree(f.Dir(), moved); err != nil {
		t.Fatal(err)
	}
	// store.OpenCtx selects the paged engine from the directory's format.
	o, err := store.OpenCtx(ctx, moved, StoreOptions(nil))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Logical(o.Graph())
	if cerr := o.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	if err != nil || got != want {
		t.Fatalf("moved copy logical %016x (%v), want %016x", got, err, want)
	}

	if err := f.Erase(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Erase left %s: %v", f.Dir(), err)
	}
	if _, err := os.Stat(filepath.Join(data, "fixtures", s.Key(), "store")); err != nil {
		t.Fatalf("Erase removed the pristine build: %v", err)
	}
	if err := Cleanup(data); err != nil {
		t.Fatal(err)
	}
}

func TestOpenRefusesATamperedOrMissingStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := specs[1]
	if _, err := Open(ctx, "", s, OpenOptions{}); !errors.Is(err, ErrNoDataDir) {
		t.Fatalf("Open without data.dir = %v, want ErrNoDataDir", err)
	}
	data := t.TempDir()
	fp, err := Build(ctx, data, s)
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(data, "fixtures", s.Key(), "store", filepath.FromSlash(fp.Files[0].Name))
	if err := os.WriteFile(victim, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, data, s, OpenOptions{}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("Open of a tampered build = %v, want ErrMismatch", err)
	}
	if entries, _ := os.ReadDir(ProcDir(data)); len(entries) != 0 {
		t.Fatalf("a failed open left %d private copies", len(entries))
	}
	if _, err := Open(ctx, data, Spec{Generator: GenRMAT, Nodes: 100, Degree: 1, Target: Store}, OpenOptions{}); !errors.Is(err, ErrSpec) {
		t.Fatalf("rmat with 100 nodes = %v, want ErrSpec", err)
	}
}

// annSink is a perf.Sink and perf.Annotator that keeps annotations.
type annSink struct {
	mu  sync.Mutex
	ann map[string]any
}

func (s *annSink) Emit(perf.Record) error { return nil }
func (s *annSink) ClearStats() error      { return nil }
func (s *annSink) Annotate(k string, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ann[k] = v
	return nil
}

// openTask is a fixture task as the benchmark families write one: Do opens
// the fixture (OpenRun) and registers it; the unmeasured Verify verifies it
// (VerifyRun) and returns its logical fingerprint as the digest. afterDo and
// afterVerify, when set, observe the fixture at the end of each phase.
type openTask struct {
	key         perf.StateKey[*Fixture]
	spec        Spec
	f           *Fixture
	afterDo     func(*Fixture)
	afterVerify func(*Fixture)
}

func (o *openTask) Setup(context.Context, *perf.RunContext) error { return nil }
func (o *openTask) Do(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	f, err := OpenRun(ctx, rc, o.spec)
	if err != nil {
		return perf.Result{}, err
	}
	if o.spec.Target == Store && f.Opened() == nil {
		return perf.Result{}, errors.New("store fixture without a store")
	}
	o.f = f
	if o.afterDo != nil {
		o.afterDo(f)
	}
	return perf.Result{Count: 1}, o.key.Put(rc, f)
}
func (o *openTask) Verify(_ context.Context, rc *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
	if err := VerifyRun(rc, o.f); err != nil {
		return 0, err
	}
	if o.afterVerify != nil {
		o.afterVerify(o.f)
	}
	return o.f.Fingerprint().Logical, nil
}
func (o *openTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

func (s *annSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ann)
}

// runOpenTask runs "OpenFixture ResetSystem(erase: true)" over data with o as
// the OpenFixture task and returns the run's error.
func runOpenTask(t *testing.T, data string, o *openTask, sink *annSink) error {
	t.Helper()
	reg := perf.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(&perf.TaskType{Name: "OpenFixture", Unit: "fixture", Fixture: true, New: func(perf.Params) (perf.Task, error) {
		return o, nil
	}}); err != nil {
		t.Fatal(err)
	}
	sc, err := script.Parse("f.bench", strings.NewReader("data.dir = "+data+"\n---\nOpenFixture ResetSystem(erase: true)\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := perf.Bind(sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	var e perf.Engine
	return e.Run(context.Background(), p, sink)
}

// TestFixtureRowVerifiesOutsideDo (rmp #3285): a fixture task's measured Do
// (OpenRun) neither computes the logical fingerprint nor annotates it; its
// unmeasured Verify (VerifyRun) does both, exactly once. For a memory fixture
// the fingerprint is still unset when Do returns; for a store fixture a
// recorded fingerprint that the content does not match passes Do and fails
// Verify. Before, OpenRun hashed the whole graph and annotated inside Do.
func TestFixtureRowVerifiesOutsideDo(t *testing.T) {
	t.Parallel()
	for _, target := range []Target{Memory, Store} {
		t.Run(map[Target]string{Memory: "memory", Store: "store"}[target], func(t *testing.T) {
			t.Parallel()
			s := Spec{Generator: GenLDBC, Nodes: 50, Degree: 2, Seed: 5, Target: target}
			want, err := Build(context.Background(), t.TempDir(), Spec{Generator: s.Generator, Nodes: s.Nodes, Degree: s.Degree, Seed: s.Seed, Target: Store})
			if err != nil {
				t.Fatal(err)
			}
			sink := &annSink{ann: map[string]any{}}
			var doAnn, verifyAnn int
			var doVerified, verifyVerified, doPending bool
			var doLogical uint64
			o := &openTask{key: perf.NewStateKey[*Fixture]("fixture"), spec: s,
				afterDo: func(f *Fixture) {
					doAnn, doVerified, doLogical, doPending = sink.count(), f.verified, f.Fingerprint().Logical, f.Fingerprint().Pending
				},
				afterVerify: func(f *Fixture) { verifyAnn, verifyVerified = sink.count(), f.verified },
			}
			data := t.TempDir()
			if err := runOpenTask(t, data, o, sink); err != nil {
				t.Fatal(err)
			}
			if doAnn != 0 || doVerified {
				t.Fatalf("inside Do: %d annotations, verified %v; want 0, false", doAnn, doVerified)
			}
			// The data directory is fresh, so a store fixture is built inside
			// Do: its logical fingerprint must still be pending there.
			if doLogical != 0 || (target == Store && !doPending) {
				t.Fatalf("inside Do: logical %016x, pending %v; want 0 and, for a first store build, pending", doLogical, doPending)
			}
			if target == Store {
				rec, err := readFingerprint(filepath.Join(data, "fixtures", s.Key()))
				if err != nil || rec.Pending || rec.Logical != want.Logical {
					t.Fatalf("recorded after Verify: %+v (%v), want logical %016x, not pending", rec, err, want.Logical)
				}
			}
			if verifyAnn != 1 || !verifyVerified {
				t.Fatalf("after Verify: %d annotations, verified %v; want 1, true", verifyAnn, verifyVerified)
			}
			fp, ok := sink.ann["fixture/"+s.Key()].(Fingerprint)
			if !ok || fp.Logical != want.Logical {
				t.Fatalf("annotated %+v, want logical %016x", sink.ann, want.Logical)
			}
		})
	}
	t.Run("store-mismatch", func(t *testing.T) {
		t.Parallel()
		data := t.TempDir()
		s := Spec{Generator: GenLDBC, Nodes: 50, Degree: 2, Seed: 6, Target: Store}
		fp, err := Build(context.Background(), data, s)
		if err != nil {
			t.Fatal(err)
		}
		fp.Logical++
		b, err := json.Marshal(fp)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(data, "fixtures", s.Key(), fingerprintFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
		sink := &annSink{ann: map[string]any{}}
		doRan := false
		o := &openTask{key: perf.NewStateKey[*Fixture]("fixture"), spec: s, afterDo: func(*Fixture) { doRan = true }}
		if err := runOpenTask(t, data, o, sink); !errors.Is(err, ErrMismatch) {
			t.Fatalf("run = %v, want ErrMismatch from Verify", err)
		}
		if !doRan || sink.count() != 0 {
			t.Fatalf("Do ran %v, %d annotations; want Do to succeed and no annotation", doRan, sink.count())
		}
		if err := Cleanup(data); err != nil {
			t.Fatal(err)
		}
	})
}

// TestOpenRunReadsPropertiesAndAnnotates drives OpenRun through the engine:
// data.dir and fsync.latency come from the script, the fingerprint reaches the
// sink, and ResetSystem(erase: true) erases the private copy.
func TestOpenRunReadsPropertiesAndAnnotates(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	reg := perf.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatal(err)
	}
	s := specs[0]
	var opened *openTask
	if err := reg.Register(&perf.TaskType{Name: "OpenFixture", Unit: "fixture", New: func(perf.Params) (perf.Task, error) {
		opened = &openTask{key: perf.NewStateKey[*Fixture]("fixture"), spec: s}
		return opened, nil
	}}); err != nil {
		t.Fatal(err)
	}
	src := "data.dir = " + data + "\nfsync.latency = true\nfsync.seed = 7\n---\nOpenFixture ResetSystem(erase: true)\n"
	sc, err := script.Parse("f.bench", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	p, err := perf.Bind(sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	sink := &annSink{ann: map[string]any{}}
	var e perf.Engine
	if err := e.Run(context.Background(), p, sink); err != nil {
		t.Fatal(err)
	}
	fp, ok := sink.ann["fixture/"+s.Key()].(Fingerprint)
	if !ok || fp.Logical == 0 || len(fp.Files) == 0 {
		t.Fatalf("annotations %v, want the fixture fingerprint", sink.ann)
	}
	if entries, err := os.ReadDir(ProcDir(data)); err != nil || len(entries) != 0 {
		t.Fatalf("ResetSystem(erase: true) left %d private copies (%v)", len(entries), err)
	}
	if err := Cleanup(data); err != nil {
		t.Fatal(err)
	}
	_ = opened
}
