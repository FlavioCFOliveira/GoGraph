// Package golden holds the external results GoGraph's algorithm batteries are
// compared with: values computed offline by networkx 3.2.1, scipy 1.13.1 and
// numpy 2.0.2 on graphs of internal/testfw/oracle.
//
// # Responsibility and boundaries
//
// The package owns the golden schema ([File]), the corpus manifest
// (testdata/corpus/MANIFEST.json), the generation of each manifest entry
// ([Entry.Generate]) and the loader ([Load], [LoadFamily]). It runs no algorithm
// of GoGraph and no Python: the goldens are files, and a test only reads them.
// They are embedded, so any package's tests can load them.
//
// # Files
//
//   - testdata/corpus/MANIFEST.json lists every entry: family, name, domain,
//     seed, size and parameters;
//   - testdata/corpus/<family>.json holds the graphs of the family's entries,
//     written by the emitcorpus command from the manifest;
//   - testdata/<family>/<name>.json is one golden, written by
//     gen/nx_goldens.py from the corpus. It holds the graph, the parameters and
//     the values.
//
// # Regeneration
//
// After changing the manifest or an oracle generator, from the module root, with
// a virtual environment <dir> holding the exact library versions (python -I
// does not see libraries of the per-user site directory):
//
//	go run ./internal/testfw/golden/emitcorpus
//	<dir>/bin/python -I internal/testfw/golden/gen/nx_goldens.py \
//	    --corpus internal/testfw/golden/testdata/corpus \
//	    --out internal/testfw/golden/testdata
//
// TestGoldenCorpusDrift fails when a generator no longer reproduces a stored
// graph from its seed, and TestGoldens when a golden is missing, was written by
// another version of the script, or is malformed.
//
// # Alignment
//
// networkx and GoGraph differ in conventions; the script aligns them. Every
// value is indexed by GoGraph id, over [0, n), and compares directly, except
// that betweenness "undirected" must be doubled ([UndirectedFactor]). [Keys]
// lists the values of each family.
//
// # Concurrency contract
//
// Every function is safe for concurrent use. A [File] belongs to its caller and
// is safe for concurrent reads.
package golden
