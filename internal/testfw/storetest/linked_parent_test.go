package storetest_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// TestHostCrashBelowALink: a store on the simulated disk keeps its commits through a host crash
// when the temporary directory is reached through a symbolic link, as /var is on macOS.
func TestHostCrashBelowALink(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	t.Setenv("TMPDIR", link)
	t.Setenv("GOTMPDIR", link)
	env := testfw.Begin(t)
	for _, kind := range []storetest.CrashKind{storetest.CrashHost, storetest.CrashHostTorn} {
		s := storetest.Open[string, float64](t, env, storetest.WithBackend(storetest.BackendSim))
		write := func(q string) *cypher.Result {
			r, err := cypher.NewEngineWithOpened(s.Opened()).RunInTx(context.Background(), q, nil)
			if err != nil {
				t.Fatal(err)
			}
			return r
		}
		_ = write("CREATE (:L)").Close()
		s.Crash(kind)
		if err := s.Reopen(context.Background()); err != nil {
			t.Fatal(err)
		}
		r := write("MATCH (n:L) RETURN count(n)")
		if !r.Next() || r.ValueAt(0).String() != "1" {
			t.Errorf("%v: the commit is gone", kind)
		}
		_ = r.Close()
		if err := s.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}
}
