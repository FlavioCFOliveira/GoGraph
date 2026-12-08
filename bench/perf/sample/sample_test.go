package sample

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	perfscript "github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestParseAndAggregate: configuration and benchmark lines parse; repeated
// names fold into one line (iterations summed, per-op pooled, rates pooled
// as total amount over total time); a unit that cannot be pooled exactly (a
// percentile) is dropped, never averaged (audit C6); a single line is kept.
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
	// ns/op: (10*100 + 30*200)/40 = 175; the lines ran 10*100 = 1000 ns and
	// 30*200 = 6000 ns, so it/s = (1000*1000 + 3000*6000) / 7000.
	want := []metric{{175, "ns/op"}, {(1000*1000 + 3000*6000) / 7000.0, "it/s"}}
	if a.iters != 40 || len(a.metrics) != 2 {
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
		"BenchmarkPerf/s/T\t0\t3\t200\t-\nBenchmarkPerf/s/T\t1\t3\t60\t-70\n"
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
	if r := rows[0]; r.name != "A/x=1,y=2" || r.unit != "sec/op" || !r.sig || r.delta().Cmp(big.NewRat(100, 1)) != 0 || !r.worse() {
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

// TestProcessesTSVIsExact is the regression test of audit C22: wall_s is the
// exact float64 of the nanosecond duration over 1e9, and the load average is
// not rounded.
func TestProcessesTSVIsExact(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testbin.TempDir(t), "processes.tsv")
	wall := 1234567891 * time.Nanosecond
	res := []procResult{{label: "p1", binary: "b", wall: wall, peakRSS: 7, loadBefore: []float64{1.23456}, loadAfter: []float64{2.5}}}
	if err := writeProcesses(path, &Config{GOMAXPROCS: 1, GOGC: "100", GOMEMLIMIT: "off"}, res); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	f := strings.Split(lines[2], "\t")
	v, err := strconv.ParseFloat(f[3], 64)
	if err != nil || v != float64(wall.Nanoseconds())/1e9 || f[5] != "1.23456" {
		t.Fatalf("row %q: wall_s %v (want %v), load %q", lines[2], v, float64(wall.Nanoseconds())/1e9, f[5])
	}
}

// TestCompareMDNeverClaimsNoChangeWithTooFewSamples is the regression test of
// audit C16: with fewer than MinCompareSamples processes per side compare.md
// states that no difference can be detected, never "No key changed".
func TestCompareMDNeverClaimsNoChangeWithTooFewSamples(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testbin.TempDir(t), "compare.md")
	rows := []statRow{{unit: "sec/op", name: "A", base: big.NewRat(100, 1), cand: big.NewRat(200, 1), sig: false, p: "p=0.100 n=3"}}
	if err := writeCompareMD(path, &compareReport{title: "t", n: 3, order: "ABBAAB"}, rows); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "No key changed") || !strings.Contains(string(b), "Insufficient samples") {
		t.Fatalf("compare.md with n=3:\n%s", b)
	}
}

// TestCompareMDIsExact is the regression test of the no-rounding rule of rmp
// #3284 (it replaces audit R5's 4-significant-digit rule), end to end through
// benchstat: compare.md writes the medians recorded in base.txt and cand.txt
// in their own unit, digit for digit, the exact delta and the exact p-value,
// never benchstat's seconds-scaled values (1.6895849999999998e-04 s), never a
// rounded figure (0.000169, +0.6164 %, p=0.002); and a benchstat row that
// disagrees with the files fails the comparison.
func TestCompareMDIsExact(t *testing.T) {
	t.Parallel()
	bin, err := FindBenchstat("")
	if err != nil {
		t.Skip("benchstat not found")
	}
	dir := testbin.TempDir(t)
	var base, cand strings.Builder
	base.WriteString("goos: darwin\n")
	cand.WriteString("goos: darwin\n")
	// Fully separated sides of 6: p = 2/C(12,6) = 1/462 for every unit.
	for i, v := range []string{"168957", "168958", "168958", "168959", "168959", "168960"} {
		fmt.Fprintf(&base, "BenchmarkPerf/s/A-8\t10\t%s ns/op\t%d p50-ns\t%s it/s\t1.%d MB/s\n", v, 3+i, []string{"12", "12.25", "12.5", "12.75", "13", "13.25"}[i], 1+i)
		fmt.Fprintf(&cand, "BenchmarkPerf/s/A-8\t10\t%s ns/op\t%d p50-ns\t%s it/s\t2.%d MB/s\n", []string{"170000", "170000.5", "170001", "170001.5", "170002", "170003"}[i], 13+i, []string{"10", "10.25", "10.5", "10.75", "11", "11.25"}[i], 1+i)
	}
	for f, c := range map[string]string{"base.txt": base.String(), "cand.txt": cand.String()} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := benchstat(context.Background(), bin, dir, "-format", "csv", "base.txt", "cand.txt")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := parseStatCSV(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if err := exactRows(dir, rows); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "compare.md")
	if err := writeCompareMD(path, &compareReport{title: "t", n: 6, order: "ABBAAB"}, rows); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	// Expected values: Python fractions → float → repr where non-terminating.
	const p = "p=0.0021645021645021645 n=6" // 1/462
	for _, want := range []string{
		"| `Perf/s/A-8` | ns/op | 168958.5 | 170001.25 | +0.617163386275328% | " + p + " | yes |",
		"| `Perf/s/A-8` | p50-ns | 5.5 | 15.5 | +181.8181818181818% | " + p + " | yes |",
		"| `Perf/s/A-8` | it/s | 12.625 | 10.625 | -15.841584158415841% | " + p + " | yes |",
		"| `Perf/s/A-8` | MB/s | 1.35 | 2.35 | +74.07407407407408% | " + p + " | yes |",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("compare.md lacks %q:\n%s", want, b)
		}
	}
	for _, bad := range []string{"e-0", "0.000169", "p=0.002 ", "00000000000", "99999999999"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("compare.md holds a scaled, rounded or noisy figure %q:\n%s", bad, b)
		}
	}
	// A benchstat median or p that disagrees with the recorded values fails.
	rows2, _ := parseStatCSV(bytes.NewReader(out))
	rows2[0].base = new(big.Rat).Mul(rows2[0].base, big.NewRat(2, 1))
	if err := exactRows(dir, rows2[:1]); !errors.Is(err, ErrBenchstat) {
		t.Fatalf("exactRows with a disagreeing median = %v, want ErrBenchstat", err)
	}
	rows3, _ := parseStatCSV(bytes.NewReader(out))
	rows3[0].p = "p=0.400 n=6"
	if err := exactRows(dir, rows3[:1]); !errors.Is(err, ErrBenchstat) {
		t.Fatalf("exactRows with a disagreeing p = %v, want ErrBenchstat", err)
	}
}

// TestBenchstatUnit pins the port of benchunit's unit tidying.
func TestBenchstatUnit(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in, want string
		f        float64
	}{
		{"ns/op", "sec/op", 1e-9}, {"MB/s", "B/s", 1e6}, {"B/op", "B/op", 1}, {"p50-ns", "p50-sec", 1e-9},
		{"sampled-p999-ns", "sampled-p999-sec", 1e-9}, {"op/ns", "op/ns", 1}, {"it/s", "it/s", 1}, {"elapsed-ns", "elapsed-sec", 1e-9},
	} {
		if got, f := benchstatUnit(c.in); got != c.want || f != c.f {
			t.Errorf("benchstatUnit(%q) = %q, %v; want %q, %v", c.in, got, f, c.want, c.f)
		}
	}
}

// TestReadPerfOutPoolsRecordsExactly is the regression test of audit C6 and
// C7 at the sample level: a key with several records in one process is
// pooled from its raw records (summed counts and times, merged sample sets).
func TestReadPerfOutPoolsRecordsExactly(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(testbin.TempDir(t), "run")
	s := newRunSink(t, dir)
	fast, slow := new(stats.Samples), new(stats.Samples)
	for i := range 40 {
		fast.Record(126_000 + int64(i))
		slow.Record(5_664_000 + int64(i))
	}
	for _, r := range []perf.Record{
		{Path: "Mix", Task: "Mix", Unit: "hit", Parent: -1, Count: 0, ElapsedNs: 1_000_000},
		{Path: "Mix", Task: "Mix", Unit: "hit", Parent: -1, Count: 10, ElapsedNs: 10_000_000},
		{Path: "H", Task: "H", Unit: "op", Parent: -1, Count: 40, ElapsedNs: 5e6, Latency: fast, LatencyEvery: 1},
		{Path: "H", Task: "H", Unit: "op", Parent: -1, Count: 40, ElapsedNs: 2.3e8, Latency: slow, LatencyEvery: 1},
	} {
		if err := s.Emit(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(report.StatusOK, nil); err != nil {
		t.Fatal(err)
	}
	po, err := readPerfOut(dir, "p1")
	if err != nil {
		t.Fatal(err)
	}
	// The merged set is 126000..126039 then 5664000..5664039: exact ranks 40,
	// 80 and 80 of 80 (expected/op only for the "execution" unit).
	want := map[string]map[string]float64{
		"Mix": {"ns/op": 11e6 / 10, "hit/s": 10 * 1e9 / 11e6},
		"H": {"ns/op": 2.35e8 / 80, "op/s": 80 * 1e9 / 2.35e8, "p50-ns": 126_039,
			"p99-ns": 5_664_039, "p999-ns": 5_664_039, "max-ns": 5_664_039},
	}
	if len(po.keys) != 2 {
		t.Fatalf("keys %v", po.keys)
	}
	for _, k := range po.keys {
		head, _, _ := strings.Cut(k, "/round=")
		task := head[strings.LastIndexByte(head, '/')+1:]
		bl, w := po.lines[k], want[task]
		if len(bl.metrics) != len(w) {
			t.Fatalf("%s: %v, want %v", task, bl.metrics, w)
		}
		for _, m := range bl.metrics {
			if m.v != w[m.unit] {
				t.Errorf("%s %s = %v, want %v", task, m.unit, m.v, w[m.unit])
			}
		}
	}
}

// newRunSink opens a report sink in dir for a one-task plan.
func newRunSink(t *testing.T, dir string) *report.Sink {
	t.Helper()
	reg := perf.NewRegistry()
	if err := reg.Register(&perf.TaskType{Name: "X", Unit: "op", New: func(perf.Params) (perf.Task, error) { return nil, nil }}); err != nil {
		t.Fatal(err)
	}
	src := "X\n"
	sc, err := perfscript.Parse("pool.bench", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	pl, err := perf.Bind(sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	s, err := report.NewSink(&report.Options{Dir: dir, Script: sc, Source: []byte(src), Plan: pl, DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
