//go:build soak

package main

import (
	"bytes"
	"context"
	"testing"
)

// TestCyclicJoinExerciseAtExampleScales is TestCyclicJoinExercise at the scales
// the example itself runs, cyclicScaleSmall and cyclicScaleLarge. It is soak-layer
// because the two-Expand arm enumerates Θ(n·d²) intermediate rows, which costs
// about 31 s under -race at these scales.
//
//	go test -tags=soak -run TestCyclicJoinExerciseAtExampleScales ./examples/26_social_scale_bench/
func TestCyclicJoinExerciseAtExampleScales(t *testing.T) {
	var buf bytes.Buffer
	if err := cyclicJoinExercise(context.Background(), testConfig(), &buf); err != nil {
		t.Fatalf("cyclicJoinExercise: %v", err)
	}
	checkCyclicJoin(t, buf.String(), cyclicScaleSmall, cyclicScaleLarge)
}
