package store_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestLongControlFile_4124: a control file that is too long is corrupt, and is not read into
// memory to find that out. A sparse file of 1 GiB took 2 GiB.
func TestLongControlFile_4124(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "store")
	o, err := store.Open(dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "wal.control"), 1<<30); err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func() error{
		"CheckFormat": func() error { return store.CheckFormat(dir) },
		"Open": func() error {
			o, err := store.Open(dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})
			if err == nil {
				err = errors.Join(errors.New("the store opened"), o.Close())
			}
			return err
		},
		"Verify": func() error {
			r, err := check.Verify(t.Context(), dir, check.VerifyOptions{})
			if err == nil && r.OK() {
				return nil
			}
			return errors.Join(wal.ErrControlCorrupt, err)
		},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		err := read()
		runtime.ReadMemStats(&after)
		if !errors.Is(err, wal.ErrControlCorrupt) {
			t.Errorf("%s: %v, want ErrControlCorrupt", name, err)
		}
		if n := after.TotalAlloc - before.TotalAlloc; n > 256<<20 {
			t.Errorf("%s allocated %d MiB", name, n>>20)
		}
	}
}
