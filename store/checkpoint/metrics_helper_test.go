package checkpoint

// metrics_helper_test.go — Local test-only helpers for capturing
// metric emissions during checkpoint tests.
//
// Mirrors the pattern in internal/metrics/wireup_test.go but kept
// package-private here to avoid an import-cycle and an unrelated
// dependency on internal/metrics test code.
