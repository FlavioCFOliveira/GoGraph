package publish

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
)

// maxLine bounds one line of a records.jsonl file.
const maxLine = 4 << 20

// The task names of the mixed script's read and write executions
// (bench/perf/tasks/execution, CypherMixed), as records.jsonl spells them.
const (
	readTask  = `CypherMixed(op: "read")`
	writeTask = `CypherMixed(op: "write")`
)

// parPrefix starts the name of a parallel sequence's record path segment
// ("Par_workers"); its record's elapsed time is the wall time of the level.
const parPrefix = "Par_"

// level is what one process measured at one concurrency level.
type level struct {
	read, write []int64 // elapsed nanoseconds of each execution
	// par sums the parallel sequence records of the level: wall time,
	// operations and allocations of every goroutine, the background
	// checkpoint included.
	parNs, parOps, parBytes, parObjects int64
	parRecs                             int
	// parUnmeasured counts the parallel sequence records without exact
	// allocation figures (perf.Record.AllocMeasured false).
	parUnmeasured int
}

// proc is one sampled process.
type proc struct {
	label   string
	exit    int
	wallS   string
	rss     int64
	load1   [2]string
	header  report.Header
	levels  map[int]*level
	parPath string
}

// sampleDir is a parsed sample output directory.
type sampleDir struct {
	settings map[string]string // GOMAXPROCS, GOGC, GOMEMLIMIT of processes.tsv
	procs    []*proc
}

// allocMeasured reports whether every process measured the allocation of
// every parallel sequence record of level w exactly.
func (sd *sampleDir) allocMeasured(w int) bool {
	for _, p := range sd.procs {
		if l := p.levels[w]; l == nil || l.parUnmeasured > 0 || l.parRecs == 0 {
			return false
		}
	}
	return true
}

// readSampleDir reads processes.tsv and, for every process it lists, the
// process's header.json and records.jsonl.
func readSampleDir(dir string) (*sampleDir, error) {
	sd, err := readProcesses(filepath.Join(dir, "processes.tsv"))
	if err != nil {
		return nil, err
	}
	for _, p := range sd.procs {
		if p.exit != 0 {
			return nil, fmt.Errorf("%w: %s exited %d", ErrInvalid, p.label, p.exit)
		}
		pd := filepath.Join(dir, p.label)
		hb, err := os.ReadFile(filepath.Join(pd, report.HeaderFile)) //nolint:gosec // G304: the caller's sample directory
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		if err := json.Unmarshal(hb, &p.header); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrInvalid, pd, err)
		}
		if p.header.Status != string(report.StatusOK) {
			return nil, fmt.Errorf("%w: %s: run status %q", ErrInvalid, p.label, p.header.Status)
		}
		if err := readRecords(filepath.Join(pd, report.RecordsFile), p); err != nil {
			return nil, err
		}
	}
	return sd, nil
}

// readProcesses parses processes.tsv: a "# K=V ..." settings comment, a
// column header, then one row per process.
func readProcesses(path string) (*sampleDir, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the caller's sample directory
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	sd := &sampleDir{settings: make(map[string]string)}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "# ") || !strings.HasPrefix(lines[1], "process\t") {
		return nil, fmt.Errorf("%w: %s: not a sample processes.tsv with at least one process", ErrInvalid, path)
	}
	for _, kv := range strings.Fields(lines[0][2:]) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			sd.settings[k] = v
		}
	}
	for _, l := range lines[2:] {
		f := strings.Split(l, "\t")
		if len(f) != 7 {
			return nil, fmt.Errorf("%w: %s: row %q has %d fields, want 7", ErrInvalid, path, l, len(f))
		}
		exit, err1 := strconv.Atoi(f[2])
		rss, err2 := strconv.ParseInt(f[4], 10, 64)
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("%w: %s: row %q: %w", ErrInvalid, path, l, err)
		}
		sd.procs = append(sd.procs, &proc{label: f[0], exit: exit, wallS: f[3], rss: rss, load1: [2]string{f[5], f[6]}})
	}
	return sd, nil
}

// readRecords folds the records of records.jsonl after its last "clear" line
// into p.levels; the level of a record is the workers sweep value of its
// round. The stream must end with status ok.
func readRecords(path string, p *proc) error {
	levelOf, err := sweepLevels(&p.header)
	if err != nil {
		return err
	}
	f, err := os.Open(path) //nolint:gosec // G304: the caller's sample directory
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	defer f.Close() //nolint:errcheck // read-only file
	type rec struct {
		Type       string `json:"type"`
		Path       string `json:"path"`
		Task       string `json:"task"`
		Round      int    `json:"round"`
		ElapsedNs  int64  `json:"elapsed_ns"`
		Count      int64  `json:"count"`
		AllocBytes *int64 `json:"alloc_bytes"`
		AllocObjs  *int64 `json:"alloc_objects"`
		Status     string `json:"status"`
	}
	var leaves, pars []rec
	status := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var r rec
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalid, path, err)
		}
		switch {
		case r.Type == "clear":
			leaves, pars = leaves[:0], pars[:0]
		case r.Type == "end":
			status = r.Status
		case r.Type != "record":
		case r.Task == readTask || r.Task == writeTask:
			leaves = append(leaves, r)
		case strings.HasPrefix(r.Task, parPrefix):
			pars = append(pars, r)
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrInvalid, path, err)
	}
	if status != string(report.StatusOK) {
		return fmt.Errorf("%w: %s: stream status %q, want %q", ErrInvalid, path, status, report.StatusOK)
	}
	if len(leaves) == 0 {
		return fmt.Errorf("%w: %s: no %s or %s records: not a sample of the mixed load-test script", ErrInvalid, path, readTask, writeTask)
	}
	// The parallel sequence enclosing the executions: the path prefix ending
	// in the segment that starts with Par_.
	segs := strings.Split(leaves[0].Path, "/")
	i := slices.IndexFunc(segs, func(s string) bool { return strings.HasPrefix(s, parPrefix) })
	if i < 0 {
		return fmt.Errorf("%w: %s: %s is not inside a parallel sequence", ErrInvalid, path, leaves[0].Path)
	}
	p.parPath = strings.Join(segs[:i+1], "/")
	p.levels = make(map[int]*level)
	get := func(round int) *level {
		w := levelOf(round)
		l := p.levels[w]
		if l == nil {
			l = &level{}
			p.levels[w] = l
		}
		return l
	}
	for i := range leaves {
		r := &leaves[i]
		if !strings.HasPrefix(r.Path, p.parPath+"/") {
			return fmt.Errorf("%w: %s: %s is outside %s", ErrInvalid, path, r.Path, p.parPath)
		}
		l := get(r.Round)
		if r.Task == readTask {
			l.read = append(l.read, r.ElapsedNs)
		} else {
			l.write = append(l.write, r.ElapsedNs)
		}
	}
	for i := range pars {
		r := &pars[i]
		if r.Path != p.parPath {
			continue
		}
		l := get(r.Round)
		l.parNs += r.ElapsedNs
		l.parOps += r.Count
		if r.AllocBytes != nil && r.AllocObjs != nil {
			l.parBytes += *r.AllocBytes
			l.parObjects += *r.AllocObjs
		} else {
			l.parUnmeasured++
		}
		l.parRecs++
	}
	return nil
}

// sweepLevels returns the function from a round to its goroutine count: the
// value of the header's workers sweep at that round.
func sweepLevels(h *report.Header) (func(int) int, error) {
	i := slices.IndexFunc(h.Properties, func(p perf.Property) bool { return p.Name == "workers" })
	if i < 0 || h.Properties[i].Column == "" || len(h.Properties[i].Values) == 0 {
		return nil, fmt.Errorf("%w: header of %s has no workers sweep", ErrInvalid, h.Script)
	}
	vals := make([]int, len(h.Properties[i].Values))
	for j, v := range h.Properties[i].Values {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("%w: workers sweep value %q: %w", ErrInvalid, v, err)
		}
		vals[j] = n
	}
	return func(round int) int { return vals[round%len(vals)] }, nil
}
