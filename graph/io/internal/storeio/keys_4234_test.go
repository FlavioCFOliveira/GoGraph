package storeio_test

// keys_4234_test.go — the user keys an export reads (rmp #4234).

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// keyedGraph returns a store of n nodes in several transactions, a relationship from each to the
// next, some keys too long for a leaf of the tree, and gaps where nodes were deleted.
func keyedGraph(t *testing.T, n int) *storeio.Graph {
	t.Helper()
	ctx := t.Context()
	g := openMem(t, varintMode, nil)
	for from := 0; from < n; from += 500 {
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			var last uint64
			for i := from; i < min(from+500, n); i++ {
				key := fmt.Sprintf("k%d", i)
				if i%97 == 5 {
					key += strings.Repeat("long", 1500)
				}
				id, _, err := tx.MergeNode(ctx, key)
				if err != nil {
					return err
				}
				if i%11 == 3 {
					if err := tx.DeleteNode(ctx, id); err != nil {
						return err
					}
					continue
				}
				if last != 0 {
					if _, err := tx.CreateRel(ctx, last, id, paged.DefaultRelType, int64(i), nil); err != nil {
						return err
					}
				}
				last = id
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	return g
}

// The keys of a node scan are those of single look-ups, and it descends the tree a fixed number
// of times, however many nodes there are.
func TestNodeScanKeys_4234(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	var descents []int
	for _, n := range []int{50, 5000} {
		g := keyedGraph(t, n)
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
				t.Fatalf("node %d: key %q, want %q (%t, %v)", nodes.ID(), nodes.Key(), want, ok, err)
			}
			seen++
		}
		if err := nodes.Err(); err != nil {
			t.Fatal(err)
		}
		nodes.Close()
		l := src.Lookups()
		if uint64(seen) != order(t, g) || l.Keys != seen {
			t.Errorf("%d nodes scanned with %d keys, the store has %d", seen, l.Keys, order(t, g))
		}
		descents = append(descents, l.Descents)
	}
	if descents[0] != descents[1] || descents[0] > 2 {
		t.Errorf("descents of the key tree: %v for 50 and for 5000 nodes", descents)
	}
}

// A pass without keys and the check for losses read no key and no weight.
func TestPassesWithoutKeys_4234(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := keyedGraph(t, 1000)
	src, err := storeio.Open(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.CheckLoss(ctx, true); err != nil {
		t.Fatal(err)
	}
	l := src.Lookups()
	if l.Keys != 0 || l.Weights != 0 || uint64(l.KeyTests) != order(t, g) || l.Descents > 2 {
		t.Errorf("CheckLoss made the look-ups %+v over %d nodes", l, order(t, g))
	}
	rels := 0
	nodes := src.NodesWithoutKeys(ctx)
	defer nodes.Close()
	for nodes.Next(ctx) {
		if err := src.OutRelTypes(ctx, nodes.ID(), func(*storeio.Rel) error { rels++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := nodes.Err(); err != nil {
		t.Fatal(err)
	}
	if l := src.Lookups(); rels == 0 || l.Keys != 0 || l.Weights != 0 {
		t.Errorf("a pass over %d relationships made the look-ups %+v", rels, l)
	}
}

// GraphML refuses a node without a key before it writes the first byte, wherever the node is.
func TestUnkeyedNodeBeforeFirstByte_4234(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	for _, asTarget := range []bool{false, true} {
		for _, labels := range [][]string{nil, {"Anon"}} {
			g := keyedGraph(t, 300)
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				id, err := tx.CreateNode(ctx, labels, nil)
				if err != nil || !asTarget {
					return err
				}
				first, _, err := tx.MergeNode(ctx, "k0")
				if err == nil {
					_, err = tx.CreateRel(ctx, first, id, paged.DefaultRelType, 1, nil)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			for name, write := range map[string]func(io.Writer) error{
				"plain":      func(w io.Writer) error { return graphml.WriteStoreCtx(ctx, w, g) },
				"properties": func(w io.Writer) error { return graphml.WriteStoreWithPropsCtx(ctx, w, g) },
			} {
				var b bytes.Buffer
				if err := write(&b); !errors.Is(err, storeio.ErrUnkeyedNode) || b.Len() != 0 {
					t.Errorf("%s, target %t, labels %v: %v after %d bytes, want ErrUnkeyedNode after none", name, asTarget, labels, err, b.Len())
				}
			}
		}
	}
}
