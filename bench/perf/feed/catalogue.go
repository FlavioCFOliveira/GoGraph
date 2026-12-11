package feed

import (
	"fmt"
	"io/fs"
)

// Entry is one feed of the catalogue: the name of its exported constructor
// and a builder of a small sample instance used to verify that the feed
// rewinds. Sample reads its files from fsys, laid out as SampleFS documents.
//
// An Entry is plain data, safe for concurrent reads; Sample may be called
// concurrently.
type Entry struct {
	Name   string
	Sample func(fsys fs.FS) (Sample, error)
}

// Sample is the type-erased view of a feed used by verification: AppendNext
// appends the canonical encoding of worker's next item to dst.
//
// Concurrency: as the feed it wraps.
type Sample interface {
	Bind(width int) error
	Reset()
	AppendNext(dst []byte, worker int) ([]byte, error)
}

// SampleFS documents the files a catalogue sample reads: query files matching
// "queries/*.cypher", a corpus file "corpus.json", and line files matching
// "lines/*.txt".
const SampleFS = "queries/*.cypher, corpus.json, lines/*.txt"

type sample[T any] struct{ Feed[T] }

func (s sample[T]) AppendNext(dst []byte, worker int) ([]byte, error) {
	v, err := s.Next(worker)
	if err != nil {
		return dst, err
	}
	return fmt.Appendf(dst, "%#v", v), nil
}

func wrap[T any](f Feed[T], err error) (Sample, error) {
	if err != nil {
		return nil, err
	}
	return sample[T]{f}, nil
}

// Catalogue returns one entry per exported feed constructor. A test fails when
// an exported New* function of this package is missing from it, so no feed can
// escape the rewind verification.
func Catalogue() []Entry {
	return []Entry{
		{Name: "NewQueries", Sample: func(fsys fs.FS) (Sample, error) {
			files, err := LoadQueryFiles(fsys, "queries/*.cypher")
			if err != nil {
				return nil, err
			}
			corpus, err := LoadQueryCorpus(fsys, "corpus.json")
			if err != nil {
				return nil, err
			}
			return wrap[Query](NewQueries(append(files, corpus...)), nil)
		}},
		{Name: "NewParams", Sample: func(fs.FS) (Sample, error) {
			return wrap[[]int64](NewParams(7, []int64{10, 1000, 1 << 40}, 0))
		}},
		{Name: "NewEdges", Sample: func(fs.FS) (Sample, error) {
			return wrap[Edge](NewEdges(7, 12, 20000))
		}},
		{Name: "NewNodes", Sample: func(fs.FS) (Sample, error) {
			return wrap[Node](NewNodes(7, &NodeSpec{KeyPrefix: "p", Labels: []string{"Person", "City"}, Props: []string{"age", "score"}, PropMax: 100}))
		}},
		{Name: "NewLines", Sample: func(fsys fs.FS) (Sample, error) {
			return wrap[string](NewLines(fsys, "lines/*.txt"))
		}},
	}
}
