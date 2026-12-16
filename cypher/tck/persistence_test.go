package tck_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// drainRows drains a *cypher.Result and returns the number of rows consumed.
// It calls t.Fatal on any iteration error and always closes the result.
func drainRows(t *testing.T, res *cypher.Result) int {
	t.Helper()
	n := 0
	for res.Next() {
		n++
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result error: %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("result close: %v", err)
	}
	return n
}

// runCreate executes a single write query via RunInTx and drains the result.
func runCreate(t *testing.T, eng *cypher.Engine, query string) {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), query, nil)
	if err != nil {
		t.Fatalf("RunInTx(%q): %v", query, err)
	}
	drainRows(t, res)
}

// runMatch executes a read query via Run and returns the row count.
func runMatch(t *testing.T, eng *cypher.Engine, query string) int {
	t.Helper()
	res, err := eng.Run(context.Background(), query, nil)
	if err != nil {
		t.Fatalf("Run(%q): %v", query, err)
	}
	return drainRows(t, res)
}

// openPagedEngine opens (or reopens) the paged store at dir/db and returns it
// with an engine over its graph. The store is closed by the returned function,
// which the caller calls exactly once; a test that does not call it has it run
// at cleanup.
func openPagedEngine(t *testing.T, dir string) (*cypher.Engine, func()) {
	t.Helper()
	o, err := store.OpenPaged(filepath.Join(dir, "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec()},
		&paged.Options{NoSync: true, PageCacheBytes: tckPagedCacheBytes})
	if err != nil {
		t.Fatalf("store.OpenPaged: %v", err)
	}
	closed := false
	closeFn := func() {
		if closed {
			return
		}
		closed = true
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Fatalf("store close: %v", err)
		}
	}
	t.Cleanup(closeFn)
	return cypher.NewEngine(o.Graph()), closeFn
}

// reopen closes the store behind closeFn and reopens the directory, so every
// read the test makes afterwards comes from what the store recovered.
func reopen(t *testing.T, dir string, closeFn func()) *cypher.Engine {
	t.Helper()
	closeFn()
	eng, _ := openPagedEngine(t, dir)
	return eng
}

// TestTCKPersistence_LabelSurvivesRestart verifies that 50 Person nodes written
// by the Cypher engine, with their name properties, survive a close and
// reopen of the paged store.
func TestTCKPersistence_LabelSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng, closeFn := openPagedEngine(t, dir)
	for i := range 50 {
		runCreate(t, eng, fmt.Sprintf(`CREATE (n:Person {name: "Alice%d"})`, i))
	}
	recEng := reopen(t, dir, closeFn)
	if got := runMatch(t, recEng, `MATCH (n:Person) RETURN n`); got != 50 {
		t.Errorf("MATCH (n:Person): got %d rows, want 50", got)
	}
	if got := runMatch(t, recEng, `MATCH (n:Person {name: "Alice0"}) RETURN n`); got != 1 {
		t.Errorf("MATCH (n:Person {name: 'Alice0'}): got %d rows, want 1 — property round-trip broken", got)
	}
}

// TestTCKPersistence_MultiLabelSurvivesRestart creates 10 nodes each for three
// labels (Person, City, Company) and verifies that each label survives a
// close and reopen independently.
func TestTCKPersistence_MultiLabelSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng, closeFn := openPagedEngine(t, dir)
	labels := []string{"Person", "City", "Company"}
	for _, label := range labels {
		for i := range 10 {
			runCreate(t, eng, fmt.Sprintf(`CREATE (n:%s {name: "%s%d"})`, label, label, i))
		}
	}
	recEng := reopen(t, dir, closeFn)
	for _, label := range labels {
		if got := runMatch(t, recEng, fmt.Sprintf(`MATCH (n:%s) RETURN n`, label)); got != 10 {
			t.Errorf("MATCH (n:%s): got %d rows, want 10", label, got)
		}
	}
}

// TestTCKPersistence_EmptyGraphSurvivesRestart verifies that an empty store
// reopens cleanly, returning zero nodes on MATCH (n) RETURN n.
func TestTCKPersistence_EmptyGraphSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, closeFn := openPagedEngine(t, dir)
	recEng := reopen(t, dir, closeFn)
	if got := runMatch(t, recEng, `MATCH (n) RETURN n`); got != 0 {
		t.Errorf("MATCH (n) on empty reopened store: got %d rows, want 0", got)
	}
}

// TestTCKPersistence_RelationshipSurvivesRestart verifies that labelled nodes
// and a typed relationship survive a close and reopen.
func TestTCKPersistence_RelationshipSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng, closeFn := openPagedEngine(t, dir)
	for _, lbl := range []string{"City", "Company"} {
		for i := range 5 {
			runCreate(t, eng, fmt.Sprintf(`CREATE (n:%s {name: "%s%d"})`, lbl, lbl, i))
		}
	}
	runCreate(t, eng, `CREATE (a:Person {name: "Alice"})-[:KNOWS]->(b:Person {name: "Charlie"})`)
	recEng := reopen(t, dir, closeFn)
	for _, tc := range []struct {
		label string
		want  int
	}{
		{"City", 5},
		{"Company", 5},
		{"Person", 2},
	} {
		if got := runMatch(t, recEng, fmt.Sprintf(`MATCH (n:%s) RETURN n`, tc.label)); got != tc.want {
			t.Errorf("MATCH (n:%s) after reopen: got %d, want %d", tc.label, got, tc.want)
		}
	}
	if got := runMatch(t, recEng, `MATCH (a:Person {name: "Alice"})-[:KNOWS]->(b) RETURN b`); got != 1 {
		t.Errorf("MATCH relationship after reopen: got %d, want 1", got)
	}
}

// TestTCKPersistence_TemporalValuesSurviveRestart verifies that Date and
// DateTime property values survive a close and reopen and compare equal to
// the literals they were written from.
func TestTCKPersistence_TemporalValuesSurviveRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng, closeFn := openPagedEngine(t, dir)
	runCreate(t, eng, `CREATE (:Event {when: date('2020-05-15')})`)
	runCreate(t, eng, `CREATE (:Event {at: datetime('2020-05-15T12:30:45+01:00')})`)
	recEng := reopen(t, dir, closeFn)
	if got := runMatch(t, recEng, `MATCH (n:Event) RETURN n`); got != 2 {
		t.Errorf("MATCH (n:Event) after reopen: got %d rows, want 2", got)
	}
	if got := runMatch(t, recEng, `MATCH (n:Event) WHERE n.when = date('2020-05-15') RETURN n`); got != 1 {
		t.Errorf("MATCH date property after reopen: got %d, want 1 — date round-trip broken", got)
	}
	if got := runMatch(t, recEng, `MATCH (n:Event) WHERE n.at = datetime('2020-05-15T12:30:45+01:00') RETURN n`); got != 1 {
		t.Errorf("MATCH datetime property after reopen: got %d, want 1 — datetime round-trip broken", got)
	}
}
