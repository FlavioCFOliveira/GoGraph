package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRun_GeneratedKeyTwice_4070: the rows of one key are one node, except for a key that
// Cypher generated, which names another node in every graph.
func TestRun_GeneratedKeyTwice_4070(t *testing.T) {
	testfw.Begin(t)
	for key, refused := range map[string]bool{"user": false, "__cx_1": true, "__cx_merge_1f": true, synthkey.Derived{Store: 1, ID: 2, Epoch: 3}.String(): true} {
		dir := t.TempDir()
		nodes, store := filepath.Join(dir, "n.csv"), filepath.Join(dir, "s")
		if err := os.WriteFile(nodes, []byte("id,label\n"+key+",P\nother,P\n"+key+",Q\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := run([]string{"-store", store, "-nodes", nodes, "-node-labels", "label"}, io.Discard)
		if (err != nil) != refused || refused && !strings.Contains(err.Error(), key) {
			t.Errorf("two rows of %q: %v, want refused %t", key, err, refused)
		}
		if _, serr := os.Stat(store); refused && serr == nil {
			t.Errorf("two rows of %q: the refused import left a store", key)
		}
	}
}
