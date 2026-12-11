package portalbase

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// goldenSynthetic are the exact totals of DefaultSyntheticSpec(7): a change
// of the generator shows here, not only as a truth/loader disagreement.
const (
	goldenSyntheticNodes = 9285
	goldenSyntheticRels  = 29115
)

func synthetic(t *testing.T) Truth {
	t.Helper()
	truth, err := GenerateSynthetic(t.TempDir(), DefaultSyntheticSpec(7))
	if err != nil {
		t.Fatal(err)
	}
	return truth
}

// TestLoadSyntheticMatchesTruth loads the synthetic sample and requires the
// exact node count of every label and relationship count of every type that
// the generator decided independently of the loader, plus the quirk outcomes.
func TestLoadSyntheticMatchesTruth(t *testing.T) {
	t.Parallel()
	truth := synthetic(t)
	res, err := load(context.Background(), truth.Dataset, discardSink{}, DefaultDecoders)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkVolumes("synthetic", res.Volumes, truth.Volumes); err != nil {
		t.Fatal(err)
	}
	if n, r := res.Volumes.TotalNodes(), res.Volumes.TotalRels(); n != goldenSyntheticNodes || r != goldenSyntheticRels {
		t.Errorf("synthetic totals %d nodes, %d relationships; golden %d, %d", n, r, goldenSyntheticNodes, goldenSyntheticRels)
	}
	if len(res.Volumes.Nodes) != 33 {
		t.Errorf("%d labels, want all 33", len(res.Volumes.Nodes))
	}
	if len(res.Volumes.Rels) != len(RelTypes()) {
		t.Errorf("%d relationship types, want %d", len(res.Volumes.Rels), len(RelTypes()))
	}
	// Every quirk of doc § 3 was met at least once.
	for _, k := range []string{
		"nif_cleaned:supplier", "entity_by_name_rows:bidder", "entity_no_key:authority", "entity_no_key:invited",
		"entity_no_key:publisher", "nif_unresolvable:supplier", "announcement_extra_rows", "announcement_cpv_repeated",
		"announcement_lot_conflicting_props", "anuncioAnterior_unresolved", "contract_IDAnuncio_unresolved_rows",
		"announcement_baseprice_not_numeric", "json_zero_xlsx_empty:precoBaseProcedimento", "json_zero_xlsx_empty:precoEstimadoProc",
		"json_zero_xlsx_empty:PrazoPropostas", "json_zero_xlsx_empty:totValorContratIni", "xlsx_more_precise:precoBaseProcedimento",
		"xlsx_more_precise:PrecoTotalEfetivo", "lot_numLot_null", "cpv_ancestor_only", "nuts_ancestor_only",
		"location_country_unresolved_to_iso", "stripped_code_value", "contract_empty_tipoprocedimento",
	} {
		if res.Fidelity[k] == 0 {
			t.Errorf("quirk %s never met", k)
		}
	}
	// Determinism: the same input gives the same counts and digest.
	again, err := load(context.Background(), truth.Dataset, discardSink{}, DefaultDecoders)
	if err != nil {
		t.Fatal(err)
	}
	if again.Digest != res.Digest || checkVolumes("again", again.Volumes, res.Volumes) != nil {
		t.Errorf("non-deterministic load: digest %x then %x", res.Digest, again.Digest)
	}
}

// TestGeneratorIsDeterministic: the same seed writes the same bytes.
func TestGeneratorIsDeterministic(t *testing.T) {
	t.Parallel()
	a, b := t.TempDir(), t.TempDir()
	for _, d := range []string{a, b} {
		if _, err := GenerateSynthetic(d, DefaultSyntheticSpec(11)); err != nil {
			t.Fatal(err)
		}
	}
	ents, err := os.ReadDir(a)
	if err != nil || len(ents) != 6*3+2 {
		t.Fatalf("%d files, %v", len(ents), err)
	}
	for _, e := range ents {
		x, _ := os.ReadFile(filepath.Join(a, e.Name())) //nolint:gosec // G304: the test's own directory
		y, _ := os.ReadFile(filepath.Join(b, e.Name())) //nolint:gosec // G304: the test's own directory
		if !bytes.Equal(x, y) {
			t.Errorf("%s differs between two generations of one seed", e.Name())
		}
	}
}

// TestIngestPathsAndOpen ingests the synthetic sample through both paths,
// opens each store, counts every label and type through Cypher, and builds
// the schema of doc § 5.4.
func TestIngestPathsAndOpen(t *testing.T) {
	t.Parallel()
	truth := synthetic(t)
	ctx := context.Background()
	digests := make([]uint64, 0, 2)
	for _, path := range []string{PathBulk, PathTxn} {
		dir := filepath.Join(t.TempDir(), "store")
		var (
			res LoadResult
			err error
		)
		if path == PathBulk {
			res, err = ingestBulk(ctx, truth.Dataset, dir, DefaultDecoders)
		} else {
			res, err = ingestTxn(ctx, truth.Dataset, dir, 997, DefaultDecoders)
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		digests = append(digests, res.Digest)
		o, err := store.OpenCtx(ctx, dir, fixture.StoreOptions(nil))
		if err != nil {
			t.Fatalf("%s: open: %v", path, err)
		}
		e := cypher.NewEngineWithOpened(o)
		got, err := graphVolumes(ctx, e)
		if err == nil {
			err = checkVolumes(path, got, truth.Volumes)
		}
		if err != nil {
			t.Errorf("%s: %v", path, err)
		}
		for _, s := range SchemaStatements() {
			r, err := e.Run(ctx, s, nil)
			if err == nil {
				err = errors.Join(r.Err(), r.Close())
			}
			if err != nil {
				t.Errorf("%s: %s: %v", path, s, err)
			}
		}
		names, err := schemaNames(ctx, e)
		if err != nil || len(names) < len(SchemaStatements()) {
			t.Errorf("%s: SHOW reports %d names, %v", path, len(names), err)
		}
		// The UNIQUE constraint is enforced: a duplicate key is refused.
		if r, err := e.Run(ctx, "CREATE (:Contract {contractId: '100001', publicationDate: date('2024-01-01'), price: 1.0, year: 2024})", nil); err == nil {
			if err := errors.Join(r.Err(), r.Close()); err == nil {
				t.Errorf("%s: a duplicate Contract.contractId was accepted", path)
			}
		}
		if err := o.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if digests[0] != digests[1] {
		t.Errorf("the two paths loaded different emissions: %x, %x", digests[0], digests[1])
	}
}

// TestFailedIngestLeavesNoStore: a load that fails part-way publishes
// nothing (bulk: no snapshot is renamed into place) and the txn path's
// partial store is removed by the task; here the bulk publish is checked
// directly and the txn path through a cancelled context.
func TestFailedIngestLeavesNoStore(t *testing.T) {
	t.Parallel()
	truth := synthetic(t)
	broken := truth.Dataset
	broken.Rows = map[string]int64{registryJSONName: 1} // the last file contradicts its count
	dir := filepath.Join(t.TempDir(), "store")
	if _, err := ingestBulk(context.Background(), broken, dir, DefaultDecoders); !errors.Is(err, ErrSource) {
		t.Fatalf("bulk: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bulk: a failed ingestion left %s (%v)", dir, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ingestTxn(ctx, truth.Dataset, filepath.Join(t.TempDir(), "store"), 100, DefaultDecoders); err == nil {
		t.Fatal("txn: a cancelled ingestion succeeded")
	}
}
