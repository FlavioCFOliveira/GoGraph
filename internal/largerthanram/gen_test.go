package largerthanram

import (
	"fmt"
	"slices"
	"strings"
)

// The dataset is a citation graph whose every fact is a pure function of the
// paper index, so the correctness oracle recomputes any answer without
// holding the dataset in the memory the suite measures.
//
//	(:Paper {id, title, year, abstract})            // and :Highlight when i%highlightEvery == 0
//	(:Paper)-[:CITES {weight 1}]->(:Paper)          // always to an older paper
const (
	labelPaper     = "Paper"
	labelHighlight = "Highlight"
	relCites       = "CITES"
	propID         = "id"
	propTitle      = "title"
	propYear       = "year"
	propAbstract   = "abstract"
	propV          = "v" // written by the concurrency phase

	// refs is the number of citations of paper i ≥ refs (min(refs, i) below).
	refs = 8
	// highlightEvery selects the :Highlight papers (label-scan subject).
	highlightEvery = 97
	firstYear      = 1970
	papersPerYear  = 1000
	// abstractSentences sizes the abstract (about 187 bytes each; 90
	// sentences, about 16.8 KiB: one whole chain page and a head run of a
	// packed chain, storage format §10.5).
	abstractSentences = 90
)

// paperKey is the node key of paper i.
func paperKey(i int) string { return fmt.Sprintf("p%06d", i) }

// year is the publication year of paper i.
func year(i int) int64 { return int64(firstYear + i/papersPerYear) }

// title is the title of paper i.
func title(i int) string {
	return fmt.Sprintf("%s %s of %s (#%d)", words[i%len(words)], words[(i/7)%len(words)], words[(i/31)%len(words)], i)
}

// abstract is the abstract of paper i: abstractSentences sentences of about
// 187 bytes each, about 16.8 KiB, so that the store reaches sixteen times the
// cache with few papers. Before packed chains (task 3524) a 1.5 KiB abstract
// took a whole 16 KiB page and gave the same size; a packed chain costs about
// its bytes, so the abstract itself now carries the size.
func abstract(i int) string {
	var b strings.Builder
	b.Grow(abstractSentences * 220)
	for k := range abstractSentences {
		x := i + 7919*k
		fmt.Fprintf(&b, "We study %s %s under %s. Our method improves on prior %s by %d%%. "+
			"Experiments on %d %s confirm the %s. The results generalise to %s %s. ",
			words[(x/3)%len(words)], words[x%len(words)], words[(x/5)%len(words)], words[(x/11)%len(words)],
			5+x%45, 10+x%990, words[(x/13)%len(words)], words[(x/17)%len(words)], words[(x/19)%len(words)],
			words[(x/23)%len(words)])
	}
	return b.String()
}

var words = []string{
	"scalable", "robust", "incremental", "indexing", "traversal", "recovery",
	"replacement", "compression", "replication", "skewed", "sparse", "streaming",
	"graphs", "networks", "workloads", "storage",
}

// highlighted reports whether paper i carries :Highlight.
func highlighted(i int) bool { return i%highlightEvery == 0 }

// splitmix64 is the SplitMix64 finaliser: a fixed bijective mix of x.
func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// citations appends to dst[:0] the papers paper i cites — min(refs, i)
// distinct earlier papers — in ascending order and returns it.
func citations(i int, dst []int) []int {
	dst = dst[:0]
	for k := 0; k < min(refs, i); k++ {
		j := int(splitmix64(uint64(i)<<8|uint64(k)) % uint64(i))
		for slices.Contains(dst, j) {
			j = (j + 1) % i
		}
		dst = append(dst, j)
	}
	slices.Sort(dst)
	return dst
}

// reach returns, for each paper reachable from src over CITES in 1..maxHops
// hops, its hop distance (BFS order of the generator's graph).
func reach(src, maxHops int) map[int]int {
	dist := map[int]int{src: 0}
	frontier := []int{src}
	var buf []int
	for h := 1; h <= maxHops && len(frontier) > 0; h++ {
		var next []int
		for _, u := range frontier {
			buf = citations(u, buf)
			for _, v := range buf {
				if _, ok := dist[v]; !ok {
					dist[v] = h
					next = append(next, v)
				}
			}
		}
		frontier = next
	}
	delete(dist, src)
	return dist
}
