package crash_test

// Real SIGKILLs of a writing child process (sprint 384 task 3658), the
// counterpart of Lucene's TestIndexWriterOnJRECrash: the child writes to a
// store on the operating system and journals every acknowledged commit on its
// standard output; the parent kills it after a drawn delay and verifies the
// recovered store.
//
// Layer: short (5 kills); soak (200); nightly (1 000).

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

const (
	// killChildMode is the subproc mode of the writing child.
	killChildMode = "crash-battery-kill-writer"
	// childLife bounds a child that is never killed; it then exits with
	// status childSurvived.
	childLife = 2 * time.Minute
	// childSurvived is the exit status of a child that was not killed.
	childSurvived = 3
	// childFailed is the exit status of a child whose store failed.
	childFailed = 4
	// killDelayMinMs and killDelayMaxMs bound the drawn kill delay, measured
	// from the child's start (process start-up and store creation included).
	killDelayMinMs, killDelayMaxMs = 300, 1500
	// relType is the type of every relationship the child writes.
	relType = "R"
)

// childOptions are the store options of the child and of the parent's reopen.
func childOptions() store.Options[string, int64] {
	return store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
}

// pairKey names node side ("a" or "b") of commit i of writer w.
func pairKey(side string, w, i int) string { return fmt.Sprintf("%s-%d-%d", side, w, i) }

// runKillChild is the child: args are the store directory, the writer count
// and the checkpoint trigger in bytes. It prints "ready" once the store is
// open, then each writer commits transactions of two keyed nodes and one
// relationship between them, printing "ack <writer> <i>" after each commit
// returns, until the process is killed.
func runKillChild(args []string) int {
	if len(args) != 3 {
		fmt.Fprintf(os.Stderr, "kill child: want 3 arguments, got %q\n", args)
		return childFailed
	}
	dir := args[0]
	writers, err1 := strconv.Atoi(args[1])
	cp, err2 := strconv.ParseInt(args[2], 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		fmt.Fprintf(os.Stderr, "kill child: %v\n", err)
		return childFailed
	}
	ctx, cancel := context.WithTimeout(context.Background(), childLife)
	defer cancel()
	o, err := store.OpenPagedCtx(ctx, dir, childOptions(), &paged.Options{CheckpointWALBytes: cp})
	if err != nil {
		fmt.Fprintf(os.Stderr, "kill child: open: %v\n", err)
		return childFailed
	}
	if _, err := fmt.Fprintln(os.Stdout, "ready"); err != nil {
		_ = o.Close() // the child reports the journal failure
		fmt.Fprintf(os.Stderr, "kill child: journal: %v\n", err)
		return childFailed
	}
	g := o.Paged()
	var wg sync.WaitGroup
	failed := make(chan error, writers)
	for w := range writers {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
					props := []paged.Property{{Key: "w", Value: lpg.Int64Value(int64(w))}, {Key: "i", Value: lpg.Int64Value(int64(i))}}
					a, _, err := tx.CreateKeyedNode(ctx, pairKey("a", w, i), []string{"A"}, props)
					if err != nil {
						return err
					}
					b, _, err := tx.CreateKeyedNode(ctx, pairKey("b", w, i), []string{"B"}, props)
					if err != nil {
						return err
					}
					_, err = tx.CreateRel(ctx, a, b, relType, int64(i), props)
					return err
				})
				if err != nil {
					if ctx.Err() == nil {
						failed <- fmt.Errorf("writer %d commit %d: %w", w, i, err)
					}
					return
				}
				// One write: a whole line reaches the pipe. A commit whose ack
				// cannot be journalled ends the writer, so the journal has no gap.
				if _, err := fmt.Fprintf(os.Stdout, "ack %d %d\n", w, i); err != nil {
					failed <- fmt.Errorf("writer %d journal of commit %d: %w", w, i, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(failed)
	for err := range failed {
		fmt.Fprintf(os.Stderr, "kill child: %v\n", err)
		_ = o.Close() // the child reports the write failure
		return childFailed
	}
	if err := o.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "kill child: close: %v\n", err)
		return childFailed
	}
	return childSurvived
}

// TestKillLoop runs the kills of the layer, one at a time: each starts a
// child on a fresh store, kills it with SIGKILL after a drawn delay, reopens
// the store, requires every journalled commit to be present and every present
// transaction to be whole, and checks the closed store with storecheck at
// level 3.
func TestKillLoop(t *testing.T) {
	testfw.Begin(t)
	_, kills := layerSizes()
	// atexit_sleep_ms=0 removes the race runtime's exit sleep from a child
	// that is not killed; the parent's other GORACE options are kept.
	goRace := "atexit_sleep_ms=0"
	if v := strings.TrimSpace(os.Getenv("GORACE")); v != "" {
		goRace = v + " " + goRace
	}
	t.Setenv("GORACE", goRace)
	acked, ran := 0, 0
	for i := range kills {
		t.Run(fmt.Sprintf("kill=%d", i), func(t *testing.T) {
			env := testfw.Begin(t)
			ran++
			acked += killOnce(t, env)
		})
	}
	t.Logf("%d kills, %d acknowledged commits verified", ran, acked)
	if !t.Failed() && ran >= 3 && acked == 0 {
		t.Errorf("no child acknowledged a commit before its kill in %d kills: the kills test nothing", ran)
	}
}

// killOnce is one kill; it returns the number of acknowledged commits.
func killOnce(t *testing.T, env *testfw.Env) int {
	t.Helper()
	r := env.Rand()
	dir := filepath.Join(env.TempDir(), "store")
	writers := testfw.IntBetween(r, 1, 4)
	cp := int64(testfw.IntBetween(r, 32<<10, 1<<20))
	delay := time.Duration(testfw.IntBetween(r, killDelayMinMs, killDelayMaxMs)) * time.Millisecond
	env.AddNote(fmt.Sprintf("kill{writers=%d checkpointWALBytes=%d delay=%v}", writers, cp, delay))

	ctx, cancel := context.WithTimeout(t.Context(), delay) // exec.CommandContext sends SIGKILL at the deadline
	stdout, stderr, err := subproc.RunCtx(ctx, t, killChildMode, dir, strconv.Itoa(writers), strconv.FormatInt(cp, 10))
	cancel()
	if !killedBySIGKILL(err) {
		t.Fatalf("child was not killed by SIGKILL (err %v)\nstderr:\n%s", err, stderr)
	}
	ready, acks := parseAcks(t, stdout)

	octx, ocancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer ocancel()
	requireSoundUnopened(octx, t, dir, ready)
	o, err := store.OpenPagedCtx(octx, dir, childOptions(), &paged.Options{})
	var uncommitted *store.UncommittedStoreError
	if !ready && (errors.As(err, &uncommitted) || errors.Is(err, store.ErrUncommittedStore)) {
		t.Logf("the kill interrupted the store's creation: refused as uncommitted, as storage format §3.3 requires")
		return 0
	}
	if err != nil {
		t.Fatalf("reopen after the kill (ready=%t, %d acks): %v", ready, len(acks), err)
	}
	verifyKilledStore(octx, t, o, acks, writers)
	awaitRollbacks(octx, t, o.Paged())
	if err := o.CloseCtx(octx); err != nil {
		t.Fatalf("close after recovery: %v", err)
	}
	in := storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}
	rep, err := storecheck.Check(octx, in, storecheck.LevelCrossRef)
	switch {
	case err != nil:
		t.Fatalf("storecheck: %v", err)
	case !rep.OK():
		t.Fatalf("the recovered store fails storecheck level 3:\n%s", rep)
	}
	n := 0
	for _, a := range acks {
		n += a + 1
	}
	return n
}

// killedBySIGKILL reports whether err is the exit of a child killed by
// SIGKILL.
func killedBySIGKILL(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// parseAcks returns whether the child reported its store open, and, per
// writer that acknowledged at least one commit, the highest commit index it
// acknowledged (a writer acknowledges its commits in order, so every lower
// index is acknowledged too).
func parseAcks(t *testing.T, stdout []byte) (bool, map[int]int) {
	t.Helper()
	ready := false
	acks := map[int]int{}
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	for sc.Scan() {
		line := sc.Text()
		if line == "ready" {
			ready = true
			continue
		}
		var w, i int
		if _, err := fmt.Sscanf(line, "ack %d %d", &w, &i); err != nil {
			continue // a line torn by the kill is the last one; it acknowledged nothing
		}
		if prev, ok := acks[w]; ok && i != prev+1 {
			t.Fatalf("writer %d acknowledged commit %d after %d: the journal is out of order", w, i, prev)
		}
		acks[w] = i
	}
	return ready, acks
}

// verifyKilledStore requires every acknowledged commit to be present, every
// present commit to be whole (both nodes and their relationship) and at most
// one unacknowledged commit per writer, the one in flight.
func verifyKilledStore(ctx context.Context, t *testing.T, o *store.Opened[string, int64], acks map[int]int, writers int) {
	t.Helper()
	g := o.Paged()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	rv, ok := g.PagedView(snap).(*paged.ReadView[string, int64])
	if !ok {
		t.Fatalf("PagedView returned %T", g.PagedView(snap))
	}
	present := map[string]uint64{}
	for id, key := range rv.Nodes(ctx) {
		present[key] = uint64(id)
	}
	if err := rv.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	pairs := 0
	for w := range writers {
		last, ok := acks[w]
		if !ok {
			last = -1
		}
		for i := 0; ; i++ {
			a, okA := present[pairKey("a", w, i)]
			b, okB := present[pairKey("b", w, i)]
			if !okA && !okB {
				if i <= last {
					t.Errorf("writer %d: acknowledged commit %d is missing after recovery (Durability)", w, i)
					continue
				}
				break
			}
			if i > last+1 {
				t.Errorf("writer %d: commit %d is present, but only commits up to %d were acknowledged and one may be in flight", w, i, last)
			}
			if !okA || !okB {
				t.Errorf("writer %d commit %d: node a present=%t, node b present=%t: a partial transaction survived (Atomicity)", w, i, okA, okB)
				continue
			}
			rels, err := rv.RelsFrom(ctx, graph.NodeID(a))
			if err != nil {
				t.Fatalf("RelsFrom(%d): %v", a, err)
			}
			found := false
			for _, rel := range rels {
				found = found || (uint64(rel.Target) == b && rel.Type == relType)
			}
			if !found {
				t.Errorf("writer %d commit %d: the relationship between its nodes is missing: a partial transaction survived (Atomicity)", w, i)
			}
			pairs++
			delete(present, pairKey("a", w, i))
			delete(present, pairKey("b", w, i))
		}
	}
	if len(present) != 0 {
		t.Errorf("%d nodes after recovery belong to no commit sequence: %v", len(present), firstKeys(present, 5))
	}
	if n, err := g.Size(ctx); err != nil || n != uint64(pairs) {
		t.Errorf("Size = %d (%v), want %d relationships, one per whole commit", n, err, pairs)
	}
}

// firstKeys returns up to n keys of m.
func firstKeys(m map[string]uint64, n int) []string {
	out := make([]string, 0, n)
	for k := range m {
		if len(out) == n {
			break
		}
		out = append(out, k)
	}
	return out
}
