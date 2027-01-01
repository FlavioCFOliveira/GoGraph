//go:build nightly

package cypherpaths

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestNeo4jDifferential runs the differential campaign against a reference Neo4j
// server from the seed of this process. Without a server the test is skipped: an
// environment precondition.
func TestNeo4jDifferential(t *testing.T) {
	env := testfw.Begin(t)
	cmd := exec.CommandContext(t.Context(), "../../../../scripts/testfw-neo4jdiff.sh")
	cmd.Env = append(cmd.Environ(), "GOGRAPH_TEST_SEED="+fmt.Sprintf("%X", env.Config().Master))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.HasPrefix(string(out), "SKIP:") {
		t.Skip(strings.TrimSpace(string(out)))
	}
	t.Logf("%s", out)
}
