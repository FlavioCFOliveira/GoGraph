package portalbase

import (
	"bufio"
	"bytes"
	"embed"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// golden is one verified outcome: a row count and a digest.
type golden struct {
	Rows   int64
	Digest uint64
}

// floatDigits is the precision floats are rendered with before digesting:
// sums and algorithm scores may differ in their last bits between parallel
// reductions (docs/benchmarks/portalbase-questions.md § 9.1).
const floatDigits = 9

// mix is the splitmix64 finaliser: row hashes are mixed before an
// order-insensitive sum, so equal rows do not cancel.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

func fnvBytes(b []byte) uint64 {
	d := newDigest()
	for _, c := range b {
		d.byte(c)
	}
	return uint64(d)
}

// renderer renders result values by content: a node is its sorted labels and
// sorted properties, never its id. One per goroutine.
type renderer struct {
	g   *lpg.Graph[string, float64]
	buf []byte
}

func (r *renderer) value(v expr.Value) {
	switch x := v.(type) {
	case nil:
		r.buf = append(r.buf, "null"...)
	case expr.FloatValue:
		r.buf = append(r.buf, "f:"...)
		r.buf = strconv.AppendFloat(r.buf, float64(x), 'g', floatDigits, 64)
	case expr.NodeValue:
		r.node(x.ID)
	case *expr.LazyNodeValue:
		r.node(x.ID())
	case expr.RelationshipValue:
		r.rel(x.Type, x.Properties)
	case *expr.LazyRelationshipValue:
		r.rel(x.RelType(), nil)
	case expr.PathValue:
		r.buf = append(r.buf, '<')
		for i, n := range x.Nodes {
			r.node(n.ID)
			if i < len(x.Relationships) {
				r.rel(x.Relationships[i].Type, x.Relationships[i].Properties)
			}
		}
		r.buf = append(r.buf, '>')
	case expr.ListValue:
		r.buf = append(r.buf, '[')
		for i, e := range x {
			if i > 0 {
				r.buf = append(r.buf, ", "...)
			}
			r.value(e)
		}
		r.buf = append(r.buf, ']')
	case expr.MapValue:
		r.mapValue(x)
	default:
		r.buf = append(r.buf, x.Kind().String()...)
		r.buf = append(r.buf, ':')
		r.buf = append(r.buf, x.String()...)
	}
}

func (r *renderer) node(id uint64) {
	nid := graph.NodeID(id)
	r.buf = append(r.buf, "(:"...)
	r.buf = append(r.buf, strings.Join(slices.Sorted(slices.Values(r.g.NodeLabelsByID(nid))), ":")...)
	props := r.g.NodePropertiesByID(nid)
	m := make(expr.MapValue, len(props))
	for k, p := range props {
		m[k] = cypher.PropertyToValue(p)
	}
	r.mapValue(m)
	r.buf = append(r.buf, ')')
}

func (r *renderer) rel(typ string, props expr.MapValue) {
	r.buf = append(r.buf, "[:"...)
	r.buf = append(r.buf, typ...)
	r.mapValue(props)
	r.buf = append(r.buf, ']')
}

func (r *renderer) mapValue(m expr.MapValue) {
	r.buf = append(r.buf, '{')
	for i, k := range slices.Sorted(maps.Keys(m)) {
		if i > 0 {
			r.buf = append(r.buf, ", "...)
		}
		r.buf = strconv.AppendQuote(r.buf, k)
		r.buf = append(r.buf, ": "...)
		r.value(m[k])
	}
	r.buf = append(r.buf, '}')
}

// setValue renders a list whose element order is undefined: its elements
// rendered one by one and sorted.
func (r *renderer) setValue(v expr.Value) {
	l, ok := v.(expr.ListValue)
	if !ok {
		r.value(v)
		return
	}
	parts := make([]string, len(l))
	for i, e := range l {
		start := len(r.buf)
		r.value(e)
		parts[i] = string(r.buf[start:])
		r.buf = r.buf[:start]
	}
	slices.Sort(parts)
	r.buf = append(r.buf, "set["...)
	r.buf = append(r.buf, strings.Join(parts, ", ")...)
	r.buf = append(r.buf, ']')
}

// digestResult digests r for q: the column names, then every row rendered by
// content; rows in order when q.ordered, else as a multiset; q.setCols list
// columns as multisets of elements.
func digestResult(g *lpg.Graph[string, float64], q *question, r *qResult) golden {
	ren := renderer{g: g}
	set := make([]bool, len(r.cols))
	for i, c := range r.cols {
		set[i] = slices.Contains(q.setCols, c)
	}
	head := newDigest()
	for _, c := range r.cols {
		head.str(c)
	}
	ordered := newDigest()
	var unordered uint64
	for i := range r.rows {
		ren.buf = ren.buf[:0]
		for j, v := range r.Row(i) {
			ren.buf = append(ren.buf, '|')
			if set[j] {
				ren.setValue(v)
			} else {
				ren.value(v)
			}
		}
		h := fnvBytes(ren.buf)
		ordered.u64(h)
		unordered += mix(h)
	}
	out := golden{Rows: r.rows, Digest: uint64(head)}
	if q.ordered {
		out.Digest ^= uint64(ordered)
	} else {
		out.Digest ^= mix(unordered)
	}
	return out
}

// ---- golden files -------------------------------------------------------------

// goldenFS holds one golden file per section, golden/questions_<section>.golden
// (section in lower case). Lines are "<scope> <name> <rows> <digest hex>";
// '#' starts a comment. The scope is goldenScope(seed) of the synthetic
// sample; the name is goldenName(id, item). Regenerate a section's file with
// go test ./bench/perf/tasks/portalbase -run TestQuestionsSection<X> -args -update.
//
//go:embed golden/*.golden
var goldenFS embed.FS

// goldenFile maps "<scope> <name>" to the expected outcome. Immutable after
// parseGolden; safe for concurrent reads.
type goldenFile struct {
	name    string
	entries map[string]golden
}

func goldenFileName(section byte) string {
	return "golden/questions_" + strings.ToLower(string(section)) + ".golden"
}

func parseGolden(name string, b []byte) (*goldenFile, error) {
	gf := &goldenFile{name: name, entries: map[string]golden{}}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fs := strings.Fields(text)
		if len(fs) != 4 {
			return nil, fmt.Errorf("portalbase: %s:%d: want <scope> <name> <rows> <digest>", name, line)
		}
		rows, err1 := strconv.ParseInt(fs[2], 10, 64)
		dig, err2 := strconv.ParseUint(fs[3], 16, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("portalbase: %s:%d: bad rows or digest", name, line)
		}
		gf.entries[fs[0]+" "+fs[1]] = golden{Rows: rows, Digest: dig}
	}
	return gf, sc.Err()
}

// goldenFiles parses every embedded golden file once; the map is immutable
// afterwards.
var goldenFiles = sync.OnceValues(func() (map[byte]*goldenFile, error) {
	out := map[byte]*goldenFile{}
	for s := byte('A'); s <= 'G'; s++ {
		name := goldenFileName(s)
		b, err := goldenFS.ReadFile(name)
		if err != nil {
			continue // a section without golden file fails in sectionGolden
		}
		if out[s], err = parseGolden(name, b); err != nil {
			return nil, err
		}
	}
	return out, nil
})

// sectionGolden returns the embedded golden file of section.
func sectionGolden(section byte) (*goldenFile, error) {
	all, err := goldenFiles()
	if err != nil {
		return nil, err
	}
	gf, ok := all[section]
	if !ok {
		return nil, fmt.Errorf("%w: section %c has no golden file %s", ErrMismatch, section, goldenFileName(section))
	}
	return gf, nil
}

// check compares got with the entry "<scope> <name>".
func (gf *goldenFile) check(scope, name string, got golden) error {
	want, ok := gf.entries[scope+" "+name]
	if !ok {
		return fmt.Errorf("%w: no golden entry %q in %s (regenerate with go test ./bench/perf/tasks/portalbase -run TestQuestionsSection -args -update)",
			ErrMismatch, scope+" "+name, gf.name)
	}
	if want != got {
		return fmt.Errorf("%w: %s: %d rows, digest %016x; %s has %d rows, digest %016x",
			ErrMismatch, name, got.Rows, got.Digest, gf.name, want.Rows, want.Digest)
	}
	return nil
}
