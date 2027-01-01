module github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff

go 1.26

toolchain go1.27.2

require (
	github.com/FlavioCFOliveira/GoGraph v0.0.0
	github.com/neo4j/neo4j-go-driver/v5 v5.28.6
	github.com/qdm12/reprint v0.0.0-20200326205758-722754a53494
	github.com/sirupsen/logrus v1.10.2
)

require (
	github.com/RoaringBitmap/roaring/v2 v2.26.0 // indirect
	github.com/antlr4-go/antlr/v4 v4.13.1 // indirect
	github.com/bits-and-blooms/bitset v1.25.0 // indirect
	github.com/edsrzf/mmap-go v1.2.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/mschoch/smat v0.2.0 // indirect
	go.uber.org/goleak v1.3.0 // indirect
	golang.org/x/exp v0.0.0-20240506185415-9bf2ced13842 // indirect
	golang.org/x/sys v0.47.0 // indirect
	pgregory.net/rapid v1.3.0 // indirect
)

// The harness always measures the GoGraph tree it sits in.
replace github.com/FlavioCFOliveira/GoGraph => ../..
