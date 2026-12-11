package benchseed

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// unseededBaseline is the RATCHET: the number of unseeded-randomness findings
// in benchmark code across the module, measured when the gate was introduced
// (task #3260). It must only ever be lowered. A new finding must be fixed with
// a constant seed (rand.New(rand.NewSource(<const>)) or rand.NewPCG(<const>,
// <const>)), never waved past by raising this constant.
const unseededBaseline = 0

// repoRoot walks up from the test's working directory to the module root.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the working directory")
		}
		dir = parent
	}
}

func lines(fs []Finding) string {
	var b strings.Builder
	for _, f := range fs {
		b.WriteString("\n  " + f.String())
	}
	return b.String()
}

// TestUnseededRatchet fails when the finding count rises above the baseline and
// names the file:line of every finding.
func TestUnseededRatchet(t *testing.T) {
	fs, err := Scan(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) > unseededBaseline {
		t.Errorf("unseeded randomness findings = %d, exceeds unseededBaseline = %d.\n"+
			"Benchmark inputs must be reproducible: use a constant seed. Do NOT raise the baseline.\nFindings:%s",
			len(fs), unseededBaseline, lines(fs))
	}
}

// TestUnseededRatchetIsTight fails when the count dropped below the baseline,
// so the gain is locked in.
func TestUnseededRatchetIsTight(t *testing.T) {
	fs, err := Scan(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) < unseededBaseline {
		t.Errorf("findings = %d is below unseededBaseline = %d: lower the baseline to %d",
			len(fs), unseededBaseline, len(fs))
	}
}

// TestUnseededReport prints every finding; run with -v to measure the baseline.
func TestUnseededReport(t *testing.T) {
	fs, err := Scan(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("findings: %d (unseededBaseline = %d)%s", len(fs), unseededBaseline, lines(fs))
}

// wantKinds reads the "// want: kind" markers of a fixture, keyed by line.
func wantKinds(t *testing.T, file string) map[int]Kind {
	t.Helper()
	f, err := os.Open(file) //nolint:gosec // G304: fixture path from a glob
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want := map[int]Kind{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		if _, k, ok := strings.Cut(sc.Text(), "// want: "); ok {
			want[n] = Kind(strings.TrimSpace(k))
		}
	}
	return want
}

// TestFixtures classifies every fixture: positives flag exactly the marked
// lines with the marked kind; the constant-seed and non-benchmark fixtures
// flag nothing.
func TestFixtures(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "*_test.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no fixtures found: %v", err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			got, err := ScanFile(file, filepath.Base(file))
			if err != nil {
				t.Fatal(err)
			}
			want := wantKinds(t, file)
			gotLines := map[int]Kind{}
			for _, f := range got {
				gotLines[f.Line] = f.Kind
			}
			if fmt.Sprint(gotLines) != fmt.Sprint(want) {
				t.Errorf("findings by line = %v, want %v\n%s", gotLines, want, lines(got))
			}
		})
	}
	// Every rule has a positive fixture.
	seen := map[Kind]bool{}
	for _, file := range files {
		for _, k := range wantKinds(t, file) {
			seen[k] = true
		}
	}
	for _, k := range []Kind{KindGlobalCall, KindSeed, KindTimeSeed, KindCryptoRead} {
		if !seen[k] {
			t.Errorf("no positive fixture for rule %s", k)
		}
	}
}

// TestAddedCallFailsGate proves the gate names file:line: a rand.Intn call added
// to a benchmark file is found and formatted with its location, and a nested
// module is not scanned.
func TestAddedCallFailsGate(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const bench = "package p\n\nimport (\n\t\"math/rand\"\n\t\"testing\"\n)\n\nfunc BenchmarkX(b *testing.B) {\n\t_ = rand.Intn(3)\n}\n"
	write("pkg/x_test.go", bench)
	write("nested/go.mod", "module nested\n")
	write("nested/y_test.go", bench)
	fs, err := Scan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs) != 1 {
		t.Fatalf("findings = %d, want 1 (nested module excluded):%s", len(fs), lines(fs))
	}
	if got, want := fs[0].String(), "pkg/x_test.go:9: global-call rand.Intn"; got != want {
		t.Errorf("finding = %q, want %q", got, want)
	}
	if !sort.SliceIsSorted(fs, func(i, j int) bool { return fs[i].File < fs[j].File }) {
		t.Error("findings not sorted")
	}
}
