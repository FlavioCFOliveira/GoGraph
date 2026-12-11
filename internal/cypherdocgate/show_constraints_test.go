package cypherdocgate

// This file holds the column-parity half of the docs/cypher.md gate for the
// constraint introspection surfaces (rmp #3366, GitHub #33). SHOW CONSTRAINTS
// gained its sixth column, propertyType, and db.constraints() its fifth, while
// the reference kept documenting the old shapes. The tests below read the
// documented columns out of the reference and compare them with the engine's
// own definitions, so the two cannot drift apart again.

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
)

// showConstraintsTableIntro is the sentence that introduces the SHOW
// CONSTRAINTS column table in docs/cypher.md.
const showConstraintsTableIntro = "`SHOW CONSTRAINTS` yields, in order:"

// dbConstraintsHeading is the heading of the db.constraints() section.
const dbConstraintsHeading = "### db.constraints()"

// tableColumnName matches a Markdown table row whose first cell is a
// backticked identifier and captures that identifier.
var tableColumnName = regexp.MustCompile("^\\|\\s*`([A-Za-z_][A-Za-z0-9_]*)`\\s*\\|")

// yieldItem matches one backticked `name TYPE` item of a Yields sentence.
var yieldItem = regexp.MustCompile("`([A-Za-z_][A-Za-z0-9_]*) ([A-Z]+)`")

// readCypherDoc returns the content of docs/cypher.md.
func readCypherDoc(t *testing.T) string {
	t.Helper()
	docPath := filepath.Join(repoRoot(t), "docs", "cypher.md")
	raw, err := os.ReadFile(docPath) //nolint:gosec // fixed in-repo doc path derived from go.mod location
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	return string(raw)
}

// documentedShowConstraintColumns returns the column names of the table that
// follows showConstraintsTableIntro, in document order. The header and
// separator rows carry no backticked first cell and are skipped; the table ends
// at the first line that is not a table row.
func documentedShowConstraintColumns(doc string) ([]string, bool) {
	_, after, ok := strings.Cut(doc, showConstraintsTableIntro)
	if !ok {
		return nil, false
	}
	var cols []string
	inTable := false
	for line := range strings.SplitSeq(after, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			if inTable {
				break
			}
			continue
		}
		inTable = true
		if m := tableColumnName.FindStringSubmatch(line); m != nil {
			cols = append(cols, m[1])
		}
	}
	return cols, true
}

// documentedDBConstraintsYields returns the `name TYPE` items of the Yields
// sentence in the db.constraints() section, in document order. The sentence
// runs from "Yields:" to the first period outside a code span.
func documentedDBConstraintsYields(doc string) ([]string, bool) {
	_, section, ok := strings.Cut(doc, dbConstraintsHeading)
	if !ok {
		return nil, false
	}
	if next := strings.Index(section, "\n### "); next >= 0 {
		section = section[:next]
	}
	_, sentence, ok := strings.Cut(section, "Yields:")
	if !ok {
		return nil, false
	}
	inCode := false
	for i := range len(sentence) {
		if sentence[i] == '`' {
			inCode = !inCode
		} else if sentence[i] == '.' && !inCode {
			sentence = sentence[:i]
			break
		}
	}
	var items []string
	for _, m := range yieldItem.FindAllStringSubmatch(sentence, -1) {
		items = append(items, m[1]+" "+m[2])
	}
	return items, true
}

// TestCypherDocShowConstraintsColumnsMatchEngine asserts that the SHOW
// CONSTRAINTS column table in docs/cypher.md lists exactly
// ir.ShowConstraintColumns, in order. It failed while the reference documented
// five columns and omitted propertyType.
func TestCypherDocShowConstraintsColumnsMatchEngine(t *testing.T) {
	t.Parallel()

	got, ok := documentedShowConstraintColumns(readCypherDoc(t))
	if !ok {
		t.Fatalf("docs/cypher.md: SHOW CONSTRAINTS column table intro %q not found", showConstraintsTableIntro)
	}
	if !slices.Equal(got, ir.ShowConstraintColumns) {
		t.Errorf("docs/cypher.md SHOW CONSTRAINTS columns = %q, want ir.ShowConstraintColumns = %q", got, ir.ShowConstraintColumns)
	}
}

// TestCypherDocDBConstraintsYieldsMatchSignature asserts that the Yields list
// of db.constraints() in docs/cypher.md equals the registered procedure's
// output signature — names and kinds, in order. It failed while the reference
// documented four columns and omitted propertyType.
func TestCypherDocDBConstraintsYieldsMatchSignature(t *testing.T) {
	t.Parallel()

	reg := procs.NewRegistry()
	procs.RegisterBuiltins(reg, nil, procs.BuiltinSources{})
	entry, err := reg.Lookup([]string{"db"}, "constraints")
	if err != nil {
		t.Fatalf("lookup db.constraints: %v", err)
	}
	want := make([]string, 0, len(entry.Sig.Outputs))
	for _, out := range entry.Sig.Outputs {
		want = append(want, out.Name+" "+strings.ToUpper(out.Kind.String()))
	}

	got, ok := documentedDBConstraintsYields(readCypherDoc(t))
	if !ok {
		t.Fatalf("docs/cypher.md: %q section or its Yields sentence not found", dbConstraintsHeading)
	}
	if !slices.Equal(got, want) {
		t.Errorf("docs/cypher.md db.constraints() Yields = %q, want the procedure signature %q", got, want)
	}
}
