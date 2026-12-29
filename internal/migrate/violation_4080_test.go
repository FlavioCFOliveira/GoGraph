package migrate_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// TestMigrateRefusesViolations_4080: v0.19.0 wrote the stores of testdata/legacy/violation-*. A
// program stored in each a node "bad" that violates the constraint "c" on (:L).p, with store/txn,
// which did not check it: in the log tail, or before a checkpoint. In "fixed" a later write
// corrected it. The migration refuses, says which constraint and what is wrong, and leaves the
// source as it is.
func TestMigrateRefusesViolations_4080(t *testing.T) {
	testfw.Begin(t)
	for name, say := range map[string][]string{
		"notnull-tail":   {`node "bad" has no (:L).p`},
		"notnull-before": {`node "bad" has no (:L).p`},
		"type-tail":      {`node "bad" holds a value in (:L).p that is not of type INTEGER`},
		"type-before":    {`node "bad" holds a value in (:L).p that is not of type INTEGER`},
		"unique-tail":    {`node "bad" holds a value in (:L).p that another node holds too`},
		"unique-before":  {`a node holds a value in (:L).p that another node holds too`},
		"unique-fixed":   {`node "bad" holds a value in (:L).p that another node holds too`, "the checkpoint is enough"},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			dir := filepath.Join(t.TempDir(), "store")
			copyTree(t, filepath.Join("testdata", "legacy", "violation-"+name), dir)
			source := treeDigest(t, dir)
			_, err := migrateDir(t.Context(), dir)
			assertRefused(t, dir, source, err, migrate.ErrConstraintViolated, index.ErrConstraintViolation)
			for _, s := range append(say, `constraint "c"`, "v0.19.0") {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("the error %q does not say %q", err, s)
				}
			}
		})
	}
}
