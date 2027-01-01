package quality

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	benchfix "github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

// Community-detection algorithms accepted by Modularity.
const (
	AlgoLeiden           = "leiden"
	AlgoLabelPropagation = "labelpropagation"
)

// modularity returns the Newman modularity of the partition labels over the
// undirected simple graph c (each edge stored as two arcs): Σ_c [ l_c/m −
// (d_c/2m)² ] with l_c the edges inside community c, d_c its degree sum and
// m the edge count, computed as Σ_c [ a_c/2m − (d_c/2m)² ] over arcs (a_c
// the arcs inside c). Nodes labelled < 0 are outside every community; their
// arcs count in m only. A graph without arcs has modularity 0.
func modularity(c *csr.CSR[float64], labels []int) float64 {
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	m2 := float64(len(edges))
	if m2 == 0 {
		return 0
	}
	k := 0
	for _, l := range labels {
		k = max(k, l+1)
	}
	inside := make([]float64, k)
	degree := make([]float64, k)
	for u := range len(verts) - 1 {
		cu := labels[u]
		if cu < 0 {
			continue
		}
		degree[cu] += float64(verts[u+1] - verts[u])
		for _, v := range edges[verts[u]:verts[u+1]] {
			if labels[v] == cu {
				inside[cu]++
			}
		}
	}
	var q float64
	for i := range k {
		q += inside[i]/m2 - (degree[i]/m2)*(degree[i]/m2)
	}
	return q
}

// nmi returns the normalised mutual information 2·I(A;B)/(H(A)+H(B)) of the
// partitions a and b (Danon et al., J. Stat. Mech. 2005, P09008; arithmetic
// normalisation), over the positions where both labels are >= 0, with
// natural logarithms. Two single-block partitions (H(A)+H(B) = 0) have NMI 1.
func nmi(a, b []int) float64 {
	type pair struct{ x, y int }
	joint := map[pair]int{}
	ca, cb := map[int]int{}, map[int]int{}
	n := 0
	for i := range min(len(a), len(b)) {
		if a[i] < 0 || b[i] < 0 {
			continue
		}
		joint[pair{a[i], b[i]}]++
		ca[a[i]]++
		cb[b[i]]++
		n++
	}
	if n == 0 {
		return 0
	}
	nf := float64(n)
	entropy := func(counts map[int]int) float64 {
		keys := slices.Sorted(func(yield func(int) bool) {
			for k := range counts {
				if !yield(k) {
					return
				}
			}
		})
		var h float64
		for _, k := range keys {
			p := float64(counts[k])
			h += p / nf * math.Log(nf/p)
		}
		return h
	}
	ha, hb := entropy(ca), entropy(cb)
	if ha+hb == 0 {
		return 1
	}
	pairs := make([]pair, 0, len(joint))
	for p := range joint {
		pairs = append(pairs, p)
	}
	slices.SortFunc(pairs, func(p, q pair) int { return cmp.Or(cmp.Compare(p.x, q.x), cmp.Compare(p.y, q.y)) })
	var mi float64
	for _, p := range pairs {
		nab := float64(joint[p])
		mi += nab / nf * math.Log(nf*nab/(float64(ca[p.x])*float64(cb[p.y])))
	}
	return 2 * mi / (ha + hb)
}

// labelPropagationOptions returns the default label-propagation options with
// the run seed: asynchronous mode draws its update order and tie-breaks from
// it, so quality values are deterministic per seed and vary with it.
func labelPropagationOptions(seed uint64) community.LabelPropagationOptions {
	opts := community.DefaultLabelPropagationOptions()
	opts.Seed = seed
	return opts
}

func (f *family) modularityTask() *perf.TaskType {
	return &perf.TaskType{
		Name: "Modularity", Unit: "node", Packages: []string{"search/community", "graph/csr"},
		Params: []perf.ParamSpec{
			{Name: "algorithm", Kind: perf.KindString, Default: AlgoLeiden, Doc: "leiden or labelpropagation"},
			{Name: "graph", Kind: perf.KindString, Default: GenCliques, Doc: "fixture name"},
		},
		Check: oneOf("algorithm", AlgoLeiden, AlgoLabelPropagation),
		New: func(p perf.Params) (perf.Task, error) {
			algo, e1 := p.Str("algorithm")
			name, e2 := p.Str("graph")
			if err := errors.Join(e1, e2); err != nil {
				return nil, err
			}
			var fx *fixture
			var part community.Partition
			var lpa community.LabelPropagationOptions
			ok := false
			return &adapter{
				setup: func(_ context.Context, rc *perf.RunContext) (err error) {
					ok = false
					seed, err := rc.Seed()
					if err != nil {
						return err
					}
					lpa = labelPropagationOptions(seed)
					fx, err = f.get(rc, name)
					if err == nil {
						fx.g.Prepare(csrfix.ViewSym) // build the undirected view outside the measured region
					}
					return err
				},
				do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					var err error
					if algo == AlgoLeiden {
						part, err = community.LeidenCtx(ctx, fx.g.Sym(), community.DefaultLeidenOptions())
					} else {
						part, err = community.LabelPropagationCtx(ctx, fx.g.Sym(), lpa)
					}
					ok = err == nil
					return perf.Result{Count: int64(len(fx.g.Live))}, err
				},
				verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					return labelsDigest(part.Community), nil
				},
				teardown: func(_ context.Context, rc *perf.RunContext, _ perf.Result) error {
					if !ok {
						return nil
					}
					ok = false
					if len(part.Community) != fx.g.N {
						return fmt.Errorf("quality: %s returned %d labels for %d node ids", algo, len(part.Community), fx.g.N)
					}
					q := modularity(fx.g.Sym(), part.Community)
					if q < -0.5 || q > 1 {
						return fmt.Errorf("quality: modularity %v outside [-1/2, 1]", q)
					}
					units, vals := []string{UnitModularity}, []float64{q}
					if fx.planted != nil {
						v := nmi(part.Community, fx.planted)
						if v < 0 || v > 1+1e-12 {
							return fmt.Errorf("quality: NMI %v outside [0, 1]", v)
						}
						units, vals = append(units, UnitNMI), append(vals, v)
					}
					return f.record(rc, "Modularity", name+"/"+algo, units, vals)
				},
			}, nil
		},
	}
}

// pageRankRef is the power iteration centrality.PageRank documents, over c:
// uniform start over live nodes, dangling mass redistributed uniformly over
// live nodes, run until the L1 change is below 1e-14 (or 100 000
// iterations).
func pageRankRef(c *csr.CSR[float64], damping float64) []float64 {
	verts := c.VerticesSlice()
	edges := c.EdgesSlice()
	n := len(verts) - 1
	live := c.LiveMask()
	nl := 0
	for _, ok := range live {
		if ok {
			nl++
		}
	}
	cur, next := make([]float64, n), make([]float64, n)
	if nl == 0 {
		return cur
	}
	for v, ok := range live {
		if ok {
			cur[v] = 1 / float64(nl)
		}
	}
	for range 100_000 {
		var dangling float64
		for v, ok := range live {
			if ok && verts[v+1] == verts[v] {
				dangling += cur[v]
			}
		}
		base := (1-damping)/float64(nl) + damping*dangling/float64(nl)
		for v := range next {
			next[v] = 0
			if live[v] {
				next[v] = base
			}
		}
		for u := range n {
			deg := float64(verts[u+1] - verts[u])
			for _, v := range edges[verts[u]:verts[u+1]] {
				next[v] += damping * cur[u] / deg
			}
		}
		var delta float64
		for v := range n {
			delta += math.Abs(next[v] - cur[v])
		}
		cur, next = next, cur
		if delta < 1e-14 {
			break
		}
	}
	return cur
}

// errorsOf returns the L1 and maximum absolute differences of got and want.
func errorsOf(got, want []float64) (l1, maxAbs float64) {
	for i := range want {
		var g float64
		if i < len(got) {
			g = got[i]
		}
		d := math.Abs(g - want[i])
		l1 += d
		maxAbs = max(maxAbs, d)
	}
	return l1, maxAbs
}

func (f *family) pageRankErrorTask() *perf.TaskType {
	return &perf.TaskType{
		Name: "PageRankError", Unit: "node", Packages: []string{"search/centrality", "graph/csr"},
		Params: []perf.ParamSpec{
			{Name: "graph", Kind: perf.KindString, Default: GenRMAT, Doc: "fixture name"},
			{Name: "tolerance", Kind: perf.KindFloat, Default: "1e-6", Doc: "convergence tolerance (synthetic fixtures)"},
			{Name: "damping", Kind: perf.KindFloat, Default: "0.85", Doc: "damping factor (synthetic fixtures)"},
		},
		New: func(p perf.Params) (perf.Task, error) {
			name, e1 := p.Str("graph")
			tol, e2 := p.Float("tolerance")
			damping, e3 := p.Float("damping")
			if err := errors.Join(e1, e2, e3); err != nil {
				return nil, err
			}
			var fx *fixture
			var ranks []float64
			var it int
			var opts centrality.PageRankOptions
			ok := false
			return &adapter{
				setup: func(_ context.Context, rc *perf.RunContext) (err error) {
					ok = false
					if fx, err = f.get(rc, name); err != nil {
						return err
					}
					fx.g.Prepare(csrfix.ViewSym.If(!fx.directed)) // build the undirected view outside the measured region
					opts = centrality.PageRankOptions{Damping: damping, Tolerance: tol, MaxIterations: 100}
					if fx.ga != nil {
						opts, err = fx.ga.pageRankOptions()
					}
					return err
				},
				do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					var err error
					ranks, it, err = centrality.PageRankCtx(ctx, fx.view(), opts)
					ok = err == nil
					return perf.Result{Count: int64(len(fx.g.Live))}, err
				},
				verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					return csrfix.Fold(floatsDigest(ranks), uint64(it)), nil //nolint:gosec // G115: it >= 0
				},
				teardown: func(_ context.Context, rc *perf.RunContext, _ perf.Result) error {
					if !ok {
						return nil
					}
					ok = false
					var ref []float64
					var err error
					if fx.ga != nil {
						ref, err = fx.ga.floatRef("PR")
					} else {
						ref, err = csrfix.MemoOf(fx.g, fmt.Sprintf("quality/pagerank/%g", opts.Damping), func() ([]float64, error) {
							return pageRankRef(fx.view(), opts.Damping), nil
						})
					}
					if err != nil {
						return err
					}
					l1, maxAbs := errorsOf(ranks, ref)
					return f.record(rc, "PageRankError", name, []string{UnitL1Error, UnitMaxError}, []float64{l1, maxAbs})
				},
			}, nil
		},
	}
}

// Defaults of PlannerQError: a query set whose operators the planner
// estimates (rmp #3270): equality and range filters on a labelled scan
// (MCV and histogram estimates over refreshed statistics) and single-type
// directed expands from a labelled source (count-store degree estimates),
// over the LDBC fixture's labels and relationship types. On this fixture the
// integer and equality estimates are exact; the string range filters (qe9,
// qe10) are interpolated within histogram buckets, so their q-error exceeds 1. The LDBC read
// queries are not used: their filters (IS NOT NULL, an unlabelled scan) have
// no estimator, so every reported q-error was 1.
const (
	DefaultQErrorDir     = "bench/perf/scripts/quality/qerror"
	DefaultQErrorQueries = "qe1,qe2,qe3,qe4,qe5,qe6,qe7,qe8,qe9,qe10"
)

// qerrorScales maps the scale property to the ldbc fixture size, as the
// execution family's CypherEngine does (Person count, KNOWS per Person).
var qerrorScales = map[string][2]int{
	perf.ScaleTiny:  {300, 4},
	perf.ScaleSmall: {5000, 8},
	perf.ScaleLarge: {50000, 16},
}

// moduleRoot returns path joined to the module root found by walking up from
// the working directory, or path itself when absolute.
func moduleRoot(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		b, err := os.ReadFile(filepath.Join(dir, "go.mod")) //nolint:gosec // G304: walking up to the module root
		if err == nil && strings.HasPrefix(string(b), "module github.com/FlavioCFOliveira/GoGraph\n") {
			return filepath.Join(dir, path), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("quality: %s: no module root above the working directory", path)
		}
		dir = parent
	}
}

// opRows is one operator line of a ProfileTable: its estimated rows (-1
// when it has none) and its actual rows.
type opRows struct {
	op       string
	est, act int64
}

// parseProfileTable extracts the operator lines of a cypher.Engine
// ProfileTable rendering: the Operator, Est.Rows and Rows cells of every row
// above the Total line. An Est.Rows cell "N" or "~N" is an estimate, "-" is
// none (est -1). A table without an Est.Rows column has no estimates.
func parseProfileTable(s string) ([]opRows, error) {
	var head []string
	var out []opRows
	for line := range strings.SplitSeq(s, "\n") {
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if head == nil {
			head = cells
			continue
		}
		if len(cells) < len(head) {
			return nil, fmt.Errorf("quality: profile row %q has %d cells, header %d", line, len(cells), len(head))
		}
		// An operator cell may itself hold "|": the trailing columns are fixed.
		extra := len(cells) - len(head)
		cell := func(col string) (string, bool) {
			i := slices.Index(head, col)
			if i < 0 {
				return "", false
			}
			if i == 0 {
				return strings.Join(cells[:1+extra], "|"), true
			}
			return cells[i+extra], true
		}
		op, _ := cell("Operator")
		if op == "Total" {
			break
		}
		rowsCell, ok := cell("Rows")
		if !ok {
			return nil, fmt.Errorf("quality: profile table has no Rows column: %v", head)
		}
		act, err := strconv.ParseInt(rowsCell, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("quality: profile Rows cell %q: %w", rowsCell, err)
		}
		r := opRows{op: op, est: -1, act: act}
		if e, ok := cell("Est.Rows"); ok && e != "-" && e != "" {
			if r.est, err = strconv.ParseInt(strings.TrimPrefix(e, "~"), 10, 64); err != nil {
				return nil, fmt.Errorf("quality: profile Est.Rows cell %q: %w", e, err)
			}
		}
		out = append(out, r)
	}
	if head == nil {
		return nil, fmt.Errorf("quality: no profile table in %q", s)
	}
	return out, nil
}

// qError returns max(e/a, a/e) with e and a clamped to at least 1, the
// convention of Moerkotte, Neumann and Steidl (PVLDB 2(1), 2009) that keeps
// every q-error finite and >= 1 when a count is 0.
func qError(est, act int64) float64 {
	e, a := float64(max(est, 1)), float64(max(act, 1))
	return max(e/a, a/e)
}

// median returns the median of xs (the mean of the two middle values for an
// even count); xs is sorted in place.
func median(xs []float64) float64 {
	slices.Sort(xs)
	n := len(xs)
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}

// qeState is the fixture and engine one PlannerQError execution profiles.
type qeState struct {
	fix *benchfix.Fixture
	eng *cypher.Engine
}

func (s *qeState) close() error {
	if s.fix == nil {
		return nil
	}
	err := errors.Join(s.eng.Close(), s.fix.Close(), s.fix.Erase())
	s.fix, s.eng = nil, nil
	return err
}

func (f *family) plannerQErrorTask() *perf.TaskType {
	return &perf.TaskType{
		Name: "PlannerQError", Unit: "query", Packages: []string{"cypher", "cypher/explain", "graph/index/stats"}, Serial: true,
		Params: []perf.ParamSpec{
			{Name: "dir", Kind: perf.KindString, Default: DefaultQErrorDir, Doc: "query directory (relative to the module root)"},
			{Name: "queries", Kind: perf.KindString, Default: DefaultQErrorQueries, Doc: "comma-separated read query names, without .cypher"},
		},
		New: func(p perf.Params) (perf.Task, error) {
			dir, e1 := p.Str("dir")
			names, e2 := p.Str("queries")
			if err := errors.Join(e1, e2); err != nil {
				return nil, err
			}
			var st qeState
			var qs []feed.Query
			var tables []string
			ok := false
			params := map[string]expr.Value{"p0": expr.IntegerValue(0)} // built once, read-only
			return &adapter{
				setup: func(ctx context.Context, rc *perf.RunContext) error {
					ok = false
					tables = tables[:0]
					root, err := moduleRoot(dir)
					if err != nil {
						return err
					}
					all, err := feed.LoadQueryFiles(os.DirFS(root), "*.cypher")
					if err != nil {
						return err
					}
					qs = qs[:0]
					for n := range strings.SplitSeq(names, ",") {
						i := slices.IndexFunc(all, func(q feed.Query) bool { return q.Name == strings.TrimSpace(n) })
						if i < 0 {
							return fmt.Errorf("%w: query %q not in %s", perf.ErrInvalidValue, n, root)
						}
						qs = append(qs, all[i])
					}
					scale, err := rc.PropStr(perf.PropScale)
					if err != nil {
						return err
					}
					size, known := qerrorScales[scale]
					if !known {
						return fmt.Errorf("%w: scale %q", perf.ErrInvalidValue, scale)
					}
					seed, err := rc.Seed()
					if err != nil {
						return err
					}
					spec := benchfix.Spec{Generator: benchfix.GenLDBC, Nodes: size[0], Degree: size[1], Seed: seed, Target: benchfix.Memory}
					if st.fix, err = benchfix.OpenRun(ctx, rc, spec); err != nil {
						return err
					}
					if err := benchfix.VerifyRun(rc, st.fix); err != nil {
						err = errors.Join(err, st.fix.Graph().Close(), st.fix.Close(), st.fix.Erase())
						st.fix = nil
						return err
					}
					st.eng = cypher.NewEngineWithOptions(st.fix.Graph(), cypher.EngineOptions{})
					// Filter estimates exist only over fresh statistics (rmp
					// #3270 log): without them every Filter renders "-".
					if err := st.eng.RefreshStatistics(ctx); err != nil {
						return errors.Join(err, st.close())
					}
					return nil
				},
				// Do profiles every query and keeps the tables; verify digests
				// the query names after the clock stops and marks the tables
				// for Teardown (the engine calls it only after Do succeeded).
				do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					for _, q := range qs {
						t, err := st.eng.ProfileTable(ctx, q.Text, params)
						if err != nil {
							return perf.Result{}, fmt.Errorf("quality: profile %s: %w", q.Name, err)
						}
						tables = append(tables, t)
					}
					return perf.Result{Count: int64(len(qs))}, nil
				},
				verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
					ok = true
					var h uint64
					for _, q := range qs {
						h = csrfix.Fold(h, csrfix.HashString(q.Name))
					}
					return h, nil
				},
				teardown: func(_ context.Context, rc *perf.RunContext, _ perf.Result) error {
					defer func() { ok = false }()
					if !ok {
						return st.close()
					}
					errs := []error{}
					estimated := 0
					for i, q := range qs {
						ops, err := parseProfileTable(tables[i])
						if err != nil {
							errs = append(errs, err)
							continue
						}
						var qe []float64
						for _, o := range ops {
							if o.est >= 0 {
								qe = append(qe, qError(o.est, o.act))
							}
						}
						if len(qe) == 0 {
							continue
						}
						estimated++
						worst := slices.Max(qe)
						errs = append(errs, f.record(rc, "PlannerQError", q.Name, []string{UnitQErrorMedian, UnitQErrorMax}, []float64{median(qe), worst}))
					}
					if estimated == 0 && len(errs) == 0 {
						errs = append(errs, errors.New("quality: no profiled operator carries an estimate"))
					}
					return errors.Join(append(errs, st.close())...)
				},
			}, nil
		},
	}
}
