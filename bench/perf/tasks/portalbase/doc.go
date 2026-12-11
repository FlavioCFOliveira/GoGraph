// Package portalbase is the benchmark task family of the Portal BASE dataset:
// Portugal's public-procurement open data (contracts, announcements, contract
// modifications and the entity registry, 2012–2026), fetched on demand, parsed,
// normalised and ingested into a durable GoGraph store following the graph
// model of docs/benchmarks/portalbase-dataset.md, so that query tasks can run
// over a real graph of 12.5 M nodes and 49 M relationships.
//
// Responsibility: the dataset (pinned manifest, verified download, a seeded
// synthetic sample), the source readers (streaming JSON, a standard-library
// xlsx reader), the normalisation rules of the doc's § 3, the mapping of every
// one of the 151 source fields to a node, relationship or property (§ 4), the
// ingestion into store.DB through the public APIs, the schema of § 5.4, and the
// verification of the result against the doc's measured volumes or the
// synthetic generator's truth. It does not run tasks (bench/perf), provide
// generic fixtures (bench/perf/fixture) or report (bench/perf/report).
//
// # Task types
//
//   - PortalBaseFetch (byte): scale tiny generates the synthetic sample under
//     data.dir; scale small (year 2012) and large (every year) make
//     portalbase.cache hold the manifest files, downloading only a missing
//     file or one whose sha256 differs; portalbase.years selects other years
//     of the real snapshot. It creates the run state.
//   - PortalBaseParse (record): reads and normalises every record and maps it
//     to the model without writing a graph: the parse cost alone.
//   - PortalBaseIngest(path, batch) (element = node or relationship): parse
//     plus graph build into a new store under data.dir, either through
//     store/bulkimport (path bulk, the default and the faster measured path)
//     or through batched durable transactions (path txn). A failed ingestion
//     removes its store, so no partial graph is ever visible.
//   - PortalBaseOpen (element): opens the store and the Cypher engine; the
//     state then serves queries (Keys.StoreOf, Store.Engine).
//   - PortalBaseSchema (object): every UNIQUE and NOT NULL constraint and every
//     index of § 5.4 through Cypher DDL over the loaded graph.
//
// Every Verify is unmeasured: exact node and relationship counts per label and
// type (the doc's volumes at scale large, the generator's at scale tiny; at
// scale small the reopened store must hold what was ingested), and the schema
// objects read back with SHOW. Loads are deterministic: the same input gives
// the same counts and the same digest.
//
// # Subsets of years
//
// A subset (portalbase.years) reads the contracts, announcements and
// modifications of its years and the whole entity registry. A link whose
// target lies outside the subset follows the doc's unresolved-link rules, so
// nothing is invented and no raw value is lost: a contract's IDAnuncio that
// names an announcement of another year stays in Contract.announcementId with
// no ANNOUNCED_IN; a modification of a contract of another year keeps
// Modification.contractId with no MODIFIED_BY; a previous announcement of
// another year goes to Announcement.unresolvedPreviousIds. Each case is
// counted in the run's portalbase/fidelity annotation. Registry entities that
// occur in no subset record are still created, from the registry rows.
//
// # Memory
//
// The opened graph costs ~340 B of heap per element (node or relationship with
// its properties): the full snapshot (61.5 M elements, ingest.bench) needs
// more than a 32 GB host offers through the bulk path, whose build and
// snapshot capture hold the graph twice. parse.bench verifies the full
// mapping without a graph; ingest-year.bench ingests a subset of years.
//
// # Data never enters the repository
//
// The real files live in portalbase.cache (default
// /Volumes/DataAUX/datasets/portalbase/raw); the synthetic sample and every
// store live under data.dir. Test fixtures are generated, never copied from
// the real data.
//
// # Refreshing the manifest
//
// Resource URLs embed their publication time and change weekly, and the
// dados.gov.pt API publishes sha1 checksums only, so a refresh needs the files
// themselves: for each of the four datasets of the doc's § 1 read
// https://dados.gov.pt/api/1/datasets/<id>/ (resources[].url, checksum),
// download every resource and check its sha1, compute its sha256, size and row
// count, rewrite manifest.tsv, and re-measure the doc's volumes, which the
// large-scale Verify asserts.
//
// # Concurrency
//
// Every task type is Serial; task instances are per worker (perf.Task). The
// Store state is guarded by its mutex; once PortalBaseOpen has run, Store's
// Engine and Graph are safe for concurrent use by any number of query
// workers. Fetch, the loader, the sinks and the xlsx reader are used by one
// goroutine at a time.
//
// A load with portalbase.decoders = W > 0 (default 4) spawns W decode workers
// and, when it writes a graph, one writer goroutine. The workers take the
// source units (per year: contracts, announcements, modifications; then the
// registry) in reading order and decode each (xlsx side, then JSON records)
// into its own bounded channel (16 chunks of 256 records); the normaliser
// consumes the units strictly in that order, and the writer applies its
// writes in emission order (16 batches of 1024 writes in flight). The
// emissions, counts, digest and first error are therefore those of the
// sequential load (W = 0, no goroutine). Every goroutine ends before the
// load returns: on completion, on the first error and on cancellation.
package portalbase
