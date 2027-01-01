package ir

import (
	"testing"
)

// TestIsDDL_DoesNotAllocate pins the cost of [classifyDDL]: IsDDL runs on
// every RunAny / RunInTxAny dispatch, and uppercasing the whole query to compare
// a seventeen-byte prefix cost one heap allocation per query executed.
func TestIsDDL_DoesNotAllocate(t *testing.T) {
	// Not parallel: testing.AllocsPerRun requires a quiet process.
	queries := []string{
		"MATCH (n:Person) WHERE n.age > 30 RETURN n.name ORDER BY n.age LIMIT 10",
		"CREATE (n:Person {name: 'x'})",
		"CREATE INDEX idx FOR (n:Person) ON (n.name)",
		"SHOW INDEXES",
	}
	for _, q := range queries {
		t.Run(q[:min(len(q), 28)], func(t *testing.T) {
			var sink bool
			got := testing.AllocsPerRun(200, func() { sink = IsDDL(q) })
			_ = sink
			if got != 0 {
				t.Errorf("IsDDL(%q) allocated %.1f objects per call, want 0", q, got)
			}
		})
	}
}

// TestIsDDL_ClassificationUnchanged is the behavioural half: the statements that
// were DDL before the allocation fix are still DDL, and the ones that were not
// still are not.
func TestIsDDL_ClassificationUnchanged(t *testing.T) {
	t.Parallel()

	ddl := []string{
		"CREATE INDEX idx FOR (n:P) ON (n.k)",
		"create index idx FOR (n:P) ON (n.k)",
		"DROP INDEX idx",
		"CREATE CONSTRAINT c FOR (n:P) REQUIRE n.k IS UNIQUE",
		"DROP CONSTRAINT c",
		"SHOW INDEXES", "SHOW CONSTRAINTS", "show index", "SHOW CONSTRAINT",
		"  CREATE INDEX idx FOR (n:P) ON (n.k)",
		"// a comment\nCREATE INDEX idx FOR (n:P) ON (n.k)",
		"/* block */ SHOW INDEXES",
		"CREATE/**/INDEX i FOR (n:P) ON (n.k)", "create\n\t lookup // x\n index i",
	}
	for _, q := range ddl {
		if !IsDDL(q) {
			t.Errorf("IsDDL(%q) = false, want true", q)
		}
	}

	notDDL := []string{
		// Letters beyond ASCII that fold to one within it name no keyword.
		"CREATE ıNDEX i", "ſHOW INDEXES", "CREATE INDEXX i",
		"MATCH (n) RETURN n", "CREATE (n:P)", "MERGE (n:P)", "SET x = 1",
		"CREATEINDEX", "SHOWINDEX", "CREATE INDE", "", "   ",
		"DELETE n", "DETACH DELETE n", "CALL db.labels()",
	}
	for _, q := range notDDL {
		if IsDDL(q) {
			t.Errorf("IsDDL(%q) = true, want false", q)
		}
	}
}
