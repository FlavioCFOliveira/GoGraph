package sample

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
)

// maxLine bounds one line of a benchmark or record file.
const maxLine = 4 << 20

// metric is one "value unit" pair of a benchmark line.
type metric struct {
	v    float64
	unit string
}

// benchLine is one Go benchmark line.
type benchLine struct {
	name    string
	iters   int64
	metrics []metric
}

func (b *benchLine) format() string {
	var s strings.Builder
	s.WriteString(b.name)
	s.WriteByte('\t')
	s.WriteString(strconv.FormatInt(b.iters, 10))
	for _, m := range b.metrics {
		s.WriteByte('\t')
		s.WriteString(strconv.FormatFloat(m.v, 'f', -1, 64))
		s.WriteByte(' ')
		s.WriteString(m.unit)
	}
	return s.String()
}

// benchFile is a parsed Go benchmark output: its configuration lines (in
// first-appearance order, last value kept) and its benchmark lines.
type benchFile struct {
	config [][2]string
	lines  []benchLine
}

// parseBench reads the Go benchmark format
// (golang.org/design/14313-benchmark-format): "key: value" configuration
// lines and "BenchmarkName iterations value unit..." lines; every other line
// is ignored.
func parseBench(r io.Reader) (*benchFile, error) {
	bf := &benchFile{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "Benchmark") {
			if bl, ok := parseBenchLine(line); ok {
				bf.lines = append(bf.lines, bl)
			}
			continue
		}
		if k, v, ok := configLine(line); ok {
			if i := slices.IndexFunc(bf.config, func(kv [2]string) bool { return kv[0] == k }); i >= 0 {
				bf.config[i][1] = v
			} else {
				bf.config = append(bf.config, [2]string{k, v})
			}
		}
	}
	return bf, sc.Err()
}

func parseBenchLine(line string) (benchLine, bool) {
	f := strings.Fields(line)
	if len(f) < 2 || len(f)%2 != 0 {
		return benchLine{}, false
	}
	n, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return benchLine{}, false
	}
	bl := benchLine{name: f[0], iters: n, metrics: make([]metric, 0, (len(f)-2)/2)}
	for i := 2; i < len(f); i += 2 {
		v, err := strconv.ParseFloat(f[i], 64)
		if err != nil {
			return benchLine{}, false
		}
		bl.metrics = append(bl.metrics, metric{v: v, unit: f[i+1]})
	}
	return bl, true
}

// configLine reports whether line is a configuration line: a key starting
// with a lower-case letter, without spaces, then ":" and a space or the end.
func configLine(line string) (string, string, bool) {
	k, v, ok := strings.Cut(line, ":")
	if !ok || k == "" || !unicode.IsLower(rune(k[0])) || strings.ContainsFunc(k, unicode.IsSpace) {
		return "", "", false
	}
	if v != "" && v[0] != ' ' {
		return "", "", false
	}
	return k, strings.TrimSpace(v), true
}

// aggregate folds the lines that share a name into one line per name, in
// first-appearance order: iterations are summed; "x/op" and other units are
// iteration-weighted means (for "x/op" that is the pooled total over the
// pooled iterations); "x/s" rates are pooled as total iterations over total
// time. A name with a single line is kept unchanged.
func aggregate(lines []benchLine) ([]string, map[string]benchLine) {
	type acc struct {
		n     int
		iters int64
		units []string
		sum   map[string]float64
		zero  map[string]bool
	}
	var keys []string
	accs := make(map[string]*acc)
	first := make(map[string]benchLine)
	for _, bl := range lines {
		a, ok := accs[bl.name]
		if !ok {
			keys = append(keys, bl.name)
			a = &acc{sum: make(map[string]float64), zero: make(map[string]bool)}
			accs[bl.name] = a
			first[bl.name] = bl
		}
		a.n++
		a.iters += bl.iters
		it := float64(bl.iters)
		for _, m := range bl.metrics {
			if _, seen := a.sum[m.unit]; !seen && !a.zero[m.unit] {
				a.units = append(a.units, m.unit)
			}
			switch {
			case !isRate(m.unit):
				a.sum[m.unit] += m.v * it
			case m.v > 0:
				a.sum[m.unit] += it / m.v
			default:
				a.zero[m.unit] = true
			}
		}
	}
	out := make(map[string]benchLine, len(keys))
	for _, k := range keys {
		a := accs[k]
		if a.n == 1 {
			out[k] = first[k]
			continue
		}
		bl := benchLine{name: k, iters: a.iters, metrics: make([]metric, 0, len(a.units))}
		tot := float64(a.iters)
		for _, u := range a.units {
			var v float64
			switch {
			case !isRate(u):
				v = a.sum[u] / tot
			case !a.zero[u] && a.sum[u] > 0:
				v = tot / a.sum[u]
			}
			bl.metrics = append(bl.metrics, metric{v: v, unit: u})
		}
		out[k] = bl
	}
	return keys, out
}

func isRate(unit string) bool { return strings.HasSuffix(unit, "/s") }

// work is what one key did in one process: summed counts and digests.
type work struct {
	count  int64
	digest uint64
}

// recWork is the work of one record line of records.jsonl and its
// Record.Variable mark.
type recWork struct {
	work
	variable bool
}

// procOut is one child's output, aggregated.
type procOut struct {
	label  string
	group  string // package import path (Micro); empty for perf children
	config [][2]string
	keys   []string
	lines  map[string]benchLine
	work   map[string]work // perf children only
	// variable holds the keys with at least one record marked variable
	// (perf.Record.Variable): their work legitimately differs per process,
	// so the work check skips them (perf children only).
	variable map[string]bool
	header   *report.Header // perf children only
}

// readPerfOut reads a gograph-bench run out directory: bench.txt, the
// records of records.jsonl after its last ClearStats (paired with bench.txt's
// first lines by position: the report sink writes both in emission order),
// its metric lines (bench.txt's remaining lines, which carry no work), and
// header.json.
func readPerfOut(dir, label string) (*procOut, error) {
	bf, err := readBenchFile(filepath.Join(dir, report.BenchFile))
	if err != nil {
		return nil, err
	}
	recs, metrics, err := readRecords(filepath.Join(dir, report.RecordsFile))
	if err != nil {
		return nil, err
	}
	if len(recs)+metrics != len(bf.lines) {
		return nil, fmt.Errorf("sample: %s: %d records after the last ClearStats and %d metrics but %d benchmark lines", dir, len(recs), metrics, len(bf.lines))
	}
	hb, err := os.ReadFile(filepath.Join(dir, report.HeaderFile)) //nolint:gosec // G304: the child's out directory
	if err != nil {
		return nil, err
	}
	var h report.Header
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, fmt.Errorf("sample: %s: %w", dir, err)
	}
	po := &procOut{label: label, config: bf.config, header: &h, work: make(map[string]work), variable: make(map[string]bool)}
	po.keys, po.lines = aggregate(bf.lines)
	for i, r := range recs {
		name := bf.lines[i].name
		w := po.work[name]
		w.count += r.count
		w.digest += r.digest
		po.work[name] = w
		if r.variable {
			po.variable[name] = true
		}
	}
	return po, nil
}

func readBenchFile(path string) (*benchFile, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the child's out directory
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only file
	bf, err := parseBench(f)
	if err != nil {
		return nil, fmt.Errorf("sample: %s: %w", path, err)
	}
	return bf, nil
}

// readRecords returns the count, digest and variable mark of every record
// line after the last "clear" line of a records.jsonl file, and the number of
// its metric lines (metrics survive ClearStats).
func readRecords(path string) ([]recWork, int, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the child's out directory
	if err != nil {
		return nil, 0, err
	}
	defer f.Close() //nolint:errcheck // read-only file
	var recs []recWork
	metrics := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var r struct {
			Type     string `json:"type"`
			Count    int64  `json:"count"`
			Digest   string `json:"digest"`
			Variable bool   `json:"variable"`
		}
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return nil, 0, fmt.Errorf("sample: %s: %w", path, err)
		}
		switch r.Type {
		case "clear":
			recs = recs[:0]
		case "metric":
			metrics++
		case "record":
			d, err := strconv.ParseUint(r.Digest, 16, 64)
			if err != nil {
				return nil, 0, fmt.Errorf("sample: %s: digest %q: %w", path, r.Digest, err)
			}
			recs = append(recs, recWork{work: work{count: r.Count, digest: d}, variable: r.Variable})
		}
	}
	return recs, metrics, sc.Err()
}

// diffProcs names the first difference between the work of a and b, or
// returns "", checking the script first, then every key, then the fixtures.
// A key of a absent from b is always a difference; a key of b absent from a
// only when extraFatal. A key marked variable in either process is skipped:
// its count, digest and presence legitimately differ per process. For perf
// children the script and the fixtures' logical fingerprints must match too.
func diffProcs(a, b *procOut, extraFatal bool) string {
	if a.header != nil && b.header != nil && a.header.ScriptSHA256 != b.header.ScriptSHA256 {
		return fmt.Sprintf("script sha256 %s in %s, %s in %s", a.header.ScriptSHA256, a.label, b.header.ScriptSHA256, b.label)
	}
	for _, k := range a.keys {
		if a.variable[k] || b.variable[k] {
			continue
		}
		if _, ok := b.lines[k]; !ok {
			return fmt.Sprintf("key %s ran in %s but is absent from %s", k, a.label, b.label)
		}
		if a.work == nil || b.work == nil {
			continue
		}
		wa, wb := a.work[k], b.work[k]
		if wa.count != wb.count {
			return fmt.Sprintf("key %s: count %d in %s, %d in %s", k, wa.count, a.label, wb.count, b.label)
		}
		if wa.digest != wb.digest {
			return fmt.Sprintf("key %s: digest %x in %s, %x in %s", k, wa.digest, a.label, wb.digest, b.label)
		}
	}
	if extraFatal {
		for _, k := range extraKeys(a, b) {
			if !b.variable[k] {
				return fmt.Sprintf("key %s ran in %s but is absent from %s", k, b.label, a.label)
			}
		}
	}
	if a.header != nil && b.header != nil {
		d, _ := fixtureDiff(a, b)
		return d
	}
	return ""
}

// variableKeys returns the keys marked variable in any of outs, sorted.
func variableKeys(outs []*procOut) []string {
	set := make(map[string]bool)
	for _, o := range outs {
		maps.Copy(set, o.variable)
	}
	return slices.Sorted(maps.Keys(set))
}

// variableNote describes the variable-work keys excluded from the work
// check, or returns "" when there are none.
func variableNote(outs []*procOut) string {
	v := variableKeys(outs)
	if len(v) == 0 {
		return ""
	}
	return fmt.Sprintf("%d variable-work key(s) (background or timed items, and the sequences that sum them) reported but excluded from the work check, first %s", len(v), v[0])
}

// extraKeys returns b's keys absent from a, in b's order.
func extraKeys(a, b *procOut) []string {
	var out []string
	for _, k := range b.keys {
		if _, ok := a.lines[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}

// fixtureDiff compares the fixtures recorded in the two headers: a missing
// fixture or a differing logical fingerprint is a difference; a differing
// physical description (files, shards) with equal logical content is a note.
func fixtureDiff(a, b *procOut) (diff string, notes []string) {
	fa, fb := a.header.Fixtures, b.header.Fixtures
	for _, k := range slices.Sorted(maps.Keys(fa)) {
		vb, ok := fb[k]
		if !ok {
			return fmt.Sprintf("fixture %s built in %s but not in %s", k, a.label, b.label), nil
		}
		la, lb := logical(fa[k]), logical(vb)
		if la != lb {
			return fmt.Sprintf("fixture %s: logical fingerprint %s in %s, %s in %s", k, la, a.label, lb, b.label), nil
		}
		ja, _ := json.Marshal(fa[k]) //nolint:errchkjson // values decoded from JSON always re-encode
		jb, _ := json.Marshal(vb)    //nolint:errchkjson // values decoded from JSON always re-encode
		if !bytes.Equal(ja, jb) {
			notes = append(notes, fmt.Sprintf("fixture %s: same logical content, different physical layout (%s: %s; %s: %s)", k, a.label, ja, b.label, jb))
		}
	}
	for _, k := range slices.Sorted(maps.Keys(fb)) {
		if _, ok := fa[k]; !ok {
			return fmt.Sprintf("fixture %s built in %s but not in %s", k, b.label, a.label), nil
		}
	}
	return "", notes
}

// logical extracts the "logical" field of a fixture fingerprint value.
func logical(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Sprint(v)
	}
	return fmt.Sprint(m["logical"])
}

// commonConfig returns the configuration lines of outs[0] whose value is
// the same in every element of outs. benchstat splits its tables by
// configuration, so a key that differs between processes or sides (commit,
// dirty tree, fsync setting) would separate rows that must be compared.
func commonConfig(outs []*procOut) [][2]string {
	if len(outs) == 0 {
		return nil
	}
	var cfg [][2]string
	for _, kv := range outs[0].config {
		same := true
		for _, o := range outs[1:] {
			i := slices.IndexFunc(o.config, func(c [2]string) bool { return c[0] == kv[0] })
			if i < 0 || o.config[i][1] != kv[1] {
				same = false
				break
			}
		}
		if same {
			cfg = append(cfg, kv)
		}
	}
	return cfg
}

// writeSamples writes cfg then, for every process, its line for each key of
// outs[0], in key order: K lines per key.
func writeSamples(path string, cfg [][2]string, outs []*procOut) error {
	return writeGroups(path, []sampleGroup{{config: cfg, outs: outs}})
}

// sampleGroup is one configuration block of a sample file.
type sampleGroup struct {
	config [][2]string
	outs   []*procOut
}

func writeGroups(path string, groups []sampleGroup) (err error) {
	f, err := os.Create(path) //nolint:gosec // G304: the caller's out directory
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriterSize(f, 64<<10)
	for _, g := range groups {
		for _, kv := range g.config {
			pf(w, "%s: %s\n", kv[0], kv[1])
		}
		if len(g.outs) == 0 {
			continue
		}
		for _, o := range g.outs {
			for _, k := range g.outs[0].keys {
				if bl, ok := o.lines[k]; ok {
					pf(w, "%s\n", bl.format())
				}
			}
		}
	}
	return w.Flush()
}

// writeWarmup writes warmup.tsv: for every task (the benchmark name before
// "/round=") and round, the median ns/op across processes and the change
// from the task's previous round, in percent (negative: faster). Rounds of a
// sweep run different parameter values, so their change mixes warm-up with
// the parameter's effect.
func writeWarmup(path string, outs []*procOut) (err error) {
	type cell struct {
		task  string
		round int
	}
	var cells []cell
	vals := make(map[cell][]float64)
	for _, o := range outs {
		for _, k := range o.keys {
			i := strings.Index(k, "/round=")
			if i < 0 {
				continue
			}
			rest := k[i+len("/round="):]
			if j := strings.IndexByte(rest, '/'); j >= 0 {
				rest = rest[:j]
			}
			r, err := strconv.Atoi(rest)
			if err != nil {
				continue
			}
			ns, ok := nsPerOp(o.lines[k])
			if !ok {
				continue
			}
			c := cell{task: k[:i], round: r}
			if _, seen := vals[c]; !seen {
				cells = append(cells, c)
			}
			vals[c] = append(vals[c], ns)
		}
	}
	// Group by task in first-appearance order, rounds ascending.
	order := make(map[string]int)
	for _, c := range cells {
		if _, ok := order[c.task]; !ok {
			order[c.task] = len(order)
		}
	}
	slices.SortStableFunc(cells, func(a, b cell) int {
		if d := order[a.task] - order[b.task]; d != 0 {
			return d
		}
		return a.round - b.round
	})
	f, err := os.Create(path) //nolint:gosec // G304: the caller's out directory
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriter(f)
	pf(w, "%s\n", "task\tround\tprocesses\tmedian_ns_per_op\tchange_pct")
	prev := make(map[string]float64)
	for _, c := range cells {
		med := median(vals[c])
		change := "-"
		if p, ok := prev[c.task]; ok && p > 0 {
			change = strconv.FormatFloat((med/p-1)*100, 'f', 2, 64)
		}
		prev[c.task] = med
		pf(w, "%s\t%d\t%d\t%s\t%s\n", c.task, c.round, len(vals[c]), strconv.FormatFloat(med, 'f', -1, 64), change)
	}
	return w.Flush()
}

func nsPerOp(bl benchLine) (float64, bool) {
	for _, m := range bl.metrics {
		if m.unit == "ns/op" {
			return m.v, true
		}
	}
	return 0, false
}

// median returns the median of v (the mean of the middle pair for an even
// count); v is sorted in place.
func median(v []float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	slices.Sort(v)
	if len(v)%2 == 1 {
		return v[len(v)/2]
	}
	return (v[len(v)/2-1] + v[len(v)/2]) / 2
}
