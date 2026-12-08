package sample

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// MicroOptions configures Micro.
//
// MicroOptions is plain data, safe for concurrent reads.
type MicroOptions struct {
	Config
	// Pkgs are go package patterns, resolved in each source tree.
	Pkgs []string
	// Bench is the -test.bench regular expression.
	Bench string
	// Benchtime is the -test.bench time; empty keeps go test's default.
	Benchtime string
	// BaseSrc and CandSrc are two source trees to compare; both empty runs
	// one tree, Src.
	BaseSrc, CandSrc string
	// Src is the single tree when BaseSrc and CandSrc are empty ("" is the
	// working directory).
	Src string
	// Go is the go command (default "go").
	Go string
	// Threshold marks compare.md rows, as CompareOptions.Threshold does.
	Threshold float64
}

// testPkg is one package with a test binary in one tree.
type testPkg struct {
	importPath string
	dir        string
	bin        string
}

// Micro builds one go test binary per package and tree, runs each binary
// o.N times as separate processes (-test.run=^$ -test.bench=… -test.benchmem
// -test.count=1), round-robin across packages and ABBA across trees, and
// writes samples.txt and summary.txt (one tree) or base.txt, cand.txt,
// compare.txt, compare.md and order.txt (two trees), plus processes.tsv.
// Children run in their package directory with GOGRAPH_FSYNC_LATENCY=off and
// TMPDIR and GOTMPDIR under o.Data. A benchmark that some process of a tree
// did not run returns ErrInconsistent; a base package or benchmark absent
// from the candidate returns ErrNotComparable.
func Micro(ctx context.Context, o *MicroOptions) (err error) {
	trees := []string{o.Src}
	if o.BaseSrc != "" || o.CandSrc != "" {
		trees = []string{o.BaseSrc, o.CandSrc}
	}
	pkgs := make([][]testPkg, len(trees))
	for t, src := range trees {
		if pkgs[t], err = o.build(ctx, src, sideNames[t]); err != nil {
			return err
		}
	}
	if len(pkgs[0]) == 0 {
		return fmt.Errorf("sample: no package of %s has tests", strings.Join(o.Pkgs, " "))
	}
	two := len(trees) == 2
	var order []int
	if two {
		if pkgs[sideCand], err = matchPkgs(pkgs[sideBase], pkgs[sideCand]); err != nil {
			return err
		}
		order = abba(o.N)
		if err := os.WriteFile(filepath.Join(o.Out, "order.txt"), []byte(orderString(order)+"\n"), 0o600); err != nil {
			return err
		}
	}
	var results []procResult
	defer func() {
		err = errors.Join(err, writeProcesses(filepath.Join(o.Out, "processes.tsv"), &o.Config, results))
	}()
	// outs[p][s] are package p's processes on tree s.
	outs := make([][2][]*procOut, len(pkgs[sideBase]))
	for i := 1; i <= o.N; i++ {
		round := []int{sideBase}
		if two {
			round = order[2*(i-1) : 2*i]
		}
		for p := range pkgs[sideBase] {
			for _, s := range round {
				res, po, err := o.runPkg(ctx, &pkgs[s][p], s, i, two)
				results = append(results, res)
				o.progress("%s\n", res.line())
				if err != nil {
					return err
				}
				outs[p][s] = append(outs[p][s], po)
				if err := checkSides(&outs[p], s); err != nil {
					return err
				}
			}
		}
	}
	if !two {
		groups := make([]sampleGroup, 0, len(outs))
		for p := range outs {
			groups = append(groups, sampleGroup{config: commonConfig(outs[p][sideBase]), outs: outs[p][sideBase]})
		}
		if err := writeGroups(filepath.Join(o.Out, "samples.txt"), groups); err != nil {
			return err
		}
		return runBenchstat(ctx, o.Benchstat, o.Out, "summary.txt", "samples.txt")
	}
	var sideGroups [2][]sampleGroup
	var notes []string
	for p := range outs {
		all := append(append([]*procOut(nil), outs[p][sideBase]...), outs[p][sideCand]...)
		cfg := commonConfig(all)
		for s := range sideGroups {
			sideGroups[s] = append(sideGroups[s], sampleGroup{config: cfg, outs: outs[p][s]})
		}
		if extra := extraKeys(outs[p][sideBase][0], outs[p][sideCand][0]); len(extra) > 0 {
			notes = append(notes, fmt.Sprintf("%s: %d benchmark(s) ran only in the candidate, first %#q", pkgs[0][p].importPath, len(extra), extra[0]))
		}
	}
	for s := range sideGroups {
		if err := writeGroups(filepath.Join(o.Out, sideNames[s]+".txt"), sideGroups[s]); err != nil {
			return err
		}
	}
	return writeComparison(ctx, o.Benchstat, o.Out, sideGroups, o.report(ctx, notes, results))
}

// build resolves o.Pkgs in src and builds one test binary per package into
// <out>/bin/<side>/; packages without test files are skipped.
func (o *MicroOptions) build(ctx context.Context, src, side string) ([]testPkg, error) {
	args := append([]string{"list", "-f", "{{.ImportPath}}\t{{.Dir}}\t{{len .TestGoFiles}}\t{{len .XTestGoFiles}}"}, o.Pkgs...)
	out, err := o.goCmd(ctx, src, args...)
	if err != nil {
		return nil, err
	}
	binDir := filepath.Join(o.Out, "bin", side)
	if err := os.MkdirAll(binDir, 0o750); err != nil {
		return nil, err
	}
	var pkgs []testPkg
	for line := range strings.Lines(string(out)) {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) != 4 || (f[2] == "0" && f[3] == "0") {
			continue
		}
		p := testPkg{importPath: f[0], dir: f[1], bin: filepath.Join(binDir, fileName(f[0])+".test")}
		if _, err := o.goCmd(ctx, src, "test", "-c", "-o", p.bin, p.importPath); err != nil {
			return nil, err
		}
		pkgs = append(pkgs, p)
	}
	return pkgs, nil
}

func (o *MicroOptions) goCmd(ctx context.Context, dir string, args ...string) ([]byte, error) {
	goBin := o.Go
	if goBin == "" {
		goBin = "go"
	}
	cmd := exec.CommandContext(ctx, goBin, args...) //nolint:gosec // G204: the go command on the caller's packages
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("sample: go %s (in %q): %w\n%s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// fileName turns an import path into one file-name component.
func fileName(importPath string) string {
	return strings.NewReplacer("/", "_", ".", "_").Replace(importPath)
}

// matchPkgs returns the candidate packages in the base's order; a base
// package without tests in the candidate tree is ErrNotComparable.
func matchPkgs(base, cand []testPkg) ([]testPkg, error) {
	byPath := make(map[string]testPkg, len(cand))
	for _, p := range cand {
		byPath[p.importPath] = p
	}
	out := make([]testPkg, 0, len(base))
	for _, p := range base {
		c, ok := byPath[p.importPath]
		if !ok {
			return nil, fmt.Errorf("%w: package %s has tests in base but not in the candidate", ErrNotComparable, p.importPath)
		}
		out = append(out, c)
	}
	return out, nil
}

// runPkg runs package p's test binary once as process i of tree s.
func (o *MicroOptions) runPkg(ctx context.Context, p *testPkg, s, i int, two bool) (procResult, *procOut, error) {
	label := "p" + strconv.Itoa(i) + "/" + p.importPath
	dirName := "p" + strconv.Itoa(i)
	if two {
		label = sideNames[s] + "/" + label
		dirName = sideNames[s] + "-" + dirName
	}
	outDir := filepath.Join(o.Out, dirName)
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return procResult{label: label, exit: -1}, nil, err
	}
	base := filepath.Join(outDir, fileName(p.importPath))
	args := []string{"-test.run=^$", "-test.bench=" + o.Bench, "-test.benchmem", "-test.count=1"}
	if o.Benchtime != "" {
		args = append(args, "-test.benchtime="+o.Benchtime)
	}
	tmp := filepath.Join(o.Data, dirName+"-"+fileName(p.importPath))
	res, err := runProc(ctx, &procSpec{
		label: label, path: p.bin, args: args, dir: p.dir, tmp: tmp,
		env:    o.env(tmp, "GOGRAPH_FSYNC_LATENCY=off"),
		stdout: base + ".txt", stderr: base + ".log",
	})
	if err != nil {
		return res, nil, err
	}
	bf, err := readBenchFile(base + ".txt")
	if err != nil {
		return res, nil, err
	}
	po := &procOut{label: label, group: p.importPath, config: bf.config}
	po.keys, po.lines = aggregate(bf.lines)
	return res, po, nil
}

func (o *MicroOptions) report(ctx context.Context, notes []string, results []procResult) *compareReport {
	pkgs := strings.Join(o.Pkgs, " ")
	return &compareReport{
		title: "Micro comparison: " + pkgs + " -bench " + o.Bench,
		base:  "`" + o.BaseSrc + "`, " + o.commit(ctx, o.BaseSrc),
		cand:  "`" + o.CandSrc + "`, " + o.commit(ctx, o.CandSrc),
		n:     o.N, order: orderString(abba(o.N)) + " per package", threshold: o.Threshold, notes: notes,
		env: []string{
			fmt.Sprintf("**Environment:** %s/%s, %s, NumCPU %d, %s, `GOGRAPH_FSYNC_LATENCY=off`, benchtime %s",
				runtime.GOOS, runtime.GOARCH, runtime.Version(), runtime.NumCPU(), o.settings(), map[bool]string{true: o.Benchtime, false: "default"}[o.Benchtime != ""]),
			"**Load average:** " + loadSpan(results),
		},
	}
}

// commit describes the git commit of the tree at src (read-only git), or
// says it is unknown.
func (o *MicroOptions) commit(ctx context.Context, src string) string {
	rev, err := exec.CommandContext(ctx, "git", "-C", src, "rev-parse", "HEAD").Output() //nolint:gosec // G204: read-only git on the caller's tree
	if err != nil {
		return "commit unknown"
	}
	s := "commit `" + strings.TrimSpace(string(rev)) + "`"
	if st, err := exec.CommandContext(ctx, "git", "-C", src, "status", "--porcelain", "--untracked-files=no").Output(); err == nil && len(bytes.TrimSpace(st)) > 0 { //nolint:gosec // G204: read-only git on the caller's tree
		s += " (dirty)"
	}
	return s
}
