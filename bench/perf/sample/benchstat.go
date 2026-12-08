package sample

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// FindBenchstat returns path when it is non-empty, else the benchstat binary
// on PATH, else $GOPATH/bin/benchstat or $HOME/go/bin/benchstat (where go
// install puts it), as scripts/bench_gate.sh looks it up.
func FindBenchstat(path string) (string, error) {
	if path != "" {
		return exec.LookPath(path)
	}
	if p, err := exec.LookPath("benchstat"); err == nil {
		return p, nil
	}
	var dirs []string
	if gp := os.Getenv("GOPATH"); gp != "" {
		dirs = append(dirs, filepath.Join(filepath.SplitList(gp)[0], "bin"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "go", "bin"))
	}
	for _, d := range dirs {
		p := filepath.Join(d, "benchstat")
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 { //nolint:gosec // G703: GOPATH and the home directory are the user's own
			return p, nil
		}
	}
	return "", errors.New("benchstat not found; install it with: go install golang.org/x/perf/cmd/benchstat@latest")
}

// runBenchstat runs benchstat with args in dir and writes its stdout to
// dir/out; file arguments are names inside dir, so the column titles stay
// short.
func runBenchstat(ctx context.Context, bin, dir, out string, args ...string) error {
	b, err := benchstat(ctx, bin, dir, args...)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, out), b, 0o600)
}

func benchstat(ctx context.Context, bin, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // G204: the benchstat binary on the caller's sample files
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("%w: %s %s: %w\n%s", ErrBenchstat, bin, strings.Join(args, " "), err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// statRow is one benchmark row of a two-file benchstat comparison. unit,
// base and cand are first benchstat's own (its unit scaled to seconds or
// bytes, its medians as it printed them); exactRows replaces them by the
// unit recorded in base.txt and cand.txt and the exact medians of the
// processes' exact values, so compare.md never prints a binary scaling
// artefact.
type statRow struct {
	unit, name string
	base, cand *big.Rat
	// sig is benchstat's verdict: the "vs base" column is not "~".
	sig bool
	p   string
}

// delta is the exact relative change from base to candidate, in percent, or
// nil when base is 0.
func (r *statRow) delta() *big.Rat {
	if r.base.Sign() == 0 {
		return nil
	}
	return pctChange(r.base, r.cand)
}

// worse reports whether the change is a regression: higher is better for
// rates ("x/s"), lower for everything else.
func (r *statRow) worse() bool {
	if isRate(r.unit) {
		return r.cand.Cmp(r.base) < 0
	}
	return r.cand.Cmp(r.base) > 0
}

// parseStatCSV reads benchstat -format csv output for two inputs: tables
// whose second header row is ",unit,CI,unit,CI,vs base,P", then one row per
// benchmark; geomean rows and rows without both medians are skipped.
func parseStatCSV(r io.Reader) ([]statRow, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.LazyQuotes = true
	var rows []statRow
	unit := ""
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: csv: %w", ErrBenchstat, err)
		}
		if len(rec) < 7 {
			unit = ""
			continue
		}
		if rec[0] == "" {
			if rec[5] == "vs base" {
				unit = rec[1]
			}
			continue
		}
		if unit == "" || rec[0] == "geomean" {
			continue
		}
		b, ok1 := new(big.Rat).SetString(rec[1])
		c, ok2 := new(big.Rat).SetString(rec[3])
		if !ok1 || !ok2 {
			continue
		}
		rows = append(rows, statRow{unit: unit, name: rec[0], base: b, cand: c, sig: rec[5] != "~" && rec[5] != "", p: rec[6]})
	}
}

// MinCompareSamples is the smallest number of processes per side with which
// benchstat's Mann-Whitney U test can reach significance at α = 0.05: with
// n = 3 per side the smallest two-sided p is 2/C(6,3) = 0.1 (audit C16).
const MinCompareSamples = 4

// ciSamples is the smallest sample count for which benchstat prints a 95 %
// confidence interval.
const ciSamples = 6

// compareReport is what compare.md states besides the rows.
type compareReport struct {
	title     string
	base      string
	cand      string
	n         int
	order     string
	env       []string
	notes     []string
	threshold float64
}

// writeComparison runs benchstat over base.txt and cand.txt in dir into
// compare.txt, and writes compare.md from its CSV form, with the medians
// recomputed exactly from the exact values of the processes those files
// were written from (sides, exactRows).
func writeComparison(ctx context.Context, bin, dir string, sides [2][]sampleGroup, rep *compareReport) error {
	if err := runBenchstat(ctx, bin, dir, "compare.txt", "base.txt", "cand.txt"); err != nil {
		return err
	}
	b, err := benchstat(ctx, bin, dir, "-format", "csv", "base.txt", "cand.txt")
	if err != nil {
		return err
	}
	rows, err := parseStatCSV(bytes.NewReader(b))
	if err != nil {
		return err
	}
	if err := exactRows(rows, sides); err != nil {
		return err
	}
	return writeCompareMD(filepath.Join(dir, "compare.md"), rep, rows)
}

// benchstatUnit returns the unit benchstat reports for a recorded unit and
// the factor it scales values by: "ns" components of the numerator become
// "sec" (×1e-9) and "MB" components "B" (×1e6). It is a port of
// golang.org/x/perf/benchunit tidyUnit (tidy.go and parse.go at
// v0.0.0-20261117185222-4febdb082b2c, BSD-3-Clause, Copyright 2009 The Go
// Authors), used only to match benchstat's rows to the recorded values.
func benchstatUnit(unit string) (string, float64) {
	switch unit {
	case "ns/op":
		return "sec/op", 1e-9
	case "MB/s":
		return "B/s", 1e6
	case "B/op", "allocs/op":
		return unit, 1
	}
	if !strings.Contains(unit, "ns") && !strings.Contains(unit, "MB") {
		return unit, 1
	}
	var out strings.Builder
	factor := 1.0
	denom := false
	for i := 0; i < len(unit); {
		c := unit[i]
		switch c {
		case '*':
			denom = false
		case '/':
			denom = true
		}
		if c == '*' || c == '/' || c == '-' || c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r' {
			out.WriteByte(c)
			i++
			continue
		}
		j := i
		for j < len(unit) && !strings.ContainsRune("*/- \t\n\v\f\r", rune(unit[j])) {
			j++
		}
		tok := unit[i:j]
		switch {
		case !denom && tok == "ns":
			tok, factor = "sec", factor/1e9
		case !denom && tok == "MB":
			tok, factor = "B", factor*1e6
		}
		out.WriteString(tok)
		i = j
	}
	return out.String(), factor
}

// centerTolerance bounds the relative difference accepted between
// benchstat's median and the exact median: benchstat scales by a power of ten
// in binary and interpolates its median with a float64 fraction, which moves
// the last few bits only.
const centerTolerance = 1e-9

// exactRows replaces every row's benchstat unit, medians, p-value and verdict
// by values computed from sides — the sample groups base.txt and cand.txt
// were written from (writeGroups), walked in the same order — in the
// recorded unit: the exact medians (the middle value, or the exact mean of
// the middle pair, of the processes' exact values, metric.exact, never their
// rounded bench-line values), the Mann-Whitney U test's p-value
// (stats.UTest, exact for benchstat's exact sizes) and its verdict at
// stats.CompareAlpha. Every value is cross-checked against benchstat's: a
// median that differs beyond centerTolerance, a p-value that differs from
// benchstat's printed one by more than its last printed digit's half unit, a
// different verdict, or a row that matches no recorded unit fails the
// comparison.
func exactRows(rows []statRow, sides [2][]sampleGroup) error {
	type key struct{ name, unit string }
	type recorded struct {
		unit   string
		factor float64
		n      int        // values recorded, finite or not
		vals   []*big.Rat // the finite ones
	}
	var recs [2]map[key]*recorded
	for s := range sides {
		recs[s] = make(map[key]*recorded)
		for _, g := range sides[s] {
			if len(g.outs) == 0 {
				continue
			}
			for _, o := range g.outs {
				for _, lk := range g.outs[0].keys {
					bl, ok := o.lines[lk]
					if !ok {
						continue
					}
					name := strings.TrimPrefix(bl.name, "Benchmark")
					for _, m := range bl.metrics {
						tu, f := benchstatUnit(m.unit)
						k := key{name, tu}
						rc := recs[s][k]
						if rc == nil {
							rc = &recorded{unit: m.unit, factor: f}
							recs[s][k] = rc
						}
						if rc.unit != m.unit {
							return fmt.Errorf("%w: %s: units %q and %q both read as %q", ErrBenchstat, name, rc.unit, m.unit, tu)
						}
						rc.n++
						if m.exact != nil {
							rc.vals = append(rc.vals, m.exact)
						}
					}
				}
			}
		}
	}
	for i := range rows {
		r := &rows[i]
		k := key{r.name, r.unit}
		b, c := recs[0][k], recs[1][k]
		if b == nil || c == nil {
			return fmt.Errorf("%w: %s %s matches no recorded unit", ErrBenchstat, r.name, r.unit)
		}
		bm, cm := medianOf(b.vals), medianOf(c.vals)
		if bm == nil || cm == nil {
			return fmt.Errorf("%w: %s %s has no finite value", ErrBenchstat, r.name, r.unit)
		}
		for _, x := range []struct{ got, exact *big.Rat }{{r.base, bm}, {r.cand, cm}} {
			g, _ := x.got.Float64()
			e, _ := x.exact.Float64()
			if e *= b.factor; math.Abs(g-e) > centerTolerance*math.Max(math.Abs(g), math.Abs(e)) {
				return fmt.Errorf("%w: %s %s: benchstat median %v disagrees with the exact median %s %s",
					ErrBenchstat, r.name, r.unit, g, stats.DecimalString(x.exact), b.unit)
			}
		}
		p, _ := stats.UTest(b.vals, c.vals)
		sig := p.Cmp(stats.RatOf(stats.CompareAlpha)) <= 0
		if err := checkP(r, p, sig, b.n, c.n); err != nil {
			return err
		}
		r.unit, r.base, r.cand = b.unit, bm, cm
		r.p, r.sig = stats.PString(p, b.n, c.n), sig
	}
	return nil
}

// checkP compares the exact p-value and verdict with benchstat's "p=0.002
// n=6" text and "vs base" verdict for row r: benchstat prints p with three
// decimals, so the two must differ by at most 0.0005; it omits p when it is
// 0, which the exact test never returns.
func checkP(r *statRow, p *big.Rat, sig bool, n1, n2 int) error {
	if sig != r.sig {
		return fmt.Errorf("%w: %s %s: exact p %s gives significance %v, benchstat %v", ErrBenchstat, r.name, r.unit, stats.DecimalString(p), sig, r.sig)
	}
	if !strings.HasSuffix(r.p, " "+stats.SizeLabel(n1, n2)) {
		return fmt.Errorf("%w: %s %s: benchstat reports %q, the files hold n=%d and %d", ErrBenchstat, r.name, r.unit, r.p, n1, n2)
	}
	ps, ok := strings.CutPrefix(r.p, "p=")
	if !ok {
		return fmt.Errorf("%w: %s %s: benchstat reports no p (%q), the exact p is %s", ErrBenchstat, r.name, r.unit, r.p, stats.DecimalString(p))
	}
	bp, ok := new(big.Rat).SetString(strings.Fields(ps)[0])
	if !ok {
		return fmt.Errorf("%w: %s %s: unreadable benchstat p %q", ErrBenchstat, r.name, r.unit, r.p)
	}
	d := new(big.Rat).Sub(p, bp)
	if d.Abs(d).Cmp(big.NewRat(1, 2000)) > 0 {
		return fmt.Errorf("%w: %s %s: exact p %s disagrees with benchstat's %s", ErrBenchstat, r.name, r.unit, stats.DecimalString(p), r.p)
	}
	return nil
}

func writeCompareMD(path string, rep *compareReport, rows []statRow) (err error) {
	f, err := os.Create(path) //nolint:gosec // G304: the caller's out directory
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriter(f)
	pf(w, "# %s\n\n", rep.title)
	pf(w, "* **Base:** %s\n* **Candidate:** %s\n", rep.base, rep.cand)
	pf(w, "* **Processes:** %d per side, order `%s` (`order.txt`)\n", rep.n, rep.order)
	for _, e := range rep.env {
		pf(w, "* %s\n", e)
	}
	if rep.threshold > 0 {
		pf(w, "* **Threshold:** %s %% (marks rows only; never changes the exit code)\n", strconv.FormatFloat(rep.threshold, 'f', -1, 64))
	}
	if len(rep.notes) > 0 {
		pf(w, "%s", "\n## Notes\n\n")
		for _, n := range rep.notes {
			pf(w, "* %s\n", n)
		}
	}
	pf(w, "%s", "\n## Changed keys\n\n")
	var changed int
	for i := range rows {
		r := &rows[i]
		d := r.delta()
		above := false
		if d != nil && rep.threshold > 0 {
			abs := new(big.Rat).Abs(d)
			above = abs.Cmp(stats.RatOf(rep.threshold)) > 0
		}
		if !r.sig && !above {
			continue
		}
		if changed == 0 {
			pf(w, "%s", "| Key | Unit | Base | Candidate | Delta | p | Significant | Mark |\n|---|---|---|---|---|---|---|---|\n")
		}
		changed++
		mark := ""
		if above {
			mark = "**above threshold, better**"
			if r.worse() {
				mark = "**above threshold, worse**"
			}
		}
		delta := "-"
		if d != nil {
			delta = stats.DecimalString(d) + "%"
			if d.Sign() > 0 {
				delta = "+" + delta
			}
		}
		pf(w, "| `%s` | %s | %s | %s | %s | %s | %s | %s |\n", r.name, r.unit,
			stats.DecimalString(r.base), stats.DecimalString(r.cand), delta, r.p,
			map[bool]string{true: "yes", false: "no"}[r.sig], mark)
	}
	switch {
	case changed == 0 && rep.n < MinCompareSamples:
		pf(w, "Insufficient samples to detect a difference: benchstat needs at least %d processes per side, this comparison has %d.\n", MinCompareSamples, rep.n)
	case changed == 0:
		pf(w, "%s", "No key changed significantly")
		if rep.threshold > 0 {
			pf(w, "%s", " or beyond the threshold")
		}
		pf(w, "%s", ".\n")
	}
	if rep.n < ciSamples {
		pf(w, "\nWith %d processes per side benchstat reports no confidence interval (it needs %d).\n", rep.n, ciSamples)
	}
	pf(w, "%s", "\nThe full benchstat comparison is in `compare.txt`.\n")
	return w.Flush()
}
