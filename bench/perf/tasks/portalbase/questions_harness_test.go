package portalbase

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// The shared test harness of the question catalogue. Every section X has its
// own test file, questions_<x>_test.go, in package portalbase_test (the
// script runner imports perftest, which imports this package), holding
//
//	func TestQuestionsSection<X>(t *testing.T) { portalbase.RunSectionGolden(t, '<X>') }
//	func TestQuestionTasksSection<X>(t *testing.T) { runSectionScript(t, '<X>') }
//
// plus any question-specific test (in an internal file when it needs
// unexported identifiers). Regenerate a section's golden file with
//
//	go test ./bench/perf/tasks/portalbase -run TestQuestionsSection<X> -update

// updateGolden rewrites the golden file of the sections whose golden test runs.
var updateGolden = flag.Bool("update", false, "rewrite golden/questions_<section>.golden from the synthetic sample")

// questionsSeed is the seed of the shipped question scripts
// (bench/perf/scripts/portalbase/questions*.bench); the goldens are keyed by it.
const questionsSeed = 20261208

// goldenItems is the number of draws (feed items 0 … goldenItems-1) every
// question's golden entries cover: enough for a script that runs each
// question up to goldenItems times in total, over every round and worker.
const goldenItems = 16

// questionFixture builds the synthetic sample of seed questionsSeed exactly as
// PortalBaseFetch and PortalBaseIngest(path: "bulk") do at scale tiny, opens
// it, creates the schema, and builds the question state with its baseline.
func questionFixture(t *testing.T) *questionState {
	t.Helper()
	ctx := context.Background()
	truth, err := GenerateSynthetic(t.TempDir(), DefaultSyntheticSpec(questionsSeed))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "store")
	if _, err := ingestBulk(ctx, truth.Dataset, dir, DefaultDecoders); err != nil {
		t.Fatal(err)
	}
	o, err := store.OpenCtx(ctx, dir, fixture.StoreOptions(nil))
	if err != nil {
		t.Fatal(err)
	}
	e := cypher.NewEngineWithOpened(o)
	t.Cleanup(func() {
		if err := errors.Join(e.Close(), o.Close()); err != nil {
			t.Error(err)
		}
	})
	for _, s := range SchemaStatements() {
		r, err := e.Run(ctx, s, nil)
		if err == nil {
			err = errors.Join(r.Err(), r.Close())
		}
		if err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	s, _, err := newQuestionState(ctx, e, o.Graph(), perf.ScaleTiny, questionsSeed)
	if err != nil {
		t.Fatal(err)
	}
	if s.baseline, err = graphVolumes(ctx, e); err != nil {
		t.Fatal(err)
	}
	return s
}

// SectionScript returns the text of a script that runs every question of
// section once through the task types over the synthetic sample (fetch,
// ingest, open, schema, PortalBaseQuestions, the section's questions in
// catalogue order).
func SectionScript(t *testing.T, section byte) string {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "seed = %d\nscale = tiny\nfsync.latency = false\n---\n", questionsSeed)
	b.WriteString("PortalBaseFetch\nPortalBaseIngest(path: \"bulk\")\nPortalBaseOpen\nPortalBaseSchema\nPortalBaseQuestions\n")
	fmt.Fprintf(&b, "{ \"Section%c\"\n", section)
	for _, q := range sectionQuestions(t, section) {
		typ := "PortalBaseQuestion"
		if q.kind == qWrite {
			typ = "PortalBaseWrite"
		}
		fmt.Fprintf(&b, "  %s(id: %q)\n", typ, q.id)
	}
	b.WriteString("}\nRepSumByName\n")
	return b.String()
}

// sectionQuestions returns the questions of section, failing when it has none.
func sectionQuestions(t *testing.T, section byte) []*question {
	t.Helper()
	c, err := questionCatalogue()
	if err != nil {
		t.Fatal(err)
	}
	var out []*question
	for i := range c.list {
		if c.list[i].section == section {
			out = append(out, &c.list[i])
		}
	}
	if len(out) == 0 {
		t.Fatalf("section %c has no question", section)
	}
	return out
}

// runQuestion executes q once as the task does for worker w (draw, prepare,
// execute, finish) and returns the outcome and the draw's item.
func runQuestion(ctx context.Context, s *questionState, q *question, dr *drawer, w perf.Worker) (golden, int64, error) {
	d, err := dr.draw(s, q, w)
	if err != nil {
		return golden{}, 0, err
	}
	args, err := q.args(&d)
	if err != nil {
		return golden{}, 0, err
	}
	prep, err := s.prepared(ctx, q)
	if err != nil {
		return golden{}, 0, err
	}
	var r qResult
	if err := s.execute(ctx, q, prep, args, &r); err != nil {
		return golden{}, 0, err
	}
	g, err := s.finish(ctx, q, prep, args, &r)
	return g, d.Item, err
}

// RunSectionGolden runs every question of section on the synthetic sample for
// feed items 0 … goldenItems-1, in the order a serial script runs them round
// after round (item outer, catalogue order inner, so write questions see the
// history they see in a script), and compares each outcome with the
// section's golden file, or rewrites the file with -update.
func RunSectionGolden(t *testing.T, section byte) {
	t.Helper()
	ctx := context.Background()
	qs := sectionQuestions(t, section)
	s := questionFixture(t)
	scope := goldenScope(questionsSeed)
	drawers := make([]drawer, len(qs))
	got := map[string]golden{}
	for item := range int64(goldenItems) {
		for i, q := range qs {
			g, it, err := runQuestion(ctx, s, q, &drawers[i], perf.Worker{Index: 0, Width: 1, Iter: item})
			if err != nil {
				t.Fatalf("%s item %d: %v", q.id, item, err)
			}
			got[scope+" "+goldenName(q.id, it)] = g
		}
	}
	if *updateGolden {
		writeSectionGolden(t, section, got)
		return
	}
	gf, err := sectionGolden(section)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		sc, name, _ := strings.Cut(k, " ")
		if err := gf.check(sc, name, got[k]); err != nil {
			t.Error(err)
		}
	}
}

// writeSectionGolden rewrites golden/questions_<section>.golden with entries,
// sorted.
func writeSectionGolden(t *testing.T, section byte, entries map[string]golden) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "# <scope> <question@item> <rows> <digest>: rmp #3300, generated by TestQuestionsSection%c -update\n", section)
	for _, k := range slices.SortedFunc(maps.Keys(entries), cmp.Compare[string]) {
		fmt.Fprintf(&b, "%s %d %016x\n", k, entries[k].Rows, entries[k].Digest)
	}
	if err := os.WriteFile(goldenFileName(section), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s (%d entries)", goldenFileName(section), len(entries))
}
