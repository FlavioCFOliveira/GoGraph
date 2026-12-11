// Package feed provides the reproducible workload inputs of the benchmark
// framework: seeded, rewindable streams partitioned by worker index.
//
// Responsibility: produce the same items for the same (seed, width, worker),
// whatever the scheduling, and replay them exactly after Reset. It does not
// run tasks (bench/perf) or build graphs (bench/perf/fixture).
//
// Every feed is one logical stream of items 0, 1, 2, …; a feed bound to width
// W hands worker w the items w, w+W, w+2W, … (Lucene
// ReutersContentSource.getNextDocData strides by thread, but by thread name;
// here the worker index is explicit, study §12 #8). Generated feeds compute
// item i from a PCG re-seeded with (seed, i), so the partition never depends
// on the order in which workers ask, and Reset needs no state beyond the
// cursors. Lucene's own resets miss its Reuters cursor, the
// SortableSingleDocSource PRNG and LineDocSource ids (study §10.4); every feed
// here is in Catalogue and its rewind is tested.
//
// Concurrency: Next on distinct workers is safe concurrently; Next on one
// worker, Bind and Reset are not, and the engine never overlaps them (Rewind
// runs between executions).
package feed

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// ErrWidth is returned by Bind for a width below 1 and by Next for a worker
// outside [0, width).
var ErrWidth = errors.New("feed: worker outside the bound width")

// Feed is a rewindable stream of T partitioned by worker index. It is a
// perf.Input (Rewind calls Reset) and an io.Closer, so a task can keep it as
// a run state and register it for ResetInputs.
//
// Concurrency: see the package documentation.
type Feed[T any] interface {
	// Bind partitions the feed among width workers and resets it.
	Bind(width int) error
	// Next returns worker's next item, or perf.ErrExhausted at the end of a
	// finite feed.
	Next(worker int) (T, error)
	// Reset rewinds every worker to its first item.
	Reset()
	Rewind() error
	Close() error
}

// cursor is one worker's position, padded to its own cache line so workers
// advancing side by side do not share one.
type cursor struct {
	n   int64
	pcg rand.PCG
	rng *rand.Rand
	_   [64]byte
}

// stride holds the per-worker cursors shared by every feed kind.
type stride struct {
	width int
	cur   []cursor
}

func (s *stride) bind(width int) error {
	if width < 1 {
		return fmt.Errorf("%w: width %d", ErrWidth, width)
	}
	s.width = width
	s.cur = make([]cursor, width)
	for i := range s.cur {
		s.cur[i].rng = rand.New(&s.cur[i].pcg) //nolint:gosec // G404: math/rand/v2 PCG is the pinned PRNG for benchmark determinism.
	}
	return nil
}

// take returns worker's next global item index and advances its cursor.
func (s *stride) take(worker int) (*cursor, int64, error) {
	if worker < 0 || worker >= s.width {
		return nil, 0, fmt.Errorf("%w: worker %d of width %d", ErrWidth, worker, s.width)
	}
	c := &s.cur[worker]
	i := int64(worker) + c.n*int64(s.width)
	return c, i, nil
}

func (s *stride) reset() {
	for i := range s.cur {
		s.cur[i].n = 0
	}
}

// List is a finite feed over a fixed slice: worker w of width W reads items w,
// w+W, … and then perf.ErrExhausted. The zero width means unbound: Bind before
// Next.
//
// Concurrency: see the package documentation.
type List[T any] struct {
	items []T
	s     stride
}

// newList returns a List over items, bound to width 1.
func newList[T any](items []T) *List[T] {
	l := &List[T]{items: items}
	_ = l.s.bind(1) // width 1 is valid
	return l
}

// Len returns the number of items in the whole stream.
func (l *List[T]) Len() int { return len(l.items) }

// Bind partitions the list among width workers and resets it.
func (l *List[T]) Bind(width int) error { return l.s.bind(width) }

// Next returns worker's next item, or perf.ErrExhausted.
func (l *List[T]) Next(worker int) (T, error) {
	var zero T
	c, i, err := l.s.take(worker)
	if err != nil {
		return zero, err
	}
	if i >= int64(len(l.items)) {
		return zero, perf.ErrExhausted
	}
	c.n++
	return l.items[i], nil
}

// Reset rewinds every worker to its first item.
func (l *List[T]) Reset() { l.s.reset() }

// Rewind implements perf.Input.
func (l *List[T]) Rewind() error { l.Reset(); return nil }

// Close implements io.Closer; a List holds no resource.
func (l *List[T]) Close() error { return nil }

// Gen is a generated feed: item i is gen(rng, i) with rng a PCG seeded with
// (seed, i). Count > 0 makes it finite.
//
// Concurrency: see the package documentation.
type Gen[T any] struct {
	seed  uint64
	count int64
	gen   func(r *rand.Rand, i int64) T
	s     stride
}

func newGen[T any](seed uint64, count int64, gen func(*rand.Rand, int64) T) *Gen[T] {
	g := &Gen[T]{seed: seed, count: count, gen: gen}
	_ = g.s.bind(1) // width 1 is valid
	return g
}

// Bind partitions the stream among width workers and resets it.
func (g *Gen[T]) Bind(width int) error { return g.s.bind(width) }

// Next returns worker's next item, or perf.ErrExhausted past Count.
func (g *Gen[T]) Next(worker int) (T, error) {
	var zero T
	c, i, err := g.s.take(worker)
	if err != nil {
		return zero, err
	}
	if g.count > 0 && i >= g.count {
		return zero, perf.ErrExhausted
	}
	c.n++
	c.pcg.Seed(g.seed, uint64(i)) //nolint:gosec // G115: i >= 0
	return g.gen(c.rng, i), nil
}

// Reset rewinds every worker to its first item; the PCG is re-seeded per
// item, so no generator state survives.
func (g *Gen[T]) Reset() { g.s.reset() }

// Rewind implements perf.Input.
func (g *Gen[T]) Rewind() error { g.Reset(); return nil }

// Close implements io.Closer; a Gen holds no resource.
func (g *Gen[T]) Close() error { return nil }

// Query is one Cypher statement of a query feed.
//
// A Query is plain data, safe for concurrent reads.
type Query struct {
	Name string
	Text string
}

// NewQueries returns a finite feed over queries, in the given order.
func NewQueries(queries []Query) *List[Query] { return newList(slices.Clone(queries)) }

// LoadQueryFiles reads every file matching pattern in fsys (for example
// "queries/*.cypher"), sorted by name, as one query each named after its file.
func LoadQueryFiles(fsys fs.FS, pattern string) ([]Query, error) {
	names, err := fs.Glob(fsys, pattern)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	out := make([]Query, 0, len(names))
	for _, n := range names {
		b, err := fs.ReadFile(fsys, n)
		if err != nil {
			return nil, err
		}
		out = append(out, Query{Name: strings.TrimSuffix(path.Base(n), path.Ext(n)), Text: strings.TrimSpace(string(b))})
	}
	return out, nil
}

// NewParams returns a feed of parameter tuples: element j of each tuple is
// uniform in [0, bounds[j]). Count > 0 makes it finite.
func NewParams(seed uint64, bounds []int64, count int64) (*Gen[[]int64], error) {
	for j, b := range bounds {
		if b < 1 {
			return nil, fmt.Errorf("feed: params bound %d is %d, want >= 1", j, b)
		}
	}
	bounds = slices.Clone(bounds)
	return newGen(seed, count, func(r *rand.Rand, _ int64) []int64 {
		t := make([]int64, len(bounds))
		for j, b := range bounds {
			t[j] = r.Int64N(b)
		}
		return t
	}), nil
}

// Edge is one generated edge between node indices.
//
// An Edge is a plain value, safe for concurrent reads.
type Edge struct {
	Src, Dst uint64
}

// Graph500 R-MAT quadrant percents (A, A+B, A+B+C), as bench/rmat.DefaultSpec.
const (
	rmatA   = 57
	rmatAB  = 57 + 19
	rmatABC = 57 + 19 + 19
)

// NewEdges returns a feed of R-MAT edges over 2^scale nodes with the Graph500
// quadrant split, through shapegen.RMATPick. Count > 0 makes it finite.
func NewEdges(seed uint64, scale int, count int64) (*Gen[Edge], error) {
	if scale < 1 || scale > 62 {
		return nil, fmt.Errorf("feed: R-MAT scale %d outside [1, 62]", scale)
	}
	n := uint64(1) << scale
	return newGen(seed, count, func(r *rand.Rand, _ int64) Edge {
		s, d := shapegen.RMATPick(r, n, rmatA, rmatAB, rmatABC)
		return Edge{Src: s, Dst: d}
	}), nil
}

// NodeSpec configures a node feed: keys are KeyPrefix followed by the item
// index, each node takes one label drawn from Labels, and one int property per
// name in Props, uniform in [0, PropMax).
//
// A NodeSpec is plain data, safe for concurrent reads.
type NodeSpec struct {
	KeyPrefix string
	Labels    []string
	Props     []string
	PropMax   int64
	Count     int64
}

// Node is one generated node.
//
// A Node is plain data, safe for concurrent reads.
type Node struct {
	Key   string
	Label string
	Props []Prop
}

// Prop is one int property of a generated node.
//
// A Prop is a plain value, safe for concurrent reads.
type Prop struct {
	Name  string
	Value int64
}

// NewNodes returns a feed of seeded nodes.
func NewNodes(seed uint64, s *NodeSpec) (*Gen[Node], error) {
	if len(s.Labels) == 0 || s.PropMax < 1 {
		return nil, errors.New("feed: a node spec needs labels and PropMax >= 1")
	}
	spec := *s
	spec.Labels, spec.Props = slices.Clone(s.Labels), slices.Clone(s.Props)
	return newGen(seed, spec.Count, func(r *rand.Rand, i int64) Node {
		n := Node{Key: spec.KeyPrefix + strconv.FormatInt(i, 10), Label: spec.Labels[r.IntN(len(spec.Labels))]}
		if len(spec.Props) > 0 {
			n.Props = make([]Prop, len(spec.Props))
			for j, p := range spec.Props {
				n.Props[j] = Prop{Name: p, Value: r.Int64N(spec.PropMax)}
			}
		}
		return n
	}), nil
}

// NewLines returns a finite feed over the lines of every file of fsys matching
// any of patterns. Files are read in sorted path order whatever the order of
// the patterns or of the directory, each file once; empty lines are kept.
func NewLines(fsys fs.FS, patterns ...string) (*List[string], error) {
	var files []string
	for _, p := range patterns {
		m, err := fs.Glob(fsys, p)
		if err != nil {
			return nil, err
		}
		files = append(files, m...)
	}
	slices.Sort(files)
	files = slices.Compact(files)
	var lines []string
	for _, f := range files {
		b, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		text := strings.TrimSuffix(string(b), "\n")
		if text == "" {
			continue
		}
		lines = append(lines, strings.Split(text, "\n")...)
	}
	return newList(lines), nil
}

// LoadQueryCorpus reads the statements of a harvested corpus file in fsys
// (the format of cypher/parser/testdata/examples-corpus.json), in file order,
// each named by its id.
func LoadQueryCorpus(fsys fs.FS, name string) ([]Query, error) {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Statements []struct {
			ID   string `json:"id"`
			Text string `json:"text"`
		} `json:"statements"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("feed: corpus %s: %w", name, err)
	}
	out := make([]Query, 0, len(doc.Statements))
	for _, s := range doc.Statements {
		out = append(out, Query{Name: s.ID, Text: s.Text})
	}
	return out, nil
}
