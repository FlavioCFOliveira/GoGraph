package check_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
)

// inFold is a context that calls do once, when the fold of the counters of a checkpoint looks at it.
type inFold struct {
	context.Context //nolint:containedctx // it is the context
	do              func()
}

func (c *inFold) Err() error {
	pc := make([]uintptr, 32)
	frames := runtime.CallersFrames(pc[:runtime.Callers(1, pc)])
	for more := c.do != nil; more; {
		var f runtime.Frame
		if f, more = frames.Next(); strings.HasSuffix(f.Function, ".FoldCounts") {
			do := c.do
			c.do = nil
			do()
			break
		}
	}
	return c.Context.Err()
}

// TestVerifyOfACommitInACheckpoint_4126: a commit comes while a checkpoint folds the counters of the
// commits before it. The CHECKPOINT record is then the last of the log, as in a closed store,
// and the counters of the commit are in the log only. Verify called such a store damaged: what a
// kill leaves, and a good backup. Damage beside it is still found.
func TestVerifyOfACommitInACheckpoint_4126(t *testing.T) {
	testfw.Begin(t)
	live := filepath.Join(t.TempDir(), "live")
	o := openVerify(t, live)
	commit := func(from, to int) {
		if err := o.Paged().Update(context.Background(), manyNodes(context.Background(), from, to)); err != nil {
			t.Error(err)
		}
	}
	commit(0, 2000)
	for range 2 { // the log lets go of the images of the first pages
		if err := o.Paged().Components().Checkpoint.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	commit(2000, 2010) // something to fold
	ctx := &inFold{Context: t.Context(), do: func() { commit(2010, 2020) }}
	if err := o.Paged().Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if ctx.do != nil {
		t.Fatal("the fold did not look at its context: the case is not tested")
	}
	killed := filepath.Join(t.TempDir(), "killed")
	if err := os.CopyFS(killed, os.DirFS(live)); err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rep, err := check.Verify(t.Context(), killed, check.VerifyOptions{CrossReferences: true}); err != nil || !rep.OK() {
		t.Errorf("Verify = %+v, %v; want a sound store", rep, err)
	}
	// A damaged page of old nodes, which the log cannot repair, is damage.
	nodes, err := os.OpenFile(filepath.Join(killed, "pages", "nodes.bin"), os.O_RDWR, 0) //nolint:gosec // G304: a file of this test
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nodes.WriteAt([]byte("damage"), 2*16384+9000); err != nil {
		t.Fatal(err)
	}
	if err := nodes.Close(); err != nil {
		t.Fatal(err)
	}
	if rep, err := check.Verify(t.Context(), killed, check.VerifyOptions{CrossReferences: true}); err != nil || rep.OK() {
		t.Errorf("Verify after damage = %+v, %v; want findings", rep, err)
	}
}
