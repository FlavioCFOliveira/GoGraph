package paged_test

import (
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// lpgGraphs memoises the lpg.Graph over each paged graph, so every lpgOf call
// for one paged graph returns the same graph (one key sequence per graph).
var lpgGraphs sync.Map // *paged.Graph[N, W] -> *lpg.Graph[N, W]

// lpgOf returns the lpg.Graph over pg ([lpg.NewWithBackend]), the same one at
// every call. Closing it closes pg. A *paged.Graph always implements
// lpg.BackendData, so NewWithBackend cannot fail here; a failure is a
// programming error and panics.
func lpgOf[N comparable, W any](pg *paged.Graph[N, W]) *lpg.Graph[N, W] {
	if g, ok := lpgGraphs.Load(pg); ok {
		return g.(*lpg.Graph[N, W])
	}
	g, err := lpg.NewWithBackend[N, W](pg)
	if err != nil {
		panic(err)
	}
	actual, _ := lpgGraphs.LoadOrStore(pg, g)
	return actual.(*lpg.Graph[N, W])
}
