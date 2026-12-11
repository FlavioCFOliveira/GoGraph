package portalbase_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// Shipped question scripts, run at scale tiny through the gograph-bench
// registry: every one of the 100 questions executes through
// PortalBaseQuestion or PortalBaseWrite, and Teardown checks each result
// against the section's golden file.
const (
	questionsScript   = "../../scripts/portalbase/questions.bench"
	interactiveScript = "../../scripts/portalbase/questions-sweep-interactive.bench"
	analyticalScript  = "../../scripts/portalbase/questions-sweep-analytical.bench"
)

// analyticalQuestions is the analytical class of the user decision of rmp
// sprint 380: the read and algorithm questions whose single-worker latency
// was 1 s or more in run2 of questions.bench on 2012–2014 (HEAD f36e37b).
var analyticalQuestions = []string{
	"Q017", "Q019", "Q021", "Q025", "Q032", "Q033", "Q044", "Q047", "Q048", "Q052",
	"Q053", "Q055", "Q059", "Q060", "Q061", "Q063", "Q067", "Q069", "Q071", "Q072",
	"Q074", "Q075", "Q076", "Q077", "Q078", "Q079", "Q084", "Q086", "Q087",
}

// TestQuestionScript runs questions.bench once. A second run would only
// repeat the check: every execution counts 1 and Teardown pins its digest to
// the golden file, so two passing runs always do identical work.
func TestQuestionScript(t *testing.T) {
	t.Parallel()
	perftest.Run(t, questionsScript, "scale=tiny")
}

// TestQuestionSweepScript runs each sweep script once at 1 and 2 workers
// (five rounds for the interactive script, three for the analytical one), so
// the parallel blocks and feed items beyond 0 are checked through the task
// path too. Soak layer: it costs about 18 s under -race, and
// RunSectionGolden already checks items 0–15 of every question with pools.
func TestQuestionSweepScript(t *testing.T) {
	testlayers.RequireSoak(t)
	t.Parallel()
	for _, s := range []string{interactiveScript, analyticalScript} {
		t.Run(filepath.Base(s), func(t *testing.T) {
			t.Parallel()
			perftest.Run(t, s, "scale=tiny", "workers=sweep(w: 1, 2)")
		})
	}
}

// TestQuestionScriptsPartition checks the question sets of the shipped
// scripts without running them: questions.bench lists each of the 100
// questions exactly once; every question appears in exactly one sweep script,
// exactly once; the analytical script holds exactly the analytical class and
// no write question.
func TestQuestionScriptsPartition(t *testing.T) {
	t.Parallel()
	all := make([]string, 100)
	for i := range all {
		all[i] = fmt.Sprintf("Q%03d", i+1)
	}

	single := scriptQuestions(t, questionsScript)
	if got := sortedIDs(single); !slices.Equal(got, all) {
		t.Errorf("%s lists %v, want Q001–Q100 once each", questionsScript, got)
	}

	interactive := scriptQuestions(t, interactiveScript)
	analytical := scriptQuestions(t, analyticalScript)
	sweeps := slices.Concat(interactive, analytical)
	if got := sortedIDs(sweeps); !slices.Equal(got, all) {
		t.Errorf("the sweep scripts together list %v, want Q001–Q100 once each", got)
	}
	if got := sortedIDs(analytical); !slices.Equal(got, analyticalQuestions) {
		t.Errorf("%s lists %v, want the analytical class %v", analyticalScript, got, analyticalQuestions)
	}
	for _, q := range analytical {
		if q.task != "PortalBaseQuestion" {
			t.Errorf("%s runs %s(id: %q); the analytical sweep runs no write", analyticalScript, q.task, q.id)
		}
	}
}

// scriptQuestion is one PortalBaseQuestion or PortalBaseWrite invocation.
type scriptQuestion struct {
	task, id string
}

// scriptQuestions parses path and returns its question invocations in
// script order.
func scriptQuestions(t *testing.T, path string) []scriptQuestion {
	t.Helper()
	f, err := os.Open(path) //nolint:gosec // G304: a shipped script
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // read-only file: a close error loses nothing
	s, err := script.Parse(path, f)
	if err != nil {
		t.Fatal(err)
	}
	var out []scriptQuestion
	var walk func([]script.Node)
	walk = func(nodes []script.Node) {
		for _, n := range nodes {
			switch x := n.(type) {
			case *script.Task:
				if x.Name != "PortalBaseQuestion" && x.Name != "PortalBaseWrite" {
					continue
				}
				for _, p := range x.Params {
					if p.Key != "id" {
						continue
					}
					id, err := p.Value.Str()
					if err != nil {
						t.Fatalf("%s: %s id: %v", path, x.Name, err)
					}
					out = append(out, scriptQuestion{task: x.Name, id: id})
				}
			case *script.Sequence:
				walk(x.Children)
			}
		}
	}
	walk(s.Body)
	return out
}

// sortedIDs returns the ids of qs, sorted, duplicates kept, so a comparison
// with a set of distinct ids also rejects a repeated question.
func sortedIDs(qs []scriptQuestion) []string {
	ids := make([]string, len(qs))
	for i, q := range qs {
		ids[i] = q.id
	}
	slices.Sort(ids)
	return ids
}
