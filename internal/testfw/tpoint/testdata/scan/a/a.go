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
	through("fx.far")
}

func through(name string) { forward(name) }

func farUnresolvable() {
	local := "fx.farvar"
	through(local)
}

func cycle(name string, n int) {
	crashpoint.Breakpoint(name)
	if n > 0 {
		cycleBack(n-1, name)
	}
}

func cycleBack(n int, name string) { cycle(name, n) }

func cycleCaller() { cycleBack(3, "fx.cycle") }

func unresolvable() {
	local := "fx.var"
	crashpoint.Breakpoint(local)
}

func orphan(name string) {
	crashpoint.Breakpoint(name)
	orphanBack(name)
}

func orphanBack(name string) { orphan(name) }
