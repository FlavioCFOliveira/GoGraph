package isolationtest_test

// paged_specs_test.go — the shipped isolation scenarios re-run on the paged
// engine (sprint 382 task 3474: re-target internal/isolationtest).
//
// Snapshot isolation with first-updater-wins must behave exactly as it does
// on the in-memory engine (docs/isolation-design.md), so the paged transcript
// of every interleaving is diffed against the SAME golden file: a lost update
// refused in the same permutations, write skew permitted, no torn transfer
// total.

import (
	"context"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// pagedEngine builds a fresh paged store in its own directory under TMPDIR
// (the RAM drive in test runs) and the Cypher engine over it; Close closes
// both and deletes the directory.
func pagedEngine() (*isolationtest.Engine, error) {
	dir, err := os.MkdirTemp("", "isolation-paged-")
	if err != nil {
		return nil, err
	}
	o, err := store.OpenPaged(filepath.Join(dir, "db"), store.Options[string, float64]{Codec: txn.NewStringCodec()},
		&paged.Options{NoSync: true, PageCacheBytes: 4 << 20, Streams: 8, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	eng := cypher.NewEngineWithOpened(o)
	return &isolationtest.Engine{Eng: eng, Close: func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return errors.Join(eng.Close(), o.CloseCtx(ctx), os.RemoveAll(dir))
	}}, nil
}

// TestSpecs_Paged runs every shipped spec over every interleaving on the
// paged engine and diffs the transcript against the in-memory engine's
// golden file.
func TestSpecs_Paged(t *testing.T) {
	t.Parallel()
	for _, s := range []*isolationtest.Spec{lostUpdateSpec(), writeSkewSpec(), bankTransferSpec()} {
		t.Run(s.Name, func(t *testing.T) {
			t.Parallel()
			if n := isolationtest.CountPermutations(s); n.Cmp(big.NewInt(64)) > 0 {
				t.Fatalf("spec %s enumerates %s permutations, too many for the short layer", s.Name, n)
			}
			isolationtest.Check(t, s, &isolationtest.Runner{NewEngine: pagedEngine})
		})
	}
}
