package crashpoint

import "github.com/FlavioCFOliveira/GoGraph/internal/crashinject"

func self() { crashinject.Breakpoint("fx.self") }
