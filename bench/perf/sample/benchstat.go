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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

// statRow is one benchmark row of a two-file benchstat comparison.
type statRow struct {
	unit, name string
	base, cand float64
	// sig is benchstat's verdict: the "vs base" column is not "~".
	sig bool
	p   string
}

// delta is the relative change from base to candidate, in percent.
func (r *statRow) delta() float64 {
	if r.base == 0 {
		return math.NaN()
	}
	return (r.cand/r.base - 1) * 100
}

// worse reports whether the change is a regression: higher is better for
// rates ("x/s"), lower for everything else.
func (r *statRow) worse() bool {
	if isRate(r.unit) {
		return r.cand < r.base
	}
	return r.cand > r.base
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
		b, err1 := strconv.ParseFloat(rec[1], 64)
		c, err2 := strconv.ParseFloat(rec[3], 64)
		if err1 != nil || err2 != nil {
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
// compare.txt, and writes compare.md from its CSV form.
func writeComparison(ctx context.Context, bin, dir string, rep *compareReport) error {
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
	return writeCompareMD(filepath.Join(dir, "compare.md"), rep, rows)
}

// decimal writes a benchstat statistic of compare.md with 4 significant
// digits, trailing zeros removed: a median over processes carries no meaning
// in its fifth digit, 4 digits keep the rounding error at most 0.05 %, below
// any change benchstat can call significant, and the binary noise of
// benchstat's unit scaling (168958.5 ns read back as 1.6895849999999998e-04
// s) and of the delta's division is never printed (audit R5 of rmp #3284;
// benchstat's own text output uses the same precision). compare.txt keeps
// benchstat's full output.
func decimal(v float64) string { return strconv.FormatFloat(v, 'g', 4, 64) }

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
		above := rep.threshold > 0 && !math.IsNaN(d) && math.Abs(d) > rep.threshold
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
		delta := decimal(d)
		if d > 0 {
			delta = "+" + delta
		}
		pf(w, "| `%s` | %s | %s | %s | %s%% | %s | %s | %s |\n", r.name, r.unit,
			decimal(r.base), decimal(r.cand), delta, r.p,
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
