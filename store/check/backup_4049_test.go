package check_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
)

// TestVerifyOfABackup: a store that was killed is opened and backed up while it is written to.
// The backup was never closed, and Verify calls it sound (rmp #4049).
func TestVerifyOfABackup(t *testing.T) {
	testfw.Begin(t)
	live, dst := filepath.Join(t.TempDir(), "live"), filepath.Join(t.TempDir(), "backup")
	o := openVerify(t, live)
	if err := o.Paged().Update(t.Context(), manyNodes(t.Context(), 0, 400)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "s")
	if err := os.CopyFS(dir, os.DirFS(live)); err != nil { // nothing writes: what a kill leaves
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	o = openVerify(t, dir)
	var wg sync.WaitGroup
	wg.Go(func() {
		for from := 400; from < 2000; from += 200 {
			if err := o.Paged().Update(t.Context(), manyNodes(t.Context(), from, from+200)); err != nil {
				t.Error(err)
			}
		}
	})
	_, err := o.BackupDir(t.Context(), dst, store.BackupOptions{})
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, cross := range []bool{false, true} {
		if rep, err := check.Verify(t.Context(), dst, check.VerifyOptions{CrossReferences: cross}); err != nil || !rep.OK() || rep.StaleIndexEntries != 0 {
			t.Errorf("cross %t: Verify of the backup = %+v, %v; want a sound store", cross, rep, err)
		}
	}
}

// manyNodes creates nodes from..to-1.
func manyNodes(ctx context.Context, from, to int) func(*paged.Tx[string, int64]) error {
	return func(tx *paged.Tx[string, int64]) error {
		for k := from; k < to; k++ {
			if _, _, err := tx.CreateKeyedNode(ctx, fmt.Sprint("n", k), []string{"L"}, nil); err != nil {
				return err
			}
		}
		return nil
	}
}
