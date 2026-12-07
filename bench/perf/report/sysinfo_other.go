//go:build !darwin && !linux

package report

func statMount(*Mount) {}

func coreClasses() CoreClasses { return CoreClasses{} }

// LoadAvg returns nil: the load average is unknown on this platform.
func LoadAvg() []float64 { return nil }
