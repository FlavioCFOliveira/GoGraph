// Package a is a parse-only fixture for TestScanTestPoints_Fixture; it is
// never compiled.
package a

import "github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"

const pointConst = "fx.const"

func literal() { crashpoint.Breakpoint("fx.lit") }

func constant() { crashpoint.Breakpoint(pointConst) }

func forward(name string) {
	if name != "" {
		crashpoint.Breakpoint(name)
	}
}

func callers() {
	forward("fx.fwd")
	forward("")
}

func unresolvable() {
	local := "fx.var"
	crashpoint.Breakpoint(local)
}
