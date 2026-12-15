package execution

import (
	"flag"
	"os"
	"testing"
)

// TestReadBodyReleasesItsFixture is the regression test of the
// BenchmarkReadBody fixture leak (rmp #3484): the benchmark opened a memory
// fixture (a paged store under TMPDIR) and closed only the engine, so the
// store stayed open and its fixture-mem-* directory stayed on disk after the
// benchmark returned. The benchmark runs once per sub-benchmark with TMPDIR
// pointed at an empty directory, which must be empty again afterwards.
func TestReadBodyReleasesItsFixture(t *testing.T) {
	bt := flag.Lookup("test.benchtime")
	if bt == nil {
		t.Fatal("test.benchtime flag not registered")
	}
	old := bt.Value.String()
	if err := flag.Set("test.benchtime", "1x"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = flag.Set("test.benchtime", old) })

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	res := testing.Benchmark(BenchmarkReadBody)
	if res.N == 0 {
		t.Fatal("BenchmarkReadBody did not run (failed or skipped)")
	}
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("left behind in TMPDIR after BenchmarkReadBody: %s", e.Name())
	}
}
