package publish

import (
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
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// Operation classes of the generated benchmark names.
const (
	classRead  = "read"
	classWrite = "write"
	classLevel = "level"
)

// cell is one benchstat summary: the median as benchstat printed it (scaled
// to seconds for a time unit, so it serves only to cross-check the exact
// median) and its confidence interval as benchstat prints it ("3%", "∞").
type cell struct {
	center float64
	ci     string
}

// summary maps a generated benchmark name (without "Benchmark") and a
// benchstat unit to its cell.
type summary map[string]map[string]cell

func statName(class string, w int) string {
	return "LoadTest/class=" + class + "/w=" + strconv.Itoa(w)
}

// quantile is the exact nearest-rank quantile num/den of sorted (non-empty):
// the value of rank ceil(num·n/den), computed in integer arithmetic, so the
// rank is exact by construction for every n (stats.Samples.Rank does the
// same).
func quantile(sorted []int64, num, den int) int64 {
	n := len(sorted)
	i := (num*n+den-1)/den - 1
	return sorted[max(0, min(i, n-1))]
}

// fv writes the exact value v for benchstat with stats.DecimalString: digit
// for digit when its decimal expansion terminates, otherwise the shortest
// decimal of its nearest float64; never with an exponent. benchstat reads
// either as the float64 nearest to v.
func fv(v *big.Rat) string { return stats.DecimalString(v) }

// ratF is the float64 nearest to r.
func ratF(r *big.Rat) float64 {
	f, _ := r.Float64()
	return f
}

// classNs returns the elapsed times of the executions of class in l.
func classNs(l *level, class string) []int64 {
	if class == classWrite {
		return l.write
	}
	return l.read
}

// The exact per-process values the published medians are taken over: each
// computed from integers in exact arithmetic (stats.RateRat for a rate), so
// no value is rounded before the median, and the median itself is exact.

// classRate is the executions of class per second of the level's wall time.
func classRate(l *level, class string) *big.Rat {
	return stats.RateRat(int64(len(classNs(l, class))), l.parNs)
}

// classQuantile is the exact nearest-rank quantile num/den of the class's
// elapsed times.
func classQuantile(l *level, class string, num, den int) *big.Rat {
	s := slices.Clone(classNs(l, class))
	slices.Sort(s)
	return big.NewRat(quantile(s, num, den), 1)
}

// perOp is total/ops exactly.
func perOp(total, ops int64) *big.Rat { return big.NewRat(total, ops) }

// medianOver returns the exact median over the processes of sd of f applied
// to each process's level w.
func medianOver(sd *sampleDir, w int, f func(*level) *big.Rat) *big.Rat {
	m, _ := ciOver(sd, w, f)
	return m
}

// ciOver returns the exact median over the processes of sd of f applied to
// each process's level w, and its 95 % confidence interval as benchstat
// reports it, computed exactly (stats.MedianCI).
func ciOver(sd *sampleDir, w int, f func(*level) *big.Rat) (*big.Rat, string) {
	vals := make([]*big.Rat, 0, len(sd.procs))
	for _, p := range sd.procs {
		vals = append(vals, f(p.levels[w]))
	}
	return stats.MedianCI(vals)
}

// benchLines writes one Go benchmark line per process, class and level, each
// value its exact per-process value written by fv.
func benchLines(w io.Writer, sd *sampleDir) error {
	var b strings.Builder
	for _, p := range sd.procs {
		for _, lv := range Levels {
			l := p.levels[lv]
			for _, class := range []string{classRead, classWrite} {
				fmt.Fprintf(&b, "Benchmark%s\t%d\t%s op/s\t%s p50-ns\t%s p99-ns\t%s p999-ns\n",
					statName(class, lv), len(classNs(l, class)), fv(classRate(l, class)),
					classQuantile(l, class, 1, 2).RatString(), classQuantile(l, class, 99, 100).RatString(), classQuantile(l, class, 999, 1000).RatString())
			}
			fmt.Fprintf(&b, "Benchmark%s\t%d\t%s op/s", statName(classLevel, lv), l.parOps, fv(stats.RateRat(l.parOps, l.parNs)))
			if sd.allocMeasured(lv) && l.parOps > 0 {
				fmt.Fprintf(&b, "\t%s B/op\t%s allocs/op", fv(perOp(l.parBytes, l.parOps)), fv(perOp(l.parObjects, l.parOps)))
			}
			b.WriteByte('\n')
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// summarise writes the per-process lines to a temporary file and returns
// benchstat's medians and 95 % confidence intervals over them.
func summarise(ctx context.Context, bin string, sd *sampleDir) (st summary, err error) {
	dir, err := os.MkdirTemp("", "gograph-publish-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	f, err := os.Create(filepath.Join(dir, "samples.txt")) //nolint:gosec // G304: a file in the directory just created
	if err != nil {
		return nil, err
	}
	if err := errors.Join(benchLines(f, sd), f.Close()); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, "-format", "csv", "samples.txt")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("publish: benchstat %s: %w\n%s", bin, err, stderr.String())
	}
	return parseCSV(&stdout)
}

// parseCSV reads benchstat -format csv output for one input file: per unit a
// table whose header row is ",<unit>,CI", then "name,center,CI" rows.
func parseCSV(r io.Reader) (summary, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	st := make(summary)
	unit := ""
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return st, nil
		}
		if err != nil {
			return nil, fmt.Errorf("publish: benchstat csv: %w", err)
		}
		switch {
		case len(rec) < 3:
			unit = ""
		case rec[0] == "" && rec[2] == "CI":
			unit = rec[1]
		case rec[0] == "" || rec[0] == "geomean" || unit == "":
		default:
			v, err := strconv.ParseFloat(rec[1], 64)
			if err != nil {
				return nil, fmt.Errorf("publish: benchstat csv: %s %s: %w", rec[0], unit, err)
			}
			if st[rec[0]] == nil {
				st[rec[0]] = make(map[string]cell)
			}
			st[rec[0]][unit] = cell{center: v, ci: rec[2]}
		}
	}
}

// get returns the cell of name and unit, or an error naming them.
func (s summary) get(name, unit string) (cell, error) {
	c, ok := s[name][unit]
	if !ok {
		return cell{}, fmt.Errorf("publish: benchstat reported no %s for %s", unit, name)
	}
	return c, nil
}

// checkTolerance bounds the relative difference accepted between benchstat's
// median and the exact one: benchstat scales times by 1e-9 in binary and
// interpolates its median with a float64 fraction, which moves the last few
// bits only.
const checkTolerance = 1e-9

// check verifies the exact median and, when ci is not empty, the exact
// confidence interval of name and unit against benchstat's: the median must
// equal exact·factor within checkTolerance, and the interval must be the same
// kind ("∞", "?") or, as a percentage, equal benchstat's whole-number
// percentage to within its rounding (0.5).
func (s summary) check(name, unit string, exact *big.Rat, ci string, factor float64) error {
	c, err := s.get(name, unit)
	if err != nil {
		return err
	}
	e := ratF(exact) * factor
	if math.Abs(c.center-e) > checkTolerance*math.Max(math.Abs(c.center), math.Abs(e)) {
		return fmt.Errorf("publish: benchstat median %v %s of %s disagrees with the exact median %s", c.center, unit, name, stats.DecimalString(exact))
	}
	if ci == "" {
		return nil
	}
	mine, ok1 := new(big.Rat).SetString(strings.TrimSuffix(ci, "%"))
	theirs, ok2 := new(big.Rat).SetString(strings.TrimSuffix(c.ci, "%"))
	switch {
	case !ok1 || !ok2:
		if ci != c.ci {
			return fmt.Errorf("publish: confidence interval of %s %s is %q, benchstat %q", name, unit, ci, c.ci)
		}
	case new(big.Rat).Abs(new(big.Rat).Sub(mine, theirs)).Cmp(big.NewRat(1, 2)) > 0:
		return fmt.Errorf("publish: confidence interval of %s %s is ± %s, benchstat ± %s", name, unit, ci, c.ci)
	}
	return nil
}
