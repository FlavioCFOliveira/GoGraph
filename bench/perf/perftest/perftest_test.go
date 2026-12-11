package perftest

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const selftestScript = "../scripts/selftest.bench"

// TestSelftestRunsDoIdenticalWork: two runs of selftest.bench have identical
// count and digest columns, and a different seed changes them.
func TestSelftestRunsDoIdenticalWork(t *testing.T) {
	t.Parallel()
	a := Run(t, selftestScript)
	b := Run(t, selftestScript)
	RequireIdenticalWork(t, a, b)

	c := Run(t, selftestScript, "seed=7")
	ft := &fatalTB{TB: t}
	func() {
		defer func() { _ = recover() }() // fatalTB stops the check by panicking
		RequireIdenticalWork(ft, a, c)
	}()
	if !strings.Contains(ft.msg, "differs") {
		t.Fatalf("RequireIdenticalWork accepted runs with different seeds (%q)", ft.msg)
	}
}

// fatalTB captures a Fatalf and stops the caller.
type fatalTB struct {
	testing.TB
	mu  sync.Mutex
	msg string
}

func (f *fatalTB) Helper() {}

func (f *fatalTB) Fatalf(format string, args ...any) {
	f.mu.Lock()
	f.msg = fmt.Sprintf(format, args...)
	f.mu.Unlock()
	panic("fatal")
}

// TestShippedScriptsBind parses and binds every shipped script against the
// full registry, with the CLI's own checks (Lucene TestPerfTasksParse,
// testParseExamples).
func TestShippedScriptsBind(t *testing.T) {
	t.Parallel()
	reg, err := cli.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	err = filepath.WalkDir("../scripts", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".bench" {
			return err
		}
		n++
		if _, _, _, err := cli.Load(reg, p, []string{"data.dir=/nonexistent"}); err != nil {
			t.Errorf("%s: %v", p, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no shipped script found")
	}
}
