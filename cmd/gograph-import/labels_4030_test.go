package main

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestLabelSet compares the set with a plain list on both sides of the change to a map.
func TestLabelSet(t *testing.T) {
	r := testfw.Begin(t).Rand()
	var s labelSet
	for range 50 {
		var want []string
		names := 1 + r.IntN(4*fewLabels)
		for range r.IntN(200) {
			l := strconv.Itoa(r.IntN(names))
			if !slices.Contains(want, l) {
				want = append(want, l)
			}
			s.add([]byte(l))
		}
		if !slices.Equal(s.list, want) {
			t.Fatalf("the set holds %v, want %v", s.list, want)
		}
		s.reset()
	}
}

// TestRun_ManyLabelsOfOneKey_4030: each label was compared with all labels of its key,
// so 240,000 rows of 10 bytes took 108 s.
func TestRun_ManyLabelsOfOneKey_4030(t *testing.T) {
	testfw.Begin(t)
	rows := func(n int) string {
		var b strings.Builder
		b.WriteString("id,l\n")
		for i := range n {
			fmt.Fprintf(&b, "n1,L%d\n", i%maxNodeLabels)
		}
		for i := n; i > maxNodeLabels; i-- { // more names than a node can hold
			fmt.Fprintf(&b, "n1,M%d\n", i)
		}
		return b.String()
	}
	for _, c := range []struct {
		name string
		rows int
		fail bool
	}{{"at the limit", maxNodeLabels, false}, {"over the limit", 2 * maxNodeLabels, true}} {
		work := t.TempDir()
		begin := time.Now()
		err := run([]string{"-store", work + "/store", "-nodes", writeFile(t, work, "nodes.csv", rows(c.rows)), "-node-labels", "l"}, &bytes.Buffer{})
		if took := time.Since(begin); took > 20*time.Second {
			t.Errorf("%s: %v", c.name, took)
		}
		if c.fail != (err != nil) || c.fail && !strings.Contains(err.Error(), `node "n1" has more than 65535 labels`) {
			t.Fatalf("%s: %v, want refused %t", c.name, err, c.fail)
		}
		if c.fail {
			assertNoLeftovers(t, work, "nodes.csv")
		}
	}
}

// TestRun_MissingColumnListsFewNames_4030: the error held the whole header.
func TestRun_MissingColumnListsFewNames_4030(t *testing.T) {
	testfw.Begin(t)
	wide := strings.TrimSuffix(strings.Repeat(strings.Repeat("é", 30)+",", 5000), ",") + "\n"
	for name, c := range map[string]struct {
		nodes, edges string
		args         []string
		want         string
	}{
		"key":         {nodes: wide, want: "5000 in all"},
		"label":       {nodes: "id," + wide, args: []string{"-node-labels", "nope"}, want: "5001 in all"},
		"edges":       {nodes: "id\nn1\n", edges: wide, want: "5000 in all"},
		"few columns": {nodes: "a,b\n", want: `(columns: "a", "b")`},
	} {
		work := t.TempDir()
		args := append([]string{"-store", work + "/store", "-nodes", writeFile(t, work, "nodes.csv", c.nodes)}, c.args...)
		if c.edges != "" {
			args = append(args, "-edges", writeFile(t, work, "edges.csv", c.edges))
		}
		err := run(args, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), c.want) || len(err.Error()) > 1000 {
			t.Errorf("%s: %.1200v, want at most 1000 bytes with %q", name, err, c.want)
		}
	}
}
