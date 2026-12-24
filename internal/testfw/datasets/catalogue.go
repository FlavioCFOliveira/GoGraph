package datasets

import (
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Source names the loader family a dataset is read with.
type Source string

// The dataset sources.
const (
	// SourceGraphalytics is an LDBC Graphalytics dataset, downloaded and
	// verified by shapegen.GraphalyticsDir.
	SourceGraphalytics Source = "graphalytics"
	// SourceSNAP is a Stanford SNAP edge list, downloaded and verified by
	// shapegen.LoadSNAP.
	SourceSNAP Source = "snap"
	// SourceCSRFix is a generator of bench/perf/tasks/graphcore/csrfix.
	SourceCSRFix Source = "csrfix"
	// SourceRMAT is the Graph500 R-MAT generator of bench/rmat.
	SourceRMAT Source = "rmat"
	// SourceDIMACS9 is the synthetic road-like graph of bench/dimacs9.
	SourceDIMACS9 Source = "dimacs9"
	// SourceSNB is the LDBC-SNB-like fixture of bench/perf/fixture
	// (generator ldbc-snb).
	SourceSNB Source = "snb"
	// SourceLDBC is the synthetic social graph of bench/ldbc.
	SourceLDBC Source = "ldbc"
	// SourcePortalBase is the Portal BASE family of
	// bench/perf/tasks/portalbase.
	SourcePortalBase Source = "portalbase"
)

// Dataset is one catalogue row: its name, loader family, size, shape and the
// test layer it belongs to.
//
// Nodes and Edges are the published sizes of a downloaded dataset, or the
// sizes a generator produces by construction; 0 means the size is known
// only after loading. For a directed dataset Edges counts arcs; for an
// undirected Graphalytics dataset it counts undirected edges, each loaded as
// one arc. Directed and Weighted are the dataset's shape; for the rows whose
// flags are read from the dataset's .properties at load (Graphalytics
// dota-league and cit-Patents) both are false here and the loaded ArcSet
// carries them.
//
// A Dataset is a plain value, safe for concurrent use.
type Dataset struct {
	Name     string
	Source   Source
	Nodes    int64
	Edges    int64
	Directed bool
	Weighted bool
	Layer    testfw.LayerKind

	// flagsAtLoad marks a row whose Directed and Weighted come from the
	// dataset's own .properties at load and are not checked against the row.
	flagsAtLoad bool
	// gen is the generator name (csrfix) or the generator preset (others).
	gen string
	// size parametrises the generator: log2 of the node count (csrfix,
	// rmat), the vertex count (dimacs9, ldbc), the person count (snb).
	size int64
	// degree is the average out-degree (csrfix, snb), the edge factor
	// (rmat) or the requested edge count (dimacs9, ldbc).
	degree int64
}

// syntheticSeed is the seed of every synthetic row, so that a dataset name
// denotes exactly one graph across tests, runs and processes.
const syntheticSeed = 1

// csrfixDegree is the bench's default csrfix average out-degree
// (bench/perf/tasks/graphcore/csrfix, parameter "degree").
const csrfixDegree = 8

// csrfixGenerators are the csrfix generators of the catalogue, in the
// bench's order.
var csrfixGenerators = []string{csrfix.GenRMAT, csrfix.GenSimple, csrfix.GenGrid, csrfix.GenNegDAG, csrfix.GenDAG, csrfix.GenEuler}

// catalogue is the immutable list of rows, built once.
var catalogue = buildCatalogue()

func buildCatalogue() []Dataset {
	rows := make([]Dataset, 0, 8+3*len(csrfixGenerators)+3+6)
	rows = append(rows, []Dataset{
		{Name: "example-directed", Source: SourceGraphalytics, Nodes: 10, Edges: 17, Directed: true, Weighted: true, Layer: testfw.Short},
		{Name: "example-undirected", Source: SourceGraphalytics, Nodes: 9, Edges: 12, Weighted: true, Layer: testfw.Short},
		{Name: "kgs", Source: SourceGraphalytics, Nodes: 832_247, Edges: 17_891_698, Weighted: true, Layer: testfw.Soak},
		{Name: "dota-league", Source: SourceGraphalytics, Nodes: 61_170, Edges: 50_870_313, Layer: testfw.Nightly, flagsAtLoad: true},
		{Name: "cit-Patents", Source: SourceGraphalytics, Nodes: 3_774_768, Edges: 16_518_947, Layer: testfw.Nightly, flagsAtLoad: true},
		{Name: "cit-HepPh", Source: SourceSNAP, Nodes: 34_546, Edges: 421_578, Directed: true, Layer: testfw.Soak},
		{Name: "web-Google", Source: SourceSNAP, Nodes: 875_713, Edges: 5_105_039, Directed: true, Layer: testfw.Soak},
		{Name: "soc-LiveJournal1", Source: SourceSNAP, Nodes: 4_847_571, Edges: 68_993_773, Directed: true, Layer: testfw.Nightly},
	}...)
	for _, gen := range csrfixGenerators {
		for _, s := range []struct {
			log2  int64
			layer testfw.LayerKind
		}{{8, testfw.Short}, {14, testfw.Soak}, {20, testfw.Nightly}} {
			rows = append(rows, csrfixRow(gen, s.log2, s.layer))
		}
	}
	for _, s := range []struct {
		scale int64
		layer testfw.LayerKind
	}{{6, testfw.Short}, {14, testfw.Soak}, {20, testfw.Nightly}} {
		// Edge factor 16 (rmat.DefaultSpec); scale 6 gives 2^10 arcs. The
		// node count is that of the vertices some arc touches, known only
		// after generation (the loader sees the edge stream alone).
		rows = append(rows, Dataset{Name: fmt.Sprintf("graph500-rmat-%d", s.scale), Source: SourceRMAT,
			Edges: 16 << s.scale, Directed: true, Layer: s.layer, size: s.scale, degree: 16})
	}
	rows = append(rows,
		// dimacs9.Default(): 24 000 vertices, 60 000 requested edges (the
		// generator decides the realised arc count).
		Dataset{Name: "dimacs9-24k", Source: SourceDIMACS9, Nodes: 24_000, Directed: true, Weighted: true, Layer: testfw.Soak, size: 24_000, degree: 60_000},
		// The perf execution family's scales tiny and small (the default):
		// 300 Person nodes of degree 4, 5000 of degree 8.
		Dataset{Name: "snb-tiny", Source: SourceSNB, Directed: true, Weighted: true, Layer: testfw.Short, size: 300, degree: 4},
		Dataset{Name: "snb-default", Source: SourceSNB, Directed: true, Weighted: true, Layer: testfw.Soak, size: 5000, degree: 8},
		// bench/ldbc ScaleSF1: 60 000 vertices, 600 000 edges.
		Dataset{Name: "ldbc-sf1", Source: SourceLDBC, Directed: true, Weighted: true, Layer: testfw.Nightly, size: 60_000, degree: 600_000},
		Dataset{Name: "portalbase-tiny", Source: SourcePortalBase, Directed: true, Weighted: true, Layer: testfw.Short, gen: "tiny"},
		Dataset{Name: "portalbase-full", Source: SourcePortalBase, Directed: true, Weighted: true, Layer: testfw.Nightly, gen: "large"},
	)
	return rows
}

// csrfixRow returns the csrfix row of generator gen at 2^log2 nodes. The
// sizes fixed by construction (csrfix.go) are stated: n nodes for every
// generator but dag (shapegen.BuildDepDAG chooses its own layer sizes);
// n·degree arcs for rmat (a multigraph keeping every drawn arc),
// 4·side·(side−1) for grid (side = √n, both directions of each lattice edge)
// and n·(degree/2) for euler; simple and negdag drop or merge drawn arcs.
func csrfixRow(gen string, log2 int64, layer testfw.LayerKind) Dataset {
	n := int64(1) << log2
	d := Dataset{Name: fmt.Sprintf("csrfix-%s-%d", gen, log2), Source: SourceCSRFix, Nodes: n,
		Directed: gen != csrfix.GenSimple, Weighted: true, Layer: layer, gen: gen, size: log2, degree: csrfixDegree}
	switch gen {
	case csrfix.GenRMAT:
		d.Edges = n * csrfixDegree
	case csrfix.GenGrid:
		side := int64(1) << (log2 / 2)
		d.Edges = 4 * side * (side - 1)
	case csrfix.GenEuler:
		d.Edges = n * (csrfixDegree / 2)
	case csrfix.GenDAG:
		d.Nodes = 0
	}
	return d
}

// Catalogue returns a copy of every catalogue row, in catalogue order.
func Catalogue() []Dataset { return slices.Clone(catalogue) }

// Lookup returns the catalogue row named name.
func Lookup(name string) (Dataset, bool) {
	i := slices.IndexFunc(catalogue, func(d Dataset) bool { return d.Name == name })
	if i < 0 {
		return Dataset{}, false
	}
	return catalogue[i], true
}

// lookup is Lookup with an error naming the unknown dataset.
func lookup(name string) (Dataset, error) {
	d, ok := Lookup(name)
	if !ok {
		return Dataset{}, fmt.Errorf("%w: %q", ErrUnknownDataset, name)
	}
	return d, nil
}
