//go:build !darwin && !linux

package sample

// loadAvg is unknown on this platform.
func loadAvg() []float64 { return nil }
