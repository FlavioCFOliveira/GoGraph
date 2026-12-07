package fixture

import (
	"context"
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
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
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
			if a.Logical == 0 || a.Logical != b.Logical || len(a.Files) == 0 || !slices.Equal(a.Files, b.Files) {
				t.Fatalf("two builds differ:\n%+v\n%+v", a, b)
			}
			if a.Shards < 1 {
				t.Fatalf("shards %d", a.Shards)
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
			if f.Fingerprint().Logical != a.Logical || f.Dir() != "" {
				t.Fatalf("memory logical %016x, store %016x", f.Fingerprint().Logical, a.Logical)
			}
		})
	}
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
	o, err := store.OpenCtx(ctx, moved, store.Options[string, float64]{Codec: txn.NewStringCodec()})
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

type openTask struct {
	key  perf.StateKey[*Fixture]
	spec Spec
}

func (o *openTask) Setup(context.Context, *perf.RunContext) error { return nil }
func (o *openTask) Do(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	f, err := OpenRun(ctx, rc, o.spec)
	if err != nil {
		return perf.Result{}, err
	}
	if f.Opened() == nil {
		return perf.Result{}, errors.New("store fixture without a store")
	}
	return perf.Result{Count: 1, Digest: f.Fingerprint().Logical}, o.key.Put(rc, f)
}
func (o *openTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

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
