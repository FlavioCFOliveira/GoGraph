package execution

import (
	"bufio"
	"cmp"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// FNV-1a 64 constants.
const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

// hashBytes is FNV-1a 64 over b.
func hashBytes(b []byte) uint64 {
	h := uint64(fnvOffset)
	for _, c := range b {
		h ^= uint64(c)
		h *= fnvPrime
	}
	return h
}

// mix is the splitmix64 finaliser: row hashes are mixed before they are
// summed, so the order-insensitive sum of a multiset does not cancel.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// renderer renders result values by content: a node is its sorted labels and
// sorted properties, never its id, because node ids depend on the id mapper's
// layout and digests must not. A renderer owns its buffer: one per task
// instance, never shared between goroutines.
type renderer struct {
	g   *lpg.Graph[string, float64]
	buf []byte
}

// row renders one result row and returns its hash.
func (r *renderer) row(vals func(int) expr.Value, n int) uint64 {
	r.buf = r.buf[:0]
	for i := range n {
		r.buf = append(r.buf, '|')
		r.value(vals(i))
	}
	return hashBytes(r.buf)
}

func (r *renderer) node(id uint64) {
	nid := graph.NodeID(id)
	labels := slices.Sorted(slices.Values(r.g.NodeLabelsByID(nid)))
	r.buf = append(r.buf, "(:"...)
	r.buf = append(r.buf, strings.Join(labels, ":")...)
	props := r.g.NodePropertiesByID(nid)
	r.props(len(props), func(yield func(string, expr.Value)) {
		for _, k := range slices.Sorted(maps.Keys(props)) {
			yield(k, cypher.PropertyToValue(props[k]))
		}
	})
	r.buf = append(r.buf, ')')
}

func (r *renderer) props(n int, each func(func(string, expr.Value))) {
	if n == 0 {
		return
	}
	r.buf = append(r.buf, " {"...)
	first := true
	each(func(k string, v expr.Value) {
		if !first {
			r.buf = append(r.buf, ", "...)
		}
		first = false
		r.buf = strconv.AppendQuote(r.buf, k)
		r.buf = append(r.buf, ": "...)
		r.value(v)
	})
	r.buf = append(r.buf, '}')
}

func (r *renderer) mapValue(m expr.MapValue) {
	r.props(len(m), func(yield func(string, expr.Value)) {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			yield(k, m[k])
		}
	})
}

func (r *renderer) rel(typ string, props expr.MapValue) {
	r.buf = append(r.buf, "[:"...)
	r.buf = append(r.buf, typ...)
	r.mapValue(props)
	r.buf = append(r.buf, ']')
}

func (r *renderer) value(v expr.Value) {
	switch x := v.(type) {
	case nil:
		r.buf = append(r.buf, "nil"...)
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
				rel := x.Relationships[i]
				r.rel(rel.Type, rel.Properties)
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
		r.buf = append(r.buf, "map"...)
		r.mapValue(x)
	default:
		r.buf = append(r.buf, x.Kind().String()...)
		r.buf = append(r.buf, ':')
		r.buf = append(r.buf, x.String()...)
	}
}

// golden is one verified outcome: a row count and an order-insensitive digest.
type golden struct {
	Rows   int64
	Digest uint64
}

// goldenFile maps "<scope> <name>" to the expected outcome. Lines are
// "<scope> <name> <rows> <digest hex>"; '#' starts a comment. The scope is
// the fixture key for data-dependent results, or a parameter key for
// functions.
//
// A goldenFile is immutable after readGolden and safe for concurrent reads.
type goldenFile struct {
	path    string
	entries map[string]golden
}

func goldenKey(scope, name string) string { return scope + " " + name }

func readGolden(path string) (*goldenFile, error) {
	p, err := resolve(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p) //nolint:gosec // G304: the golden file a script names
	if err != nil {
		return nil, fmt.Errorf("execution: golden: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only file
	gf := &goldenFile{path: p, entries: make(map[string]golden)}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fs := strings.Fields(text)
		if len(fs) != 4 {
			return nil, fmt.Errorf("execution: %s:%d: want <scope> <name> <rows> <digest>", p, line)
		}
		rows, err1 := strconv.ParseInt(fs[2], 10, 64)
		dig, err2 := strconv.ParseUint(fs[3], 16, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("execution: %s:%d: bad rows or digest", p, line)
		}
		gf.entries[goldenKey(fs[0], fs[1])] = golden{Rows: rows, Digest: dig}
	}
	return gf, sc.Err()
}

// check compares an outcome with its golden entry; what names the item for
// the error (for a query, its file).
func (gf *goldenFile) check(scope, name, what string, got golden) error {
	want, ok := gf.entries[goldenKey(scope, name)]
	if !ok {
		return fmt.Errorf("%w: %s: no golden entry %q in %s (regenerate with go test ./bench/perf/tasks/execution -run TestUpdateGolden -update)",
			ErrMismatch, what, goldenKey(scope, name), gf.path)
	}
	if want != got {
		return fmt.Errorf("%w: %s: %d rows, digest %016x; golden %s has %d rows, digest %016x",
			ErrMismatch, what, got.Rows, got.Digest, gf.path, want.Rows, want.Digest)
	}
	return nil
}

// writeGolden replaces the entries of the given scopes in the file at path
// (created when absent) with entries, keeping every other line, sorted.
func writeGolden(path, header string, entries map[string]golden) error {
	p, err := resolve(path)
	if err != nil {
		return err
	}
	all := make(map[string]golden)
	if old, err := readGolden(p); err == nil {
		scopes := make(map[string]bool)
		for k := range entries {
			scopes[strings.Fields(k)[0]] = true
		}
		for k, v := range old.entries {
			if !scopes[strings.Fields(k)[0]] {
				all[k] = v
			}
		}
	}
	maps.Copy(all, entries)
	var b strings.Builder
	b.WriteString(header)
	for _, k := range slices.SortedFunc(maps.Keys(all), cmp.Compare[string]) {
		fmt.Fprintf(&b, "%s %d %016x\n", k, all[k].Rows, all[k].Digest)
	}
	return os.WriteFile(p, []byte(b.String()), 0o600)
}
