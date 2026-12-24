package parser_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// cypherFence is a block of Cypher in a document.
var cypherFence = regexp.MustCompile("(?s)```cypher\n(.*?)```")

// documentStatements returns the Cypher blocks of the documentation, split at semicolons.
func documentStatements(t *testing.T) (texts []string) {
	t.Helper()
	files, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // G304: a document of the repository
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range cypherFence.FindAllStringSubmatch(string(b), -1) {
			for _, text := range strings.Split(block[1], ";") {
				if strings.TrimSpace(text) != "" {
					texts = append(texts, text)
				}
			}
		}
	}
	return texts
}

// TestStatementsStayFarFromTheReadAheadLimit pins that the statements of the TCK, of the
// documentation and generated ones keep their trees and errors with the prediction of the
// first stage, and that none reads more than a twentieth of the limit deep ahead. The soak
// layer takes all of the TCK.
func TestStatementsStayFarFromTheReadAheadLimit(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	scenarios, err := tck.LoadScenarios()
	if err != nil {
		t.Fatal(err)
	}
	sets := map[string][]string{"documentation": documentStatements(t)}
	if len(sets["documentation"]) < 50 {
		t.Fatalf("only %d statements in the documentation", len(sets["documentation"]))
	}
	n := testfw.AtLeast(r, 400)
	if testfw.Layer() != testfw.Short {
		n = len(scenarios)
	}
	for _, i := range r.Perm(len(scenarios))[:min(n, len(scenarios))] {
		sets["TCK"] = append(sets["TCK"], scenarios[i].Query)
	}
	for range testfw.AtLeast(r, 200) {
		q, _ := cyphergen.Gen(r, cyphergen.Schema{}, cyphergen.Full)
		sets["generated"] = append(sets["generated"], q)
	}
	for name, texts := range sets {
		most := parser.CheckFirstStage(t, texts)
		t.Logf("%s: %d statements, at most %d tokens read deep ahead", name, len(texts), most)
		if most > parser.MaxDeepAhead/20 {
			t.Errorf("%s: %d tokens read deep ahead, more than a twentieth of the limit of %d", name, most, parser.MaxDeepAhead)
		}
	}
}
