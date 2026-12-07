//go:build !darwin && !linux

package report

func statMount(*Mount) {}

func coreClasses() CoreClasses { return CoreClasses{} }

func loadAvg() []float64 { return nil }
