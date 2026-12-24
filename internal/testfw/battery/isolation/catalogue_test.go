package isolation_test

// catalogue_test.go — the deterministic MVCC scenario catalogue
// (internal/isolationtest/catalogue) run under the snapshot-isolation contract:
// every scenario over every interleaving it declares, each transcript diffed
// against its golden, and the goldens checked against the blocking contract.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest/catalogue"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// catalogueScenarios is the number of catalogue scenarios: a scenario dropped
// from the catalogue fails the battery instead of silently checking less.
const catalogueScenarios = 158

// catalogueWorkers bounds how many scenarios run at once (the host-safety cap
// of 8 concurrent workers).
const catalogueWorkers = 8

// catalogueSoak returns the scenarios that run only in the soak layer: the 17
// that took more than 9 s each under -race on the reference host
// (darwin/arm64, 10 CPUs, 8 scenarios at a time; 16.6 to 30.8 s for the
// slowest five). With them the package exceeded its 60 s short-layer budget
// (72 s); without them the catalogue's short-layer subtests sum to about
// 200 s of -race time.
func catalogueSoak() map[string]bool {
	return map[string]bool{
		"dd01-create-index-under-open-writer-commit":   true,
		"dd01-create-index-under-open-writer-rollback": true,
		"dd02-two-indexes-writer-between":              true,
		"dd04-drop-recreate-index-with-writers":        true,
		"dd09-create-index-vs-vacuum":                  true,
		"ix04-peer-rollback-label-add-btree":           true,
		"ix04-peer-rollback-label-add-hash":            true,
		"ix05-rollback-leaves-no-trace":                true,
		"ix06-moved-out-of-index-domain":               true,
		"ix07-two-index-predicate-pinned":              true,
		"ix08-index-created-after-snapshot":            true,
		"ix10-parameter-seek-own-write":                true,
		"ro02-read-view-before-two-writers-lpg":        true,
		"ro03-read-only-tx-count-store":                true,
		"sk08-two-ids":                                 true,
		"sk10-write-skew-btree-range":                  true,
		"sk10-write-skew-hash-seek":                    true,
	}
}

// TestCatalogue runs every catalogue scenario over every interleaving it
// declares and diffs its transcript against its golden; a scenario that
// carries a property must also report no violation. The scenarios named in
// catalogueSoak run in the soak layer only.
func TestCatalogue(t *testing.T) {
	testfw.Begin(t)
	scs := catalogue.Scenarios()
	if len(scs) != catalogueScenarios {
		t.Fatalf("the catalogue holds %d scenarios, want %d", len(scs), catalogueScenarios)
	}
	known := make(map[string]bool, len(scs))
	for _, sc := range scs {
		known[sc.Name()] = true
	}
	soak := catalogueSoak()
	for name := range soak {
		if !known[name] {
			t.Fatalf("catalogueSoak names %s, which is no catalogue scenario", name)
		}
	}
	sem := make(chan struct{}, catalogueWorkers)
	for _, sc := range scs {
		t.Run(sc.ID()+"/"+sc.Name(), func(t *testing.T) {
			testfw.Begin(t).Parallel()
			if soak[sc.Name()] {
				testlayers.RequireSoak(t)
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			sc.Run(t)
		})
	}
}

// TestCatalogueGoldens checks every catalogue golden against the blocking
// contract (DML never blocks; DDL waits only for older snapshots) and that
// every catalogue golden belongs to a scenario.
func TestCatalogueGoldens(t *testing.T) {
	testfw.Begin(t)
	catalogue.CheckGoldens(t)
}
