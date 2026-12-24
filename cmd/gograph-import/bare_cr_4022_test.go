package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/csvguard"
)

// TestRun_RefusesBareCRLineEnds_4022: a file whose lines end in CR alone was read as one
// header row, so the import published a store without its rows and reported success.
func TestRun_RefusesBareCRLineEnds_4022(t *testing.T) {
	t.Parallel()
	const nodes, edges = "id,name\nn1,a\nn2,b\nn3,c\n", "src,dst,since\nn1,n2,2020\nn2,n3,2021\n"
	cr := func(s string) string { return string(bytes.ReplaceAll([]byte(s), []byte("\n"), []byte("\r"))) }
	for name, c := range map[string]struct {
		nodes, edges string
		bad          bool
	}{
		"nodes":     {cr(nodes), edges, true},
		"edges":     {nodes, cr(edges), true},
		"last line": {nodes, "src,dst\r\nn1,n2\rn2,n3\r\n", true},
		"CR LF":     {nodes, string(bytes.ReplaceAll([]byte(edges), []byte("\n"), []byte("\r\n"))), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			dir := filepath.Join(work, "store")
			err := run([]string{
				"-store", dir, "-nodes", writeFile(t, work, "nodes.csv", c.nodes), "-edges", writeFile(t, work, "edges.csv", c.edges),
			}, &bytes.Buffer{})
			if errors.Is(err, csvguard.ErrBareCR) != c.bad || !c.bad && err != nil {
				t.Fatalf("%v, want refused %t", err, c.bad)
			}
			if c.bad {
				assertNoLeftovers(t, work, "nodes.csv", "edges.csv")
				return
			}
			if n, r := openStore(t, dir).order(t); n != 3 || r != 2 {
				t.Fatalf("%d nodes and %d relationships, want 3 and 2", n, r)
			}
		})
	}
}
