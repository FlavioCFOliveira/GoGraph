package tck_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/cucumber/godog"

	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// tckRandomSample is the number of scenarios the short layer runs: scenario
// declarations are drawn from the seed until the scenarios they expand to (one
// for a Scenario, one per Examples row for a Scenario Outline) reach it. It
// keeps cypher/tck inside its -race budget (docs/test-layers.md), which
// TestTCKExecution alone already takes most of; the soak and nightly layers
// run the whole suite.
const tckRandomSample = 100

// scenarioDeclRE matches the line that declares a scenario in a feature file;
// godog selects a scenario by the line number of that declaration.
var scenarioDeclRE = regexp.MustCompile(`^\s*Scenario( Outline)?:`)

// examplesRE matches the line that opens an Examples table of an outline.
var examplesRE = regexp.MustCompile(`^\s*Examples:`)

// scenarioDecl is one scenario declaration of a feature file.
type scenarioDecl struct {
	path      string // godog path "features/<file>:<line>"
	scenarios int    // scenarios it expands to
}

// TestTCKRandomConfig runs openCypher TCK scenarios on stores and engines
// configured by internal/testfw/engcfg: one semantically neutral configuration
// (paged-engine options, Cypher planner options, GOMAXPROCS) is drawn from the
// test seed, and every scenario of the run opens its store and engine with it.
// A neutral option must never change a result, so every scenario must pass:
// a failure is a configuration-dependent engine defect, reproduced by the
// REPRODUCE line the framework prints (seed, with the drawn values on the
// NOTE line and GOGRAPH_TEST_PIN to force one).
//
// The short layer runs at least tckRandomSample scenarios, whole declarations
// sampled by the seed; the soak and nightly layers run all
// tckExecutionBaseline scenarios. Either way the run must execute exactly the
// scenarios the feature files declare for its paths.
func TestTCKRandomConfig(t *testing.T) {
	env := testfw.Begin(t)
	d := engcfg.New(t, env).OSBackend()
	procs := d.GOMAXPROCS()
	popts, pchoice := d.Paged()
	// fsync is not under test here, and elided as in TestTCKExecution: every
	// scenario commits on a throwaway store.
	popts.NoSync = true
	eopts, echoice := d.Engine()
	t.Logf("TCK random config: GOMAXPROCS=%d; %s; %s", procs, pchoice, echoice)
	cfg := &scenarioConfig{
		store:  store.Options[string, float64]{Codec: txn.NewStringCodec()},
		paged:  popts,
		engine: eopts,
	}

	decls := scenarioDeclarations(t, tck.FeatureFiles())
	declared := 0
	for _, dc := range decls {
		declared += dc.scenarios
	}
	if declared != tckExecutionBaseline {
		t.Fatalf("TCK random config: the feature files declare %d scenarios, want %d", declared, tckExecutionBaseline)
	}
	full := testfw.Layer() != testfw.Short
	paths, want := []string{"features"}, declared
	if !full {
		rng := env.Rand()
		rng.Shuffle(len(decls), func(i, j int) { decls[i], decls[j] = decls[j], decls[i] })
		paths, want = nil, 0
		for _, dc := range decls {
			if want >= tckRandomSample {
				break
			}
			paths = append(paths, dc.path)
			want += dc.scenarios
		}
		slices.Sort(paths)
	}

	type failure struct{ uri, name, err string }
	var (
		mu    sync.Mutex
		fails []failure
	)
	initWorld := scenarioInitializer(cfg)
	init := func(sc *godog.ScenarioContext) {
		initWorld(sc)
		sc.After(func(ctx context.Context, s *godog.Scenario, err error) (context.Context, error) {
			if err == nil || errors.Is(err, errInconclusive) {
				return ctx, nil
			}
			mu.Lock()
			defer mu.Unlock()
			fails = append(fails, failure{uri: s.Uri, name: s.Name, err: err.Error()})
			return ctx, nil
		})
	}

	var buf bytes.Buffer
	suite := godog.TestSuite{
		Name:                "openCypher TCK, random configuration",
		ScenarioInitializer: init,
		Options: &godog.Options{
			Format:   "progress",
			Paths:    paths,
			FS:       tck.FeatureFiles(),
			Output:   &buf,
			NoColors: true,
		},
	}
	inconclusiveBefore := inconclusiveCount()
	suite.Run()
	inconclusive := inconclusiveCount() - inconclusiveBefore

	raw := buf.Bytes()
	total, passed, ok := parseScenarioSummary(raw)
	if !ok {
		t.Fatalf("TCK random config: no scenario summary in the godog output:\n%s", raw)
	}
	undefined := parseUndefinedCount(raw)
	t.Logf("TCK random config: %d scenarios from %d paths, %d passed, %d undefined, %d inconclusive",
		total, len(paths), passed, undefined, inconclusive)
	if inconclusive > 0 {
		t.Logf("TCK random config: %d scenario(s) INCONCLUSIVE (slow host): this run is not evidence for them", inconclusive)
	}
	for _, f := range fails {
		t.Errorf("TCK random config: scenario failed: %s %q: %s", f.uri, f.name, f.err)
	}
	if undefined > 0 {
		t.Errorf("TCK random config: %d scenario(s) with undefined steps", undefined)
	}
	if passed+inconclusive != total {
		t.Errorf("TCK random config: %d of %d scenarios passed (+%d inconclusive); every scenario must pass",
			passed, total, inconclusive)
	}
	if total != want {
		t.Errorf("TCK random config: %d scenarios ran, want %d", total, want)
	}
}

// scenarioDeclarations returns every scenario declaration of the feature
// files under features/ in fsys, in lexical file order and line order, with
// the number of scenarios each expands to: 1 for a Scenario, the number of
// Examples rows (each table's first row is its header) for a Scenario Outline.
func scenarioDeclarations(t *testing.T, fsys fs.FS) []scenarioDecl {
	t.Helper()
	var decls []scenarioDecl
	err := fs.WalkDir(fsys, "features", func(path string, de fs.DirEntry, err error) error {
		if err != nil || de.IsDir() || !strings.HasSuffix(path, ".feature") {
			return err
		}
		b, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		var (
			cur              = -1 // index in decls of the file's last declaration
			outline, inTable bool
			header           bool
		)
		sc := bufio.NewScanner(bytes.NewReader(b))
		for line := 1; sc.Scan(); line++ {
			text := sc.Bytes()
			switch m := scenarioDeclRE.FindSubmatch(text); {
			case m != nil:
				decls = append(decls, scenarioDecl{path: fmt.Sprintf("%s:%d", path, line)})
				cur = len(decls) - 1
				outline, inTable = len(m[1]) > 0, false
				if !outline {
					decls[cur].scenarios = 1
				}
			case cur >= 0 && outline && examplesRE.Match(text):
				inTable, header = true, true
			case inTable && bytes.HasPrefix(bytes.TrimSpace(text), []byte("|")):
				if header {
					header = false
				} else {
					decls[cur].scenarios++
				}
			}
		}
		return sc.Err()
	})
	if err != nil {
		t.Fatalf("TCK random config: list scenario declarations: %v", err)
	}
	return decls
}
