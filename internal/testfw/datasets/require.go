package datasets

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

// Require returns the catalogue row named name after gating the test on it:
//
//   - layer: a soak row skips the test unless the soak layer is active, a
//     nightly row unless the nightly layer is (testlayers.RequireSoak and
//     RequireNightly);
//   - availability, per GOGRAPH_TEST_DATASETS: offline (the default) skips a
//     test whose dataset is not on disk with "dataset <name> not cached at
//     <path>; set GOGRAPH_TEST_DATASETS=fetch" (an environment
//     precondition); fetch downloads it; require fails the test.
//
// An unknown name, an invalid GOGRAPH_TEST_DATASETS or a failed download
// fails the test. Call it on the test goroutine.
func Require(t testing.TB, env *testfw.Env, name string) Dataset {
	t.Helper()
	d, ok := Lookup(name)
	if !ok {
		t.Fatalf("datasets: %q is not in the catalogue", name)
	}
	switch d.Layer {
	case testfw.Soak:
		testlayers.RequireSoak(t)
	case testfw.Nightly:
		testlayers.RequireNightly(t)
	}
	mode, err := currentMode()
	if err != nil {
		t.Fatal(err)
	}
	err = ensure(t.Context(), &d, mode)
	switch {
	case err == nil:
	case errors.Is(err, ErrNotCached) && mode == ModeOffline:
		t.Skip(err)
	case errors.Is(err, ErrNotCached):
		t.Fatalf("%v (%s=%s)", err, EnvMode, mode)
	default:
		t.Fatal(err)
	}
	env.AddNote("dataset=" + name)
	return d
}
