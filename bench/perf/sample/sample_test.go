package sample

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestParseAndAggregate: configuration and benchmark lines parse; repeated
// names fold into one line (iterations summed, per-op pooled, rates pooled
// over total time, other units iteration-weighted); a single line is kept.
func TestParseAndAggregate(t *testing.T) {
	t.Parallel()
	in := "goos: darwin\npkg: x\nnot config\nBenchmarkA\t10\t100 ns/op\t1000 it/s\t5 p50-ns\n" +
		"BenchmarkA\t30\t200 ns/op\t3000 it/s\t9 p50-ns\nBenchmarkB-10\t7\t1.5 ns/op\nBenchmarkBad x\nPASS\n"
	bf, err := parseBench(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(bf.config) != 2 || bf.config[0] != [2]string{"goos", "darwin"} || len(bf.lines) != 3 {
		t.Fatalf("parsed %+v", bf)
	}
	keys, lines := aggregate(bf.lines)
	if strings.Join(keys, ",") != "BenchmarkA,BenchmarkB-10" {
		t.Fatalf("keys %v", keys)
	}
	a := lines["BenchmarkA"]
	// ns/op: (10*100 + 30*200)/40 = 175; it/s: 40 / (10/1000 + 30/3000) = 2000;
	// p50-ns: (10*5 + 30*9)/40 = 8.
	want := []metric{{175, "ns/op"}, {2000, "it/s"}, {8, "p50-ns"}}
	if a.iters != 40 || len(a.metrics) != 3 {
		t.Fatalf("A = %+v", a)
	}
	for i, m := range want {
		if a.metrics[i] != m {
			t.Errorf("A metric %d = %+v, want %+v", i, a.metrics[i], m)
		}
	}
	if b := lines["BenchmarkB-10"]; b.format() != "BenchmarkB-10\t7\t1.5 ns/op" {
		t.Errorf("B = %q", b.format())
	}
}

func TestABBA(t *testing.T) {
	t.Parallel()
	for n, want := range map[int]string{1: "AB", 2: "ABBA", 3: "ABBAAB", 4: "ABBAABBA"} {
		if got := orderString(abba(n)); got != want {
			t.Errorf("abba(%d) = %s, want %s", n, got, want)
		}
	}
}

func proc(label string, cfg [][2]string, work map[string]work, fixtures map[string]any) *procOut {
	po := &procOut{label: label, config: cfg, work: work, lines: map[string]benchLine{},
		header: &report.Header{ScriptSHA256: "s", Fixtures: fixtures}}
	for k := range work {
		po.keys = append(po.keys, k)
		po.lines[k] = benchLine{name: k, iters: 1}
	}
	return po
}

// TestDiffProcs names the first difference: count, digest, a missing or an
// extra key, the script, a fixture's logical fingerprint; physical layout
// differences are notes only.
func TestDiffProcs(t *testing.T) {
	t.Parallel()
	fx := func(logical, files string) map[string]any {
		return map[string]any{"f": map[string]any{"logical": logical, "files": files}}
	}
	a := proc("a", nil, map[string]work{"K": {1, 2}}, fx("1", "x"))
	cases := []struct {
		name  string
		b     *procOut
		extra bool
		want  string
	}{
		{"same", proc("b", nil, map[string]work{"K": {1, 2}}, fx("1", "x")), true, ""},
		{"count", proc("b", nil, map[string]work{"K": {3, 2}}, fx("1", "x")), true, "key K: count 1 in a, 3 in b"},
		{"digest", proc("b", nil, map[string]work{"K": {1, 9}}, fx("1", "x")), true, "key K: digest 2 in a, 9 in b"},
		{"missing", proc("b", nil, map[string]work{}, fx("1", "x")), false, "key K ran in a but is absent from b"},
		{"extra fatal", proc("b", nil, map[string]work{"K": {1, 2}, "L": {1, 1}}, fx("1", "x")), true, "key L ran in b but is absent from a"},
		{"extra allowed", proc("b", nil, map[string]work{"K": {1, 2}, "L": {1, 1}}, fx("1", "x")), false, ""},
		{"logical", proc("b", nil, map[string]work{"K": {1, 2}}, fx("2", "x")), true, "fixture f: logical fingerprint 1 in a, 2 in b"},
		{"physical", proc("b", nil, map[string]work{"K": {1, 2}}, fx("1", "y")), true, ""},
	}
	for _, c := range cases {
		if got := diffProcs(a, c.b, c.extra); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	script := proc("b", nil, map[string]work{"K": {1, 2}}, fx("1", "x"))
	script.header.ScriptSHA256 = "t"
	if got := diffProcs(a, script, true); !strings.HasPrefix(got, "script sha256") {
		t.Errorf("script: %q", got)
	}
	if _, notes := fixtureDiff(a, cases[7].b); len(notes) != 1 {
		t.Errorf("physical difference gave notes %v", notes)
	}
}

func TestCommonConfig(t *testing.T) {
	t.Parallel()
	a := proc("a", [][2]string{{"goos", "x"}, {"commit", "1"}, {"pkg", "p"}}, nil, nil)
	b := proc("b", [][2]string{{"goos", "x"}, {"commit", "2"}, {"pkg", "p"}}, nil, nil)
	got := commonConfig([]*procOut{a, b})
	if len(got) != 2 || got[0][0] != "goos" || got[1][0] != "pkg" {
		t.Errorf("commonConfig = %v", got)
	}
}

// TestWarmup: one row per task and round, the median across processes, and
// the round-over-round change.
func TestWarmup(t *testing.T) {
	t.Parallel()
	mk := func(ns0, ns1 float64) *procOut {
		lines := []benchLine{
			{name: "BenchmarkPerf/s/T/round=0/w=1", iters: 1, metrics: []metric{{ns0, "ns/op"}}},
			{name: "BenchmarkPerf/s/T/round=1/w=4", iters: 1, metrics: []metric{{ns1, "ns/op"}}},
		}
		po := &procOut{}
		po.keys, po.lines = aggregate(lines)
		return po
	}
	path := filepath.Join(testbin.TempDir(t), "warmup.tsv")
	if err := writeWarmup(path, []*procOut{mk(100, 50), mk(300, 70), mk(200, 60)}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	want := "task\tround\tprocesses\tmedian_ns_per_op\tchange_pct\n" +
		"BenchmarkPerf/s/T\t0\t3\t200\t-\nBenchmarkPerf/s/T\t1\t3\t60\t-70.00\n"
	if string(b) != want {
		t.Errorf("warmup.tsv:\n%s\nwant:\n%s", b, want)
	}
}

// TestParseStatCSV reads a two-file benchstat CSV table.
func TestParseStatCSV(t *testing.T) {
	t.Parallel()
	in := "goos: darwin\n,base.txt,,cand.txt,,,\n,sec/op,CI,sec/op,CI,vs base,P\n" +
		"\"A/x=1,y=2\",2e-05,0%,4e-05,3%,+100.00%,p=0.002 n=6\nB,1,0%,1.01,0%,~,p=0.400 n=6\ngeomean,1,,2,,+1%,\n\n" +
		",base.txt,,cand.txt,,,\n,it/s,CI,it/s,CI,vs base,P\nA,100,0%,50,0%,-50.00%,p=0.002 n=6\n"
	rows, err := parseStatCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows %+v", rows)
	}
	if r := rows[0]; r.name != "A/x=1,y=2" || r.unit != "sec/op" || !r.sig || r.delta() != 100 || !r.worse() {
		t.Errorf("row 0 %+v", r)
	}
	if r := rows[1]; r.sig {
		t.Errorf("row 1 %+v significant", r)
	}
	if r := rows[2]; r.unit != "it/s" || !r.worse() {
		t.Errorf("row 2 %+v: a lower rate is worse", r)
	}
}

// TestDiffProcsSkipsVariableKeys: a key marked variable in either process is
// skipped (count, digest, presence) and still named in the note; a count
// change on an unmarked key is still a difference.
func TestDiffProcsSkipsVariableKeys(t *testing.T) {
	t.Parallel()
	mk := func(label string, w map[string]work, variable ...string) *procOut {
		po := proc(label, nil, w, nil)
		po.variable = map[string]bool{}
		for _, k := range variable {
			po.variable[k] = true
		}
		return po
	}
	a := mk("a", map[string]work{"K": {1, 2}, "V": {5, 7}, "W": {1, 1}}, "V", "W")
	cases := []struct {
		name string
		b    *procOut
		want string
	}{
		{"variable count and digest", mk("b", map[string]work{"K": {1, 2}, "V": {9, 3}, "W": {1, 1}}, "V", "W"), ""},
		{"variable key absent", mk("b", map[string]work{"K": {1, 2}, "V": {9, 3}}, "V"), ""},
		{"variable key extra", mk("b", map[string]work{"K": {1, 2}, "V": {5, 7}, "W": {1, 1}, "X": {4, 4}}, "V", "W", "X"), ""},
		{"unmarked count", mk("b", map[string]work{"K": {2, 2}, "V": {5, 7}, "W": {1, 1}}, "V", "W"), "key K: count 1 in a, 2 in b"},
		{"unmarked extra", mk("b", map[string]work{"K": {1, 2}, "V": {5, 7}, "W": {1, 1}, "Y": {1, 1}}, "V", "W"), "key Y ran in b but is absent from a"},
	}
	for _, c := range cases {
		if got := diffProcs(a, c.b, true); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if note := variableNote([]*procOut{a, cases[2].b}); !strings.Contains(note, "3 variable-work key(s)") || !strings.Contains(note, "first V") {
		t.Errorf("variableNote = %q", note)
	}
	if note := variableNote([]*procOut{proc("c", nil, map[string]work{"K": {1, 2}}, nil)}); note != "" {
		t.Errorf("variableNote without variable keys = %q", note)
	}
}
