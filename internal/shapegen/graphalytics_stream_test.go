package shapegen

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// writeGraphalyticsFixture writes a two-file dataset "g" into a temp dir.
func writeGraphalyticsFixture(t *testing.T, v, e, props string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"g.v": v, "g.e": e, "g.properties": props} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestReadGraphalyticsStream reads properties, sorted vertices and weighted
// and unweighted edges from a hand-written dataset.
func TestReadGraphalyticsStream(t *testing.T) {
	dir := writeGraphalyticsFixture(t, "3\n1\n\n2\n", "1 2 0.5\n2 3\n", "# c\ngraph.g.directed = false\ngraph.g.pr.num-iterations = 2\nother.key = x\n")
	props, err := ReadGraphalyticsProperties(dir, "g")
	if err != nil {
		t.Fatal(err)
	}
	if props["directed"] != "false" || props["pr.num-iterations"] != "2" || len(props) != 2 {
		t.Fatalf("properties %v", props)
	}
	ids, err := ReadGraphalyticsVertices(dir, "g")
	if err != nil || !slices.Equal(ids, []int64{1, 2, 3}) {
		t.Fatalf("vertices %v, %v", ids, err)
	}
	type edge struct {
		s, d int64
		w    float64
		ok   bool
	}
	var got []edge
	if err := ReadGraphalyticsEdges(dir, "g", func(s, d int64, w float64, ok bool) error {
		got = append(got, edge{s, d, w, ok})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []edge{{1, 2, 0.5, true}, {2, 3, 1, false}}) {
		t.Fatalf("edges %v", got)
	}
}

// TestReadGraphalyticsStreamErrors rejects a repeated vertex, a malformed
// edge and a stop requested by the callback.
func TestReadGraphalyticsStreamErrors(t *testing.T) {
	dir := writeGraphalyticsFixture(t, "1\n1\n", "1\n", "")
	if _, err := ReadGraphalyticsVertices(dir, "g"); err == nil {
		t.Fatal("repeated vertex accepted")
	}
	if err := ReadGraphalyticsEdges(dir, "g", func(int64, int64, float64, bool) error { return nil }); err == nil {
		t.Fatal("one-field edge accepted")
	}
	dir = writeGraphalyticsFixture(t, "1\n", "1 1 x\n", "")
	if err := ReadGraphalyticsEdges(dir, "g", func(int64, int64, float64, bool) error { return nil }); err == nil {
		t.Fatal("non-numeric weight accepted")
	}
	stop := errors.New("stop")
	dir = writeGraphalyticsFixture(t, "1\n", "1 1\n", "")
	if err := ReadGraphalyticsEdges(dir, "g", func(int64, int64, float64, bool) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("callback error %v", err)
	}
	if _, err := GraphalyticsDir("no-such-dataset", t.TempDir()); !errors.Is(err, ErrGraphalyticsUnknownDataset) {
		t.Fatalf("unknown dataset: %v", err)
	}
}
