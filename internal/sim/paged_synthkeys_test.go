package sim

// paged_synthkeys_test.go — the hidden node keys Cypher mints are never handed
// out twice over a paged store's life (task 3488, decision D585): not after a
// clean close and reopen, and not after a host crash and recovery. Every node
// the first incarnation creates is deleted before the restart, so a sequence
// that restarts from the live keys would mint them again.

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func TestSimPagedSynthKeysNeverReused(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	const perIncarnation = 6
	weight, err := record.DetectWeightEncoding[float64](txn.NewFloat64WeightCodec(), record.WeightCopyDefault)
	if err != nil {
		t.Fatal(err)
	}
	for _, crash := range []bool{false, true} {
		name := "close-reopen"
		if crash {
			name = "crash-recovery"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			d := NewSimDisk(NewSeed(11), 0)
			if err := CreatePagedStore(ctx, d, simPagedDir, weight); err != nil {
				t.Fatal(err)
			}
			e := openSimPagedEngine(t, d)
			first := createKeyed(t, e, "a", perIncarnation)
			// MERGE mints from the same sequence: its keys are held to the
			// same rule.
			first = append(first, mergeKeyed(t, e, "m1"))
			e.mustRun(t, "MATCH (n) DETACH DELETE n")
			if crash {
				d.CrashHost()
				closeCrashedEngine(t, e)
			} else {
				cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				err := e.g.Close(cctx)
				cancel()
				if err != nil {
					t.Fatalf("close: %v", err)
				}
			}

			e = openSimPagedEngine(t, d)
			if hw := e.g.SynthKeys().HighWater(); hw < uint64(len(first)) {
				t.Errorf("synthetic-key high-water after reopen = %d, below the %d keys handed out", hw, len(first))
			}
			second := createKeyed(t, e, "b", perIncarnation)
			second = append(second, mergeKeyed(t, e, "m2"))
			seen := make(map[string]bool, len(first))
			for _, k := range first {
				seen[k] = true
			}
			for _, k := range second {
				if seen[k] {
					t.Errorf("hidden key %s handed out again after the restart (first incarnation: %v; second: %v)", k, first, second)
				}
			}
			cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := e.g.Close(cctx); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

// createKeyed creates n nodes, one committed CREATE each, and returns their
// hidden keys.
func createKeyed(t *testing.T, e *simPagedEngine, tag string, n int) []string {
	t.Helper()
	keys := make([]string, 0, n)
	for i := range n {
		rows := e.mustRun(t, "CREATE (x:K {tag: '"+tag+"', i: "+strconv.Itoa(i)+"}) RETURN id(x)")
		keys = append(keys, keyOfRow(t, e, rows))
	}
	return keys
}

// mergeKeyed MERGEs one new node and returns its hidden key.
func mergeKeyed(t *testing.T, e *simPagedEngine, tag string) string {
	t.Helper()
	return keyOfRow(t, e, e.mustRun(t, "MERGE (x:M {tag: '"+tag+"'}) RETURN id(x)"))
}

// keyOfRow reads the hidden key of the node whose id is the only row.
func keyOfRow(t *testing.T, e *simPagedEngine, rows []string) string {
	t.Helper()
	if len(rows) != 1 {
		t.Fatalf("want one id row, got %q", rows)
	}
	id, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rows[0]), "|"), 10, 64)
	if err != nil {
		t.Fatalf("id row %q: %v", rows[0], err)
	}
	key, ok, err := e.g.UserKeys().KeyOf(t.Context(), id)
	if err != nil || !ok {
		t.Fatalf("key of node %d: ok=%v err=%v", id, ok, err)
	}
	return key
}
