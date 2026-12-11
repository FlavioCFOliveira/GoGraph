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
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// maxLine bounds one line of a benchmark or record file.
const maxLine = 4 << 20

// metric is one "value unit" pair of a benchmark line. v is the float64
// written in the line; exact is the value it stands for: the quotient of the
// records' integers for a perf record key (exactPerf), the decimal written
// for a line read from text (a go test line, a perf metric line), or nil
// when that text is not a finite decimal. warmup.tsv and compare.md compute
// from exact only.
type metric struct {
	v     float64
	unit  string
	exact *big.Rat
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
		var exact *big.Rat
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			exact, _ = new(big.Rat).SetString(f[i]) // a finite float token is a valid decimal
		}
		bl.metrics = append(bl.metrics, metric{v: v, unit: f[i+1], exact: exact})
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
// first-appearance order. It pools Go benchmark lines (Micro), whose values
// are already per-iteration: iterations are summed; "x/op" units are pooled
// as the total over the total iterations (the iteration-weighted mean, which
// is exact); "x/s" rates are pooled as the total amount over the total time,
// each line's time being its iterations × ns/op, so a rate of 0 is pooled
// exactly. A unit that cannot be pooled exactly from per-line values (a
// percentile, a rate of a line without ns/op) is dropped from a pooled line
// rather than averaged. Each pooled value's exact counterpart is pooled the
// same way in big.Rat from the lines' exact values (nil when one of them is
// nil). A name with a single line is kept unchanged. Perf
// children are pooled from their raw records instead (report.PooledMetrics).
func aggregate(lines []benchLine) ([]string, map[string]benchLine) {
	var keys []string
	groups := make(map[string][]benchLine)
	for _, bl := range lines {
		if _, ok := groups[bl.name]; !ok {
			keys = append(keys, bl.name)
		}
		groups[bl.name] = append(groups[bl.name], bl)
	}
	out := make(map[string]benchLine, len(keys))
	for _, k := range keys {
		g := groups[k]
		if len(g) == 1 {
			out[k] = g[0]
			continue
		}
		out[k] = poolLines(k, g)
	}
	return keys, out
}

// poolLines pools the lines of one name (aggregate).
func poolLines(name string, g []benchLine) benchLine {
	var units []string
	seen := make(map[string]int) // lines carrying the unit
	for _, bl := range g {
		for _, m := range bl.metrics {
			if seen[m.unit] == 0 {
				units = append(units, m.unit)
			}
			seen[m.unit]++
		}
	}
	bl := benchLine{name: name}
	for _, l := range g {
		bl.iters += l.iters
	}
	value := func(l benchLine, unit string) (metric, bool) {
		for _, m := range l.metrics {
			if m.unit == unit {
				return m, true
			}
		}
		return metric{}, false
	}
	for _, u := range units {
		if seen[u] != len(g) {
			continue // not on every line: no exact pool
		}
		var num, den float64
		xnum, xden, t := new(big.Rat), new(big.Rat), new(big.Rat)
		ok, exactOK := true, true
		for _, l := range g {
			m, _ := value(l, u)
			it := float64(l.iters)
			xit := new(big.Rat).SetInt64(l.iters)
			switch {
			case strings.HasSuffix(u, "/op"):
				num += m.v * it
				den += it
				t.Set(xit)
			case isRate(u):
				ns, has := value(l, "ns/op")
				if !has {
					ok = false
					break
				}
				w := it * ns.v
				num += m.v * w
				den += w
				if ns.exact == nil {
					exactOK = false
					break
				}
				t.Mul(xit, ns.exact)
			default:
				ok = false
			}
			if !ok {
				break
			}
			if m.exact == nil {
				exactOK = false
			}
			if exactOK {
				xnum.Add(xnum, new(big.Rat).Mul(m.exact, t))
				xden.Add(xden, t)
			}
		}
		if ok && den > 0 {
			var exact *big.Rat
			if exactOK && xden.Sign() > 0 {
				exact = xnum.Quo(xnum, xden)
			}
			bl.metrics = append(bl.metrics, metric{v: num / den, unit: u, exact: exact})
		}
	}
	return bl
}

func isRate(unit string) bool { return strings.HasSuffix(unit, "/s") }

// work is what one key did in one process: summed counts and digests.
type work struct {
	count  int64
	digest uint64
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
// header.json. The line of a key with several records is pooled exactly from
// the raw records (report.PooledMetrics: summed counts, elapsed times,
// allocations and expected errors, the rate over the exact union of their
// measured work, merged latency sample sets), never from
// the rounded per-record values; every value also carries its exact
// counterpart (exactPerf).
func readPerfOut(dir, label string) (*procOut, error) {
	bf, err := readBenchFile(filepath.Join(dir, report.BenchFile))
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, report.RecordsFile)) //nolint:gosec // G304: the child's out directory
	if err != nil {
		return nil, err
	}
	st, err := report.ReadStream(f)
	_ = f.Close() // read-only file; a read error was returned by ReadStream
	if err != nil {
		return nil, fmt.Errorf("sample: %s: %w", dir, err)
	}
	recs := st.Records
	if len(recs)+len(st.Metrics) != len(bf.lines) {
		return nil, fmt.Errorf("sample: %s: %d records after the last ClearStats and %d metrics but %d benchmark lines", dir, len(recs), len(st.Metrics), len(bf.lines))
	}
	hb, err := os.ReadFile(filepath.Join(dir, report.HeaderFile)) //nolint:gosec // G304: the child's out directory
	if err != nil {
		return nil, err
	}
	var h report.Header
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, fmt.Errorf("sample: %s: %w", dir, err)
	}
	po := &procOut{label: label, config: bf.config, header: &h, work: make(map[string]work), variable: make(map[string]bool),
		lines: make(map[string]benchLine)}
	byKey := make(map[string][]perf.Record)
	for i := range recs {
		name := bf.lines[i].name
		if _, ok := byKey[name]; !ok {
			po.keys = append(po.keys, name)
		}
		byKey[name] = append(byKey[name], recs[i])
		w := po.work[name]
		w.count += recs[i].Count
		w.digest += recs[i].Digest
		po.work[name] = w
		if recs[i].Variable {
			po.variable[name] = true
		}
	}
	for _, k := range po.keys {
		bl, err := perfLine(k, byKey[k])
		if err != nil {
			return nil, fmt.Errorf("sample: %s: %w", dir, err)
		}
		po.lines[k] = bl
	}
	mkeys, mlines := aggregate(bf.lines[len(recs):])
	for _, k := range mkeys {
		if _, dup := po.lines[k]; !dup {
			po.keys = append(po.keys, k)
		}
		po.lines[k] = mlines[k]
	}
	return po, nil
}

// perfLine returns the line of key k pooled from its records
// (report.PooledMetrics), each value paired with its exact counterpart: the
// same quotient of the records' integers in big.Rat (exactPerf), or, for a
// latency percentile, the integer number of nanoseconds it is. A value
// without an exact counterpart is an error, so a unit added to the bench
// line without its exact computation fails loudly instead of falling back to
// the rounded float64.
func perfLine(k string, recs []perf.Record) (benchLine, error) {
	iters, ms := report.PooledMetrics(recs)
	ex := exactPerf(recs)
	bl := benchLine{name: k, iters: iters, metrics: make([]metric, 0, len(ms))}
	for _, m := range ms {
		x := ex[m.Unit]
		if x == nil && latencyUnit(m.Unit) {
			x = integralRat(m.Value)
		}
		if x == nil {
			return benchLine{}, fmt.Errorf("key %s: no exact value for %s", k, m.Unit)
		}
		bl.metrics = append(bl.metrics, metric{v: m.Value, unit: m.Unit, exact: x})
	}
	return bl, nil
}

// exactPerf returns, per unit, the exact value of every quotient
// report.PooledMetrics writes for recs (one key: one unit, one disabled
// state): ns/op (summed ElapsedNs over summed Count), <unit>/s (Count·1e9
// over the exact union of the measured work), B/op, allocs/op and gc/op
// (summed allocation totals over Count, when every record measured them),
// expected/op (unit execution) and elapsed-ns (a line without a count). The
// latency percentiles are integers and are not quotients; they are absent.
func exactPerf(recs []perf.Record) map[string]*big.Rat {
	unit := report.BenchUnit(recs[0].Unit)
	var count, elapsed, expected int64
	var alloc stats.RuntimeSample
	untimed, allMeasured := false, true
	for i := range recs {
		r := &recs[i]
		count += r.Count
		elapsed += r.ElapsedNs
		expected += r.Expected
		untimed = untimed || r.Untimed
		if r.AllocMeasured {
			alloc = alloc.Add(stats.RuntimeSample{AllocBytes: r.AllocBytes, AllocObjects: r.AllocObjects, GCCycles: r.GCCycles})
		} else {
			allMeasured = false
		}
	}
	ex := make(map[string]*big.Rat, 6)
	if count <= 0 || unit == "" || recs[0].Disabled {
		if !untimed {
			ex["elapsed-ns"] = new(big.Rat).SetInt64(elapsed)
		}
		return ex
	}
	c := big.NewInt(count)
	perOp := func(n *big.Int) *big.Rat { return new(big.Rat).SetFrac(n, c) }
	if !untimed {
		ex["ns/op"] = perOp(big.NewInt(elapsed))
		if wall, ok := report.MeasuredUnion(recs); ok && wall > 0 {
			ex[unit+"/s"] = stats.RateRat(count, wall)
		}
	}
	if allMeasured {
		ex["B/op"] = perOp(new(big.Int).SetUint64(alloc.AllocBytes))
		ex["allocs/op"] = perOp(new(big.Int).SetUint64(alloc.AllocObjects))
		ex["gc/op"] = perOp(new(big.Int).SetUint64(alloc.GCCycles))
	}
	if unit == report.UnitExecution {
		ex["expected/op"] = perOp(big.NewInt(expected))
	}
	return ex
}

// latencyUnit reports whether unit is a latency percentile of a perf line
// (p50-ns, p99-ns, p999-ns, max-ns, or their sampled- forms).
func latencyUnit(unit string) bool {
	switch strings.TrimPrefix(unit, "sampled-") {
	case "p50-ns", "p99-ns", "p999-ns", "max-ns":
		return true
	}
	return false
}

// integralRat returns v exactly when it is an integer of magnitude at most
// 2^53 (every such integer is exactly a float64 and was written exactly),
// else nil.
func integralRat(v float64) *big.Rat {
	if v != math.Trunc(v) || math.Abs(v) > 1<<53 {
		return nil
	}
	return new(big.Rat).SetInt64(int64(v))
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
// from the task's previous round, in percent (negative: faster), both exact:
// each process contributes its exact ns/op (metric.exact, the quotient of
// its records' integers), never its rounded bench-line value. Rounds of a
// sweep run different parameter values, so their change mixes warm-up with
// the parameter's effect.
func writeWarmup(path string, outs []*procOut) (err error) {
	type cell struct {
		task  string
		round int
	}
	var cells []cell
	vals := make(map[cell][]*big.Rat)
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
	prev := make(map[string]*big.Rat)
	for _, c := range cells {
		med := medianOf(vals[c])
		change := "-"
		if p, ok := prev[c.task]; ok && p.Sign() > 0 {
			change = stats.DecimalString(pctChange(p, med))
		}
		prev[c.task] = med
		pf(w, "%s\t%d\t%d\t%s\t%s\n", c.task, c.round, len(vals[c]), stats.DecimalString(med), change)
	}
	return w.Flush()
}

// nsPerOp returns the exact ns/op of bl, if it has one.
func nsPerOp(bl benchLine) (*big.Rat, bool) {
	for _, m := range bl.metrics {
		if m.unit == "ns/op" && m.exact != nil {
			return m.exact, true
		}
	}
	return nil, false
}

// medianOf returns the exact median of the non-nil values of v (the exact
// mean of the middle pair for an even count), or nil when there are none. v
// is not modified.
func medianOf(v []*big.Rat) *big.Rat {
	rs := make([]*big.Rat, 0, len(v))
	for _, x := range v {
		if x != nil {
			rs = append(rs, x)
		}
	}
	return stats.MedianRat(rs)
}

// pctChange returns (to − from)·100/from exactly; from must be non-zero.
func pctChange(from, to *big.Rat) *big.Rat {
	d := new(big.Rat).Sub(to, from)
	d.Mul(d, big.NewRat(100, 1))
	return d.Quo(d, from)
}
