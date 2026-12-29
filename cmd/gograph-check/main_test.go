package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestMain(m *testing.M) { testfw.Main(m) }

func TestExitStatus(t *testing.T) {
	testfw.Begin(t)
	dir := filepath.Join(t.TempDir(), "s")
	o, err := store.OpenPaged(dir, store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(want int, text string, args ...string) {
		t.Helper()
		var out, errw strings.Builder
		if got := run(t.Context(), args, &out, &errw); got != want || !strings.Contains(out.String()+errw.String(), text) {
			t.Errorf("%v: exit %d, want %d with %q\n%s%s", args, got, want, text, out.String(), errw.String())
		}
	}
	check(exitSound, "the store is sound", "verify", dir)
	check(exitSound, "the store is sound", "verify", "-cross", dir)
	check(exitFailed, "there is no store", "verify", t.TempDir())
	check(exitFailed, "usage", "verify")
	check(exitFailed, "usage", "mend", dir)
	check(exitFailed, "usage")
	check(exitDamaged, "not damaged", "cut-log", dir, filepath.Join(t.TempDir(), "r"))
	// The last commit of a killed store is damaged: the copy is sound, and the exit status
	// says that something is missing.
	hurt := hurtStore(t)
	check(exitDamaged, "THE STORE IS DAMAGED", "verify", hurt)
	repaired := filepath.Join(t.TempDir(), "r")
	check(exitLoss, "may have been a commit that was acknowledged", "cut-log", hurt, repaired)
	check(exitSound, "it was not closed", "verify", repaired)
	check(exitFailed, "does not fit the memory allowed", "verify", "-memory-mib", "1", repaired)
	check(exitFailed, "-memory-mib must be", "verify", "-memory-mib", "0", repaired)
	running, err := store.OpenPaged(dir, store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	check(exitFailed, "locked", "verify", dir)
	check(exitFailed, "locked", "cut-log", dir, filepath.Join(t.TempDir(), "r"))
	if err := running.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(t.TempDir(), "foreign")
	if err := os.CopyFS(foreign, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	for _, k := range pagefile.FileKinds() {
		p := filepath.Join(foreign, pagefile.PagesDir, k.String())
		b, err := os.ReadFile(p) //nolint:gosec // G304: the test's own store
		if err != nil {
			t.Fatal(err)
		}
		b[38]++ // formatMinor
		pagefile.SetCRC((*[pagefile.PageSize]byte)(b), 0, k, 0)
		if err := os.WriteFile(p, b, 0o600); err != nil { //nolint:gosec // G703: as above
			t.Fatal(err)
		}
	}
	check(exitFailed, "format", "verify", foreign)
	check(exitFailed, "format", "cut-log", foreign, filepath.Join(t.TempDir(), "r"))
	path := filepath.Join(dir, pagefile.PagesDir, pagefile.FileKindIndex.String())
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	b[3*pagefile.PageSize+100] ^= 1
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	check(exitDamaged, "THE STORE IS DAMAGED", "verify", dir)
}

// hurtStore returns a store as a killed process leaves it, with one bit of its last log
// record flipped.
func hurtStore(t *testing.T) string {
	t.Helper()
	ctx := t.Context()
	live, dir := filepath.Join(t.TempDir(), "live"), filepath.Join(t.TempDir(), "s")
	o, err := store.OpenPaged(live, store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, float64]) error {
			// More nodes than the pages of a new store hold, and more than 1 MiB of log.
			for k := range 2000 {
				if _, _, err := tx.CreateKeyedNode(ctx, fmt.Sprint("n", i, "-", k), nil, nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.CopyFS(dir, os.DirFS(live)); err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	segs, err := filepath.Glob(filepath.Join(dir, "wal.d", "*.wal"))
	if err != nil || len(segs) == 0 {
		t.Fatal(segs, err)
	}
	b, err := os.ReadFile(segs[0])
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-3] ^= 1
	if err := os.WriteFile(segs[0], b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
		t.Fatal(err)
	}
	return dir
}
