package tck_test

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
)

// TestKeptTreesAreCompared_4194: the engines of this package compare their kept operator trees with
// new builds, as TestMain asks. Without it the scenarios would run and compare nothing.
func TestKeptTreesAreCompared_4194(t *testing.T) {
	eng := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), tckEngineOptions())
	before := planseam.KeptTreeChecks.Load()
	res, err := eng.RunAny(context.Background(), "RETURN 1 AS x", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Next() || res.Err() != nil {
		t.Errorf("no row (%v)", res.Err())
	}
	if err := res.Close(); err != nil {
		t.Error(err)
	}
	if planseam.KeptTreeChecks.Load() == before {
		t.Error("the engine compared nothing")
	}
}
