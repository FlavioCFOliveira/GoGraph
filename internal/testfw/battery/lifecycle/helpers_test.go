package lifecycle_test

// Shared helpers: contexts, directory copies and digests, store checks and a
// key-based rendering of a store's content.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

const (
	// opTimeout bounds the operations of one test.
	opTimeout = 5 * time.Minute
	// maxParallel bounds the rows that run at once (host cap of CLAUDE.md).
	maxParallel = 8
)

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// storeOpts are the store options of the string-keyed, int64-weighted stores
// of the battery.
func storeOpts() store.Options[string, int64] {
	return store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
}

// copyTree copies the operating-system tree src to dst (files 0600,
// directories 0700).
func copyTree(t testing.TB, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: p walks a committed test fixture
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600) //nolint:gosec // G703: target is under the test's own temporary directory
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// treeDigest returns, per path relative to dir, "dir" for a directory and the
// SHA-256 of a file's content; nil when dir is absent.
func treeDigest(t testing.TB, dir string) map[string]string {
	t.Helper()
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel] = "dir"
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: p walks the test's own directory
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		out[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("digest %s: %v", dir, err)
	}
	return out
}

// requireSameTree fails t when dir's digest differs from want.
func requireSameTree(t testing.TB, what, dir string, want map[string]string) {
	t.Helper()
	got := treeDigest(t, dir)
	if maps.Equal(got, want) {
		return
	}
	var diff []string
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if got[k] != want[k] {
			diff = append(diff, fmt.Sprintf("changed or removed: %s", k))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			diff = append(diff, fmt.Sprintf("created: %s", k))
		}
	}
	t.Fatalf("%s: the directory %s changed:\n%s", what, dir, strings.Join(diff, "\n"))
}

// simDir returns a store directory on d whose parent exists durably.
func simDir(t testing.TB, env *testfw.Env, d *simdisk.Disk) string {
	t.Helper()
	root := filepath.Join(env.TempDir(), "sim")
	if err := d.MkdirAll(root, 0); err != nil {
		t.Fatalf("simdisk MkdirAll %s: %v", root, err)
	}
	for p := root; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if err := d.DirSync(filepath.Dir(p)); err != nil {
			t.Fatalf("simdisk DirSync %s: %v", filepath.Dir(p), err)
		}
	}
	return filepath.Join(root, "store")
}

// osInput is the storecheck input of a store on the operating system.
func osInput(dir string) storecheck.Input {
	return storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}
}

// simInput is the storecheck input of a store on d.
func simInput(d *simdisk.Disk, dir string) storecheck.Input {
	return storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir}
}

// requireClean runs storecheck at level 3 on the closed store of in.
func requireClean(ctx context.Context, t testing.TB, what string, in storecheck.Input) {
	t.Helper()
	rep, err := storecheck.Check(ctx, in, storecheck.LevelCrossRef)
	switch {
	case err != nil:
		t.Fatalf("%s: storecheck: %v", what, err)
	case !rep.OK():
		t.Fatalf("%s: the store fails storecheck level 3:\n%s", what, rep)
	}
}

// requireModel fails t unless g equals version v of m.
func requireModel[W any](ctx context.Context, t testing.TB, what string, m *model.Graph[string, W], v uint64, g *paged.Graph[string, W]) {
	t.Helper()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	if !model.AssertEqual(ctx, t, m, v, g, snap) {
		t.Fatalf("%s: the store differs from the reference model version %d", what, v)
	}
}

// render returns the content of g as sorted lines naming nodes by user key
// (labels and properties) and relationships by endpoint keys, type and
// properties, so stores whose ids differ compare equal.
func render[W any](ctx context.Context, t testing.TB, g *paged.Graph[string, W]) []string {
	t.Helper()
	snap := g.BeginRead()
	defer g.EndRead(snap)
	rv, ok := g.PagedView(snap).(*paged.ReadView[string, W])
	if !ok {
		t.Fatalf("PagedView returned %T", g.PagedView(snap))
	}
	keys := map[graph.NodeID]string{}
	for id, key := range rv.Nodes(ctx) {
		keys[id] = key
	}
	if err := rv.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	var lines []string
	for id, key := range keys {
		labels, err := rv.NodeLabelsOf(ctx, id)
		if err != nil {
			t.Fatalf("labels of node %d: %v", id, err)
		}
		props, err := rv.NodePropertiesOf(ctx, id)
		if err != nil {
			t.Fatalf("properties of node %d: %v", id, err)
		}
		slices.Sort(labels)
		lines = append(lines, fmt.Sprintf("node %q %v %s", key, labels, renderProps(props)))
		rels, err := rv.RelsFrom(ctx, id)
		if err != nil {
			t.Fatalf("relationships of node %d: %v", id, err)
		}
		for _, rel := range rels {
			rp, err := rv.RelPropertiesOf(ctx, rel.Handle)
			if err != nil {
				t.Fatalf("properties of relationship %d: %v", rel.Handle, err)
			}
			lines = append(lines, fmt.Sprintf("rel %q -[%s]-> %q %s", key, rel.Type, keys[rel.Target], renderProps(rp)))
		}
	}
	slices.Sort(lines)
	return lines
}

// renderProps renders a property map in key order.
func renderProps[V any](props map[string]V) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range slices.Sorted(maps.Keys(props)) {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%s=%v", k, props[k])
	}
	b.WriteByte('}')
	return b.String()
}
