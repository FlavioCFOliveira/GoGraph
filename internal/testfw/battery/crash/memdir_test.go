//go:build linux || darwin || freebsd || netbsd || openbsd

package crash_test

// The directory a killed process with an in-memory graph leaves behind (rmp #4006).

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// memDirChildMode is the subproc mode of a child that opens an in-memory graph and, with
// the argument "kill", kills itself; else it closes the graph.
const memDirChildMode = "crash-battery-memory-graph"

func init() { subproc.Register(memDirChildMode, runMemDirChild) }

func runMemDirChild(args []string) int {
	g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err == nil {
		err = g.AddNode("child")
	}
	if err == nil && slices.Contains(args, "kill") {
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err == nil {
			select {} // the signal ends the process
		}
	}
	if err == nil {
		err = g.Close()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return childFailed
	}
	return 0
}

// TestKilledMemoryGraphLeavesNoDirectory: the directory of a killed process goes with the
// next lpg.New, of this process or of another; the one of a live process stays, whoever
// calls lpg.New, and its graph goes on working.
func TestKilledMemoryGraphLeavesNoDirectory(t *testing.T) {
	env := testfw.Begin(t)
	tmp := env.TempDir()
	t.Setenv("TMPDIR", tmp)
	dirs := func(want int, when string) []string {
		t.Helper()
		m, err := filepath.Glob(filepath.Join(tmp, "gograph-mem-*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(m) != want {
			t.Fatalf("%s: %d directories, want %d: %s", when, len(m), want, strings.Join(m, " "))
		}
		return m
	}
	child := func(args ...string) error {
		t.Helper()
		_, stderr, err := subproc.RunCtx(t.Context(), t, memDirChildMode, args...)
		if len(stderr) != 0 {
			t.Fatalf("child %v: %v\n%s", args, err, stderr)
		}
		return err
	}
	open := func() *lpg.Graph[string, float64] {
		t.Helper()
		g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = g.Close() }) // idempotent
		return g
	}

	live := open()
	own := dirs(1, "one live graph")
	for range 2 {
		if err := child("kill"); !killedBySIGKILL(err) {
			t.Fatalf("the child was not killed: %v", err)
		}
	}
	// The second child removed the directory of the first.
	dirs(2, "two killed processes")
	if err := child(); err != nil {
		t.Fatalf("child: %v", err)
	}
	if left := dirs(1, "after lpg.New in another process"); left[0] != own[0] {
		t.Fatalf("the directory left is %s, want that of the live graph, %s", left[0], own[0])
	}

	if err := child("kill"); !killedBySIGKILL(err) {
		t.Fatalf("the child was not killed: %v", err)
	}
	second := open()
	dirs(2, "after lpg.New in this process")
	for _, g := range []*lpg.Graph[string, float64]{live, second} {
		if err := g.AddNode("after"); err != nil {
			t.Fatal(err)
		}
		if err := g.Close(); err != nil {
			t.Fatal(err)
		}
	}
	dirs(0, "after Close")
}
