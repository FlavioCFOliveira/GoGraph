package iobattery_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// spoolPrefix is the name prefix of the import relationship spool
// (graph/io/internal/storeio NewBuilder).
const spoolPrefix = ".gograph-import-spool-"

// builders are the BuildStore entry points with an input that fails after the
// spool exists: valid rows, then a malformed one.
var builders = []struct {
	name  string
	build func(ctx context.Context, r io.Reader, dir string) error
	bad   string
}{
	{"csv", func(ctx context.Context, r io.Reader, dir string) error {
		_, err := csv.BuildStore(ctx, r, dir, csv.DefaultOptions())
		return err
	}, "a,b,1\nb,c,2\nc,d,notanumber\n"},
	{"graphml", func(ctx context.Context, r io.Reader, dir string) error {
		_, err := graphml.BuildStore(ctx, r, dir, graphml.DefaultMaxBytes)
		return err
	}, `<graphml xmlns="http://graphml.graphdrawing.org/xmlns"><graph id="G" edgedefault="directed"><node id="a"/><node id="b"/><edge source="a" target="b"></edge><edge source=`},
	{"jsonl", func(ctx context.Context, r io.Reader, dir string) error {
		_, err := jsonl.BuildStore(ctx, r, dir, jsonl.DefaultMaxBytes)
		return err
	}, "{\"type\":\"node\",\"id\":\"a\"}\n{\"type\":\"edge\",\"src\":\"a\",\"dst\":\"b\",\"weight\":1}\n{\"type\":\"bogus\"}\n"},
}

// TestBuildStoreSpool: BuildStore into a directory whose parent is read-only
// (mode 0500, so the spool cannot be created) returns an error and creates
// nothing; BuildStore of an input that fails after the spool was created
// returns an error and leaves neither the spool nor the store behind.
func TestBuildStoreSpool(t *testing.T) {
	env := testfw.Begin(t)
	if os.Geteuid() == 0 {
		t.Skip("environment precondition: root ignores directory permission bits")
	}
	for _, b := range builders {
		t.Run(b.name+"/read-only-parent", func(t *testing.T) {
			parent := filepath.Join(env.TempDir(), "ro")
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, 0o500); err != nil { //nolint:gosec // G302: a directory needs its search bit; 0500 is the read-only parent the row needs
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(parent, 0o700) }) //nolint:gosec // G302: owner-only directory mode restored so TempDir can remove it; a failure surfaces there
			err := b.build(bounded(t), strings.NewReader(b.bad), filepath.Join(parent, "store"))
			if err == nil {
				t.Fatal("BuildStore under a read-only parent succeeded")
			}
			requireEmpty(t, parent)
		})
		t.Run(b.name+"/failing-input", func(t *testing.T) {
			parent := env.TempDir()
			err := b.build(bounded(t), strings.NewReader(b.bad), filepath.Join(parent, "store"))
			if err == nil {
				t.Fatalf("BuildStore of a malformed input succeeded: %q", b.bad)
			}
			requireEmpty(t, parent)
		})
	}
}

// requireEmpty fails t when dir holds any entry: a spool or a partial store.
func requireEmpty(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		what := "entry"
		if strings.HasPrefix(e.Name(), spoolPrefix) {
			what = "relationship spool"
		}
		t.Errorf("failed BuildStore left %s %q in %s", what, e.Name(), dir)
	}
}
