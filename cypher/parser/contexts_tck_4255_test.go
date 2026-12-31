package parser_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// docString is a text argument of a step in a feature file.
var docString = regexp.MustCompile(`(?s)"""\n(.*?)\n\s*"""`)

// TestReusedContextsOverTheTCK_4255 compares the outcome of every statement of the TCK, of
// the documentation and of generated ones, parsed with contexts that earlier parses had,
// with that of new contexts.
func TestReusedContextsOverTheTCK_4255(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	scenarios, err := tck.LoadScenarios()
	if err != nil {
		t.Fatal(err)
	}
	texts := documentStatements(t)
	for _, s := range scenarios {
		texts = append(texts, s.Query)
	}
	// The scenarios have the statement under test only. The files hold the others too, each
	// between two lines of three quotes.
	err = filepath.WalkDir("../tck/features", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".feature" {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the repository
		for _, m := range docString.FindAllStringSubmatch(string(b), -1) {
			texts = append(texts, m[1])
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for range testfw.AtLeast(r, 200) {
		q, _ := cyphergen.Gen(r, cyphergen.Schema{}, cyphergen.Full)
		texts = append(texts, q)
	}
	if len(texts) < 6000 {
		t.Fatalf("only %d statements", len(texts))
	}
	parser.CheckReusedContexts(t, r, texts)
}
