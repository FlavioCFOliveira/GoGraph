package walconf_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/walconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// mutantEnv names the mutant a child process runs in TestHelperMutant.
const mutantEnv = "GOGRAPH_WALCONF_MUTANT"

// simTarget returns a simdisk target whose first incarnation's backend is
// wrapped by wrapFS and whose log reader by wrapLog (nil: unchanged).
func simTarget(env *testfw.Env, wrapFS func(faultfs.WALBackend) faultfs.WALBackend, wrapLog func(wal.LogFS) wal.LogFS) *walconf.Target {
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	var mk func(first bool) *walconf.Target
	mk = func(first bool) *walconf.Target {
		tg := &walconf.Target{FS: d.WALFS(), LogFS: d.LogFS(), Dir: "store"}
		if first && wrapFS != nil {
			tg.FS = wrapFS(tg.FS)
		}
		if wrapLog != nil {
			tg.LogFS = wrapLog(tg.LogFS)
		}
		tg.Crash = func() *walconf.Target {
			d.CrashHost()
			return mk(false)
		}
		return tg
	}
	return mk(true)
}

// halfLogFS returns only the first half of every segment file it opens.
type halfLogFS struct{ wal.LogFS }

func (h halfLogFS) Open(path string) (io.ReadCloser, error) {
	rc, err := h.LogFS.Open(path)
	if err != nil || !strings.HasSuffix(path, ".wal") {
		return rc, err
	}
	b, err := io.ReadAll(rc)
	if err := errors.Join(err, rc.Close()); err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader(string(b[:len(b)/2]))), nil
}

// lyingSync acknowledges every segment fsync without performing it.
func lyingSync(env *testfw.Env) func(faultfs.WALBackend) faultfs.WALBackend {
	return func(fs faultfs.WALBackend) faultfs.WALBackend {
		w := faultfs.NewWALFS(fs, faultfs.Config{Rand: env.Fork()})
		w.LieOnSync(func(p string) bool { return strings.HasSuffix(p, ".wal") })
		return w
	}
}

// mutants are deliberately broken backends; each must make the named row of
// the suite fail in a child process.
var mutants = map[string]struct {
	row     string
	factory walconf.Factory
	want    []string
}{
	"lying-sync/crash-prefix": {
		row:     "crash-prefix",
		factory: func(_ *testing.T, env *testfw.Env) *walconf.Target { return simTarget(env, lyingSync(env), nil) },
		want:    []string{"walconf: after crash=true"},
	},
	"lying-sync/group-commit": {
		row:     "group-commit",
		factory: func(_ *testing.T, env *testfw.Env) *walconf.Target { return simTarget(env, lyingSync(env), nil) },
		want:    []string{"acknowledged by SyncGroup", "is missing from the log"},
	},
	"half-reads/append-scan": {
		row: "append-scan",
		factory: func(_ *testing.T, env *testfw.Env) *walconf.Target {
			return simTarget(env, nil, func(l wal.LogFS) wal.LogFS { return halfLogFS{l} })
		},
		want: []string{"walconf: the log"},
	},
}

// TestHelperMutant is not a test: it runs the mutant named by
// GOGRAPH_WALCONF_MUTANT when TestDetectorsFire re-executes the binary.
func TestHelperMutant(t *testing.T) {
	name := os.Getenv(mutantEnv)
	if name == "" {
		t.Skip("helper process for TestDetectorsFire; runs only in a child process")
	}
	testfw.Begin(t)
	m, ok := mutants[name]
	if !ok {
		t.Fatalf("unknown mutant %q", name)
	}
	walconf.Run(t, m.factory)
}

// TestDetectorsFire runs each mutant's row in a child process and requires
// the child to fail with the detector's message and the reproduce line.
func TestDetectorsFire(t *testing.T) {
	testfw.Begin(t)
	for name, m := range mutants {
		t.Run(strings.ReplaceAll(name, "/", "-"), func(t *testing.T) {
			testfw.Begin(t)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			//nolint:gosec // G204: re-executes this test binary with fixed arguments.
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMutant$/^"+m.row+"$", "-test.count=1", "-test.v")
			cmd.Env = childEnv(mutantEnv + "=" + name)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("child for mutant %q did not fail (err %v):\n%s", name, err, out)
			}
			for _, w := range append(m.want, "--- FAIL: TestHelperMutant/"+m.row, "REPRODUCE: GOGRAPH_TEST_SEED=") {
				if !strings.Contains(string(out), w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

// childEnv is the parent's environment plus extra, with atexit_sleep_ms=0
// appended to GORACE so that a -race child does not sleep at exit.
func childEnv(extra ...string) []string {
	goRace := "atexit_sleep_ms=0"
	var env []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if k == mutantEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GORACE="+goRace), extra...)
}
