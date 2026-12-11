package sample

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Side is one side of a comparison: a gograph-bench binary and its own -set
// overrides.
//
// A Side is plain data, safe for concurrent reads.
type Side struct {
	Binary string
	Sets   []string
}

// CompareOptions configures Compare.
//
// CompareOptions is plain data, safe for concurrent reads.
type CompareOptions struct {
	Config
	// Script is the workload script both sides run.
	Script string
	// Sets are the -set overrides of both sides, applied before each side's
	// own.
	Sets []string
	// Base and Cand are the two sides; the same binary with two Sets
	// variants compares in-binary options.
	Base, Cand Side
	// Threshold marks compare.md rows whose median changed by more than
	// this many percent (0: none). It never changes the outcome.
	Threshold float64
}

// side indexes: A is the base, B the candidate.
const (
	sideBase = 0
	sideCand = 1
)

var sideNames = [2]string{"base", "cand"}

// abba returns the counterbalanced order of 2n processes: pair i (1-based)
// runs base then candidate when i is odd, candidate then base when even, so
// that host drift falls equally on both sides: A B B A A B …
func abba(n int) []int {
	order := make([]int, 0, 2*n)
	for i := 1; i <= n; i++ {
		if i%2 == 1 {
			order = append(order, sideBase, sideCand)
		} else {
			order = append(order, sideCand, sideBase)
		}
	}
	return order
}

func orderString(order []int) string {
	var b strings.Builder
	for _, s := range order {
		b.WriteByte("AB"[s])
	}
	return b.String()
}

// Compare runs o.N processes of each side in ABBA order and writes
// order.txt, base.txt, cand.txt, compare.txt (benchstat), compare.md and
// processes.tsv. Work is checked after every process: a process that differs
// from its own side's first returns ErrInconsistent; a candidate that differs
// from the base (script, a key's count or digest, a fixture's logical
// fingerprint, or a base key absent from the candidate) returns
// ErrNotComparable naming the first difference.
func Compare(ctx context.Context, o *CompareOptions) (err error) {
	script, err := filepath.Abs(o.Script)
	if err != nil {
		return err
	}
	order := abba(o.N)
	if err := os.WriteFile(filepath.Join(o.Out, "order.txt"), []byte(orderString(order)+"\n"), 0o600); err != nil {
		return err
	}
	var results []procResult
	defer func() {
		err = errors.Join(err, writeProcesses(filepath.Join(o.Out, "processes.tsv"), &o.Config, results))
	}()
	sides := [2]Side{o.Base, o.Cand}
	var outs [2][]*procOut
	for _, s := range order {
		i := len(outs[s]) + 1
		label := sideNames[s] + "/p" + strconv.Itoa(i)
		data := filepath.Join(o.Data, sideNames[s]+"-p"+strconv.Itoa(i))
		out := filepath.Join(o.Out, sideNames[s], "p"+strconv.Itoa(i))
		if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil {
			return err
		}
		res, err := runProc(ctx, &procSpec{
			label: label, path: sides[s].Binary, args: perfArgs(data, out, script, o.Sets, sides[s].Sets),
			env: o.env(data), tmp: data, stdout: out + ".log", stderr: out + ".err",
		})
		results = append(results, res)
		o.progress("%s\n", res.line())
		if err != nil {
			return err
		}
		po, err := readPerfOut(out, label)
		if err != nil {
			return err
		}
		outs[s] = append(outs[s], po)
		if err := checkSides(&outs, s); err != nil {
			return err
		}
	}
	return finishComparison(ctx, &o.Config, outs, func(all []*procOut) *compareReport {
		return perfReport(o, all, results)
	})
}

// checkSides checks the newest process of side s against its side's first
// process and against the other side's first process.
func checkSides(outs *[2][]*procOut, s int) error {
	po := outs[s][len(outs[s])-1]
	if len(outs[s]) > 1 {
		if d := diffProcs(outs[s][0], po, true); d != "" {
			return fmt.Errorf("%w: %s", ErrInconsistent, d)
		}
	}
	if len(outs[1-s]) == 0 {
		return nil
	}
	base, cand := po, outs[sideCand][0]
	if s == sideCand {
		base, cand = outs[sideBase][0], po
	}
	if d := diffProcs(base, cand, false); d != "" {
		return fmt.Errorf("%w: %s", ErrNotComparable, d)
	}
	return nil
}

// finishComparison writes base.txt and cand.txt with the configuration
// common to every process, then compare.txt and compare.md.
func finishComparison(ctx context.Context, c *Config, outs [2][]*procOut, report func([]*procOut) *compareReport) error {
	all := append(append([]*procOut(nil), outs[sideBase]...), outs[sideCand]...)
	cfg := commonConfig(all)
	var groups [2][]sampleGroup
	for s := range outs {
		groups[s] = []sampleGroup{{config: cfg, outs: outs[s]}}
		if err := writeGroups(filepath.Join(c.Out, sideNames[s]+".txt"), groups[s]); err != nil {
			return err
		}
	}
	return writeComparison(ctx, c.Benchstat, c.Out, groups, report(all))
}

func perfReport(o *CompareOptions, all []*procOut, results []procResult) *compareReport {
	b, c := all[0], all[len(all)-o.N]
	desc := func(s Side, po *procOut) string {
		d := fmt.Sprintf("%#q, commit %#q", s.Binary, po.header.Commit)
		switch dirty := po.header.Dirty; {
		case dirty == nil:
			d += " (dirty state unknown)"
		case *dirty:
			d += " (dirty)"
		}
		if sets := append(append([]string(nil), o.Sets...), s.Sets...); len(sets) > 0 {
			d += ", `-set " + strings.Join(sets, "`, `-set ") + "`"
		}
		return d
	}
	h := b.header
	rep := &compareReport{
		title: "Comparison: " + h.Script,
		base:  desc(o.Base, b), cand: desc(o.Cand, c), n: o.N, order: orderString(abba(o.N)),
		threshold: o.Threshold,
		env: []string{
			fmt.Sprintf("**Script:** %#q, sha256 %#q", h.Script, h.ScriptSHA256),
			fmt.Sprintf("**Environment:** %s/%s, %s, NumCPU %d (performance %d, efficiency %d), %s",
				h.GOOS, h.GOARCH, h.GoVersion, h.NumCPU, h.CoreClasses.Performance, h.CoreClasses.Efficiency, o.settings()),
			"**Load average:** " + loadSpan(results),
		},
	}
	if c.header.GoVersion != h.GoVersion {
		rep.notes = append(rep.notes, fmt.Sprintf("Go versions differ: base %s, candidate %s", h.GoVersion, c.header.GoVersion))
	}
	_, notes := fixtureDiff(b, c)
	rep.notes = append(rep.notes, notes...)
	if note := variableNote(all); note != "" {
		rep.notes = append(rep.notes, note)
	}
	if extra := extraKeys(b, c); len(extra) > 0 {
		rep.notes = append(rep.notes, fmt.Sprintf("%d key(s) ran only in the candidate, first %#q", len(extra), extra[0]))
	}
	return rep
}

// loadSpan describes the one-minute load average before the first and after
// the last process.
func loadSpan(results []procResult) string {
	if len(results) == 0 {
		return "unknown"
	}
	f := func(l []float64) string {
		if len(l) == 0 {
			return "unknown"
		}
		return strconv.FormatFloat(l[0], 'f', -1, 64)
	}
	return f(results[0].loadBefore) + " before the first process, " + f(results[len(results)-1].loadAfter) + " after the last (`processes.tsv`)"
}
