package execution_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

// rebindRun runs body after a memory engine and returns its records by their path.
func rebindRun(t *testing.T, body string) map[string][]perftest.Record {
	t.Helper()
	script := filepath.Join(testbin.TempDir(t), "rebind.bench")
	src := "seed = 20261207\nscale = tiny\nworkers = sweep(w: 1, 2)\n---\nCypherEngine(target: \"memory\")\n" + body
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := perftest.ReadRecords(perftest.Run(t, script))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]perftest.Record{}
	for _, r := range recs {
		out[r.Path] = append(out[r.Path], r)
	}
	return out
}

// only returns the one record that a run of body gives for a block named "Q".
func only(t *testing.T, recs map[string][]perftest.Record, block string) perftest.Record {
	t.Helper()
	var found []perftest.Record
	for path, rs := range recs {
		if filepath.Base(path) == "CypherQuery" && filepath.Base(filepath.Dir(path)) == block {
			found = append(found, rs...)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d records in block %s of %v", len(found), block, recs)
	}
	return found[0]
}

// TestSecondCypherQueriesBindsItsOwn: a CypherQueries with other parameters replaces the queries of the one before. The
// second query's rows are those of a run that has only it. Before, the second task was ignored and
// both blocks measured the first query.
func TestSecondCypherQueriesBindsItsOwn(t *testing.T) {
	const bind = "CypherQueries(files: \"%s\", golden: \"\", width: 1, reps: 1)\n{ \"%s\" CypherQuery } : 1\n"
	first, second := fmt.Sprintf(bind, "ic1", "First"), fmt.Sprintf(bind, "ic2", "Second")
	both := rebindRun(t, first+second+"ResetInputs\n{ \"Again\" CypherQuery } : 1\n")
	alone := only(t, rebindRun(t, second), "Second")
	one, two, again := only(t, both, "First"), only(t, both, "Second"), only(t, both, "Again")
	if one.Digest == alone.Digest {
		t.Fatalf("both queries give digest %s: the test proves nothing", one.Digest)
	}
	if two.Digest != alone.Digest || two.Count != alone.Count {
		t.Errorf("the second query gives %d rows, digest %s; alone it gives %d, digest %s", two.Count, two.Digest, alone.Count, alone.Digest)
	}
	if again.Digest != two.Digest {
		t.Errorf("after ResetInputs the feed gives digest %s, want that of its first item, %s", again.Digest, two.Digest)
	}
}

// TestSameCypherQueriesOnlyBindsTheWidth: a sweep of the workers runs one CypherQueries at each level. It goes on with the
// same feed, bound to the new width, so each level draws all of it.
func TestSameCypherQueriesOnlyBindsTheWidth(t *testing.T) {
	recs := rebindRun(t, "{ \"Level\"\n  CypherQueries(files: \"ic1,ic2\", golden: \"\", reps: 2)\n  { \"Q\" [ { CypherQuery } : * ] : ${workers} }\n  NewRound\n} : 2\n")
	perRound := map[int]int{}
	for path, rs := range recs {
		if filepath.Base(path) == "CypherQuery" {
			for _, r := range rs {
				perRound[r.Round]++
			}
		}
	}
	if len(perRound) != 2 || perRound[0] != 4 || perRound[1] != 4 {
		t.Errorf("%v executions per level, want 4 in each of 2", perRound)
	}
}
