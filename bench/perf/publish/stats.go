package publish

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Operation classes of the generated benchmark names.
const (
	classRead  = "read"
	classWrite = "write"
	classLevel = "level"
)

// cell is one benchstat summary: the median and its confidence interval as
// benchstat prints it ("3%", "∞").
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

// fv writes v exactly, as the shortest decimal that reads back as the same
// float64: it feeds benchstat, a machine reader, so no digit is dropped; the
// published tables round for people (scaled).
func fv(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// benchLines writes one Go benchmark line per process, class and level.
func benchLines(w io.Writer, sd *sampleDir) error {
	var b strings.Builder
	for _, p := range sd.procs {
		for _, lv := range Levels {
			l := p.levels[lv]
			wall := float64(l.parNs) / 1e9
			for _, c := range []struct {
				class string
				ns    []int64
			}{{classRead, l.read}, {classWrite, l.write}} {
				s := slices.Clone(c.ns)
				slices.Sort(s)
				fmt.Fprintf(&b, "Benchmark%s\t%d\t%s op/s\t%d p50-ns\t%d p99-ns\t%d p999-ns\n",
					statName(c.class, lv), len(s), fv(float64(len(s))/wall), quantile(s, 1, 2), quantile(s, 99, 100), quantile(s, 999, 1000))
			}
			fmt.Fprintf(&b, "Benchmark%s\t%d\t%s op/s", statName(classLevel, lv), l.parOps, fv(float64(l.parOps)/wall))
			if sd.allocMeasured(lv) && l.parOps > 0 {
				fmt.Fprintf(&b, "\t%s B/op\t%s allocs/op", fv(float64(l.parBytes)/float64(l.parOps)), fv(float64(l.parObjects)/float64(l.parOps)))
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
