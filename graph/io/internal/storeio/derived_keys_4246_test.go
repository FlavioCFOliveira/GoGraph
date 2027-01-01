package storeio_test

// derived_keys_4246_test.go — export and import of nodes without a stored key (rmp #4246,
// docs/design-derived-node-keys.md). Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// fill4246 writes n nodes without a stored key into g, as Cypher does, among nodes with keys of a program and with
// keys that an earlier version minted, and relationships between them. Every third node without a stored key is
// deleted again, so the ids have gaps.
func fill4246(t *testing.T, g *storeio.Graph, n int) {
	t.Helper()
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		last, _, err := tx.CreateKeyedNode(ctx, "user", []string{"User"}, nil)
		if err != nil {
			return err
		}
		for i := range n {
			props := []paged.Property{{Key: "i", Value: lpg.Int64Value(int64(i))}}
			var id uint64
			if i%5 == 1 {
				id, _, err = tx.CreateKeyedNode(ctx, fmt.Sprintf("__cx_%x", i), []string{"Old"}, props)
			} else {
				id, err = tx.CreateNode(ctx, []string{"New"}, props)
			}
			if err != nil {
				return err
			}
			if i%3 == 2 {
				if err := tx.DeleteNode(ctx, id); err != nil {
					return err
				}
				continue
			}
			if _, err := tx.CreateRel(ctx, last, id, "T", int64(i), nil); err != nil {
				return err
			}
			last = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// empty4246 deletes everything in g.
func empty4246(t *testing.T, g *storeio.Graph) {
	t.Helper()
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		cur := g.Kernel().NodeCursor()
		defer cur.Close()
		var ids []uint64
		for cur.Scan(ctx, tx.Snapshot(), 0, 0); cur.Next(); {
			ids = append(ids, cur.ID())
		}
		if err := cur.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if err := tx.DetachDeleteNode(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// open4246 opens the store in dir with string keys and int64 weights, and returns the call that closes it.
func open4246(t *testing.T, dir string) (*storeio.Graph, func()) {
	t.Helper()
	o, err := store.OpenPaged(dir, store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: varintMode.codec},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 2})
	if err != nil {
		t.Fatal(err)
	}
	return o.Paged(), func() {
		t.Helper()
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

// TestExportOfNodesWithoutStoredKeys_4246: every format exports nodes without a stored key, and the file gives the same
// graph in a new store, in the store it came from once that is empty, and in an empty copy of that store, where
// Cypher then goes on creating nodes. A store in which the nodes live refuses it.
func TestExportOfNodesWithoutStoredKeys_4246(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	for _, f := range formats {
		t.Run(f.name, func(t *testing.T) {
			testfw.Begin(t)
			dir := t.TempDir()
			g, closeStore := open4246(t, filepath.Join(dir, "s"))
			if _, err := g.Backup(ctx, filepath.Join(dir, "empty"), paged.BackupOptions{}); err != nil {
				t.Fatal(err)
			}
			fill4246(t, g, 300)
			var file bytes.Buffer
			if err := f.export(ctx, &file, g); err != nil {
				t.Fatalf("export: %v", err)
			}
			want := f.canon(t, g)
			same := func(where string, g *storeio.Graph) {
				t.Helper()
				if got := f.canon(t, g); !slices.Equal(got, want) {
					t.Errorf("%s: %d lines, want the %d of the export:\n%q\n%q", where, len(got), len(want), got, want)
				}
			}
			load := func(where string, g *storeio.Graph) {
				t.Helper()
				if _, err := f.imp(ctx, bytes.NewReader(file.Bytes()), g); err != nil {
					t.Fatalf("import into %s: %v", where, err)
				}
				same(where, g)
			}

			other := openMem(t, varintMode, nil)
			load("a new store", other)
			if _, err := f.build(ctx, bytes.NewReader(file.Bytes()), filepath.Join(dir, "built")); err != nil {
				t.Fatalf("build: %v", err)
			}
			built, closeBuilt := open4246(t, filepath.Join(dir, "built"))
			same("a built store", built)
			closeBuilt()

			if _, err := f.imp(ctx, bytes.NewReader(file.Bytes()), g); !errors.Is(err, storeio.ErrGeneratedKey) {
				t.Errorf("import into the store of the export: %v, want ErrGeneratedKey", err)
			}
			same("the store of the export after the refusal", g)
			empty4246(t, g)
			load("the emptied store of the export", g)
			closeStore()

			clone, closeClone := open4246(t, filepath.Join(dir, "empty"))
			load("an empty copy of the store", clone)
			keys := map[string]bool{}
			before := order(t, clone)
			for range 3 {
				fillNew4246(t, clone, 200)
			}
			src, err := storeio.Open(ctx, clone)
			if err != nil {
				t.Fatal(err)
			}
			nodes := src.Nodes(ctx)
			for nodes.Next(ctx) {
				if keys[nodes.Key()] {
					t.Errorf("two nodes of the copy have the key %q", nodes.Key())
				}
				keys[nodes.Key()] = true
			}
			if err := nodes.Err(); err != nil || uint64(len(keys)) != before+600 {
				t.Errorf("the copy has %d keys (%v), want %d", len(keys), err, before+600)
			}
			nodes.Close()
			src.Close()
			closeClone()
		})
	}
}

// fillNew4246 writes n nodes without a stored key into g.
func fillNew4246(t *testing.T, g *storeio.Graph, n int) {
	t.Helper()
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for range n {
			if _, err := tx.CreateNode(ctx, []string{"Later"}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestExportersReachNodesWithoutStoredKeys_4246: every writer, those of the formats without labels included, writes such a
// node, also when it only comes to it as the target of a relationship first.
func TestExportersReachNodesWithoutStoredKeys_4246(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openMem(t, varintMode, nil)
	var key string
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		src, _, err := tx.MergeNode(ctx, "src")
		if err != nil {
			return err
		}
		id, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		if key, _, err = tx.NodeKey(ctx, id); err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, src, id, paged.DefaultRelType, 1, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := synthkey.ParseDerived(key); !ok || !storeio.IsGeneratedKey(key) {
		t.Fatalf("the key %q is not a derived one", key)
	}
	for _, ex := range exporters {
		var b bytes.Buffer
		if err := ex.store(ctx, &b, g); err != nil || !bytes.Contains(b.Bytes(), []byte(key)) {
			t.Errorf("%s: %v; the file has no %q:\n%s", ex.name, err, key, b.Bytes())
		}
	}
}

// TestNodeScanWithoutStoredKeys_4246: a scan searches the tree of the keys once, also for nodes without a stored key.
func TestNodeScanWithoutStoredKeys_4246(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openMem(t, varintMode, nil)
	fill4246(t, g, 2000)
	src, err := storeio.Open(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	seen := 0
	nodes := src.Nodes(ctx)
	for nodes.Next(ctx) {
		want, ok, err := g.UserKeys().KeyOf(ctx, nodes.ID())
		if err != nil || !ok || nodes.Key() != want {
			t.Fatalf("node %d has the key %q, a look-up gives %q (%v, %v)", nodes.ID(), nodes.Key(), want, ok, err)
		}
		seen++
	}
	if err := nodes.Err(); err != nil {
		t.Fatal(err)
	}
	nodes.Close()
	if l := src.Lookups(); uint64(seen) != order(t, g) || l.Descents > 2 {
		t.Errorf("%d nodes scanned with %d descents, the store has %d", seen, l.Descents, order(t, g))
	}
}
