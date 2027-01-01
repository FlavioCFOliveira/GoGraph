package testfw

import (
	"os"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// LayerKind is a test execution layer (docs/test-layers.md).
type LayerKind int

// The test layers, in increasing cost. Nightly implies Soak.
const (
	// Short is the default layer: every PR, no tags.
	Short LayerKind = iota
	// Soak is the minutes-long layer: a soak-family build tag or SOAK_FULL=1.
	Soak
	// Nightly is the hours-long layer: the nightly tag or GOGRAPH_NIGHTLY=1.
	Nightly
)

// Layer environment variables, owned by internal/testlayers and read here
// with exactly its semantics.
const (
	soakEnvVar    = "SOAK_FULL"
	nightlyEnvVar = "GOGRAPH_NIGHTLY"
)

// Layer reports the active layer with exactly the semantics of
// testlayers.RequireSoak and testlayers.RequireNightly: Nightly when built
// with the nightly tag or GOGRAPH_NIGHTLY=1; else Soak when built with a
// soak-family tag or SOAK_FULL=1; else Short. Only the literal value "1"
// enables a layer. The environment is read on every call.
func Layer() LayerKind {
	switch {
	case testlayers.IsNightly || os.Getenv(nightlyEnvVar) == "1":
		return Nightly
	case testlayers.IsSoak || os.Getenv(soakEnvVar) == "1":
		return Soak
	default:
		return Short
	}
}

// defaultMultiplier is the multiplier of a layer when GOGRAPH_TEST_MULTIPLIER
// is unset.
func defaultMultiplier(l LayerKind) int {
	switch l {
	case Nightly:
		return 4
	case Soak:
		return 2
	default:
		return 1
	}
}

// RequireMonster skips the calling test unless GOGRAPH_TEST_MONSTER=1. Monster
// tests need resources (memory, disk, hours) beyond any regular layer.
func RequireMonster(t testing.TB, reason string) {
	t.Helper()
	if !mustConfig(t).Monster {
		t.Skipf("monster test (%s): set %s=1 to run", reason, envMonster)
	}
}

// AwaitsFix skips the calling test with "awaits fix <ref>" unless
// GOGRAPH_TEST_AWAITSFIX=1. ref names the tracking task of the known defect.
func AwaitsFix(t testing.TB, ref string) {
	t.Helper()
	if !mustConfig(t).AwaitsFix {
		t.Skipf("awaits fix %s", ref)
	}
}

// buildTags lists the known build tags compiled into this binary, in a fixed
// order, as recorded by the tag_*.go constant files.
func buildTags() []string {
	known := [...]struct {
		name string
		on   bool
	}{
		{"soak", tagSoak},
		{"nightly", tagNightly},
		{"gograph_invariants", tagInvariants},
		{"gograph_testpoint", tagTestpoint},
		{"gograph_crashinject", tagCrashinject},
	}
	var tags []string
	for _, k := range known {
		if k.on {
			tags = append(tags, k.name)
		}
	}
	return tags
}
