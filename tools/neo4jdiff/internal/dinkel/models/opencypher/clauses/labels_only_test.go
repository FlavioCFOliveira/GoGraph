package clauses

import (
	"math/rand"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/models/opencypher/config"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/models/opencypher/schema"
	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/dinkel/seed"
)

// TestOpenCypher9LabelsOnly pins the GoGraph change to decideOnLabelMatchType
// (see ../../../NOTICE.md): with the option on, the new label syntax is never
// selected; with it off, it is selected for some seeds, so the test can fail.
// Not parallel: Dinkel's configuration is a package variable.
func TestOpenCypher9LabelsOnly(t *testing.T) {
	newSyntax := func(only bool) int {
		config.SetConfig(config.Config{OpenCypher9LabelsOnly: only})
		sd := seed.GetRandomByteStringWithSource(*rand.New(rand.NewSource(1))) //nolint:gosec // reproducible draw
		n := 0
		for range 200 {
			s := &schema.Schema{}
			s.Reset()
			decideOnLabelMatchType(sd, s)
			if *s.UseNewLabelMatchType {
				n++
			}
		}
		return n
	}
	if n := newSyntax(true); n != 0 {
		t.Fatalf("OpenCypher9LabelsOnly selected the new label syntax %d times", n)
	}
	if n := newSyntax(false); n == 0 {
		t.Fatal("control: without the option the new syntax was never selected, so the guard cannot fail")
	}
}
