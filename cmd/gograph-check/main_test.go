package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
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
