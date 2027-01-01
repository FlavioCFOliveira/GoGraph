// Package index is the durable index and constraint battery of GoGraph's test
// framework: randomised, model-checked tests of the property indexes, token
// indexes, constraints, count store and statistics bundles of the paged store,
// modelled on the Apache Lucene test framework (random indexing interleaved
// with schema changes checked against a model, CheckIndex after every test,
// TestStressNRT-style concurrent writers).
//
// # Responsibility and boundaries
//
//   - Schema changes interleaved with writes (TestDDLDuel): a randgen workload
//     whose steps include CreateIndex on node and relationship properties and
//     UNIQUE constraints over data that may violate them, applied through
//     the model driver; after rollbacks, at intervals and after a crash and
//     recovery the store equals the model through every read surface
//     model.AssertEqual covers (equality seeks, token scans, the count store),
//     and range and prefix seeks of store/kernel IndexSeekCursor, plus
//     multi-label token lookups, equal the model; a refused UNIQUE constraint
//     leaves no definition and no constraint in force.
//   - Refused constraint creation (TestConstraintCreationRefused): UNIQUE,
//     NOT NULL and PROPERTY TYPE constraints created over violating data return
//     an *index.ConstraintError and leave nothing behind, so the violating
//     write that follows commits.
//   - Concurrent UNIQUE inserts (TestUniqueRace): eight transactions insert the
//     same value, 100 rounds; exactly one commits, every other fails with a
//     constraint violation or mvcc.ErrSerializationConflict.
//   - Constraint enforcement on the Cypher write paths (TestConstraintWritePaths):
//     NOT NULL and PROPERTY TYPE refuse CREATE, SET of a property, SET of a
//     label, REMOVE of a property and MERGE (ON CREATE and ON MATCH), leaving
//     the graph unchanged; the writes the constraints allow commit.
//   - Index build spilling (TestIndexBuildSpill): CreateIndex on a populated
//     store whose shared memory budget leaves a small sort chunk writes run
//     files (the external sort) and yields an index equal to the model.
//   - Statistics (TestStatisticsBundles): a refresh persists bundles that decode
//     with exact label counts; a corrupted bundle is refused with
//     stats.ErrBundleCorrupt and the store and a new engine stay usable.
//   - Purge of entries under open snapshots (TestPurgeKeepsWhatSnapshotsSee_4018):
//     a few entities change without pause, with returning values, deletes and
//     rollbacks, while snapshots open and close and another index comes and goes;
//     at every open snapshot the property and token indexes find what a scan of
//     the records finds.
//   - Reads beside builds (TestIndexLife_4035): writers with models of their own nodes
//     read them by value in and after their transactions, half of which roll back,
//     while the indexes on those values are created and dropped without pause.
//   - Several engines over one schema (TestEnginesShareOneSchema_4040): three engines
//     create and drop the same definitions beside writers; no write fails for an index
//     that is gone, a constraint in force holds, and reads by value equal a scan.
//   - Dropping an index (TestDropSchemaFreesPages): once purge has run, the
//     dropped tree's pages are free again, so rebuilding the same index does
//     not grow index.bin.
//
// Every store comes from internal/testfw/storetest, whose epilogue crashes,
// recovers and runs internal/storecheck at level 3 (index entries in
// both directions, constraints, the count store against a recount, the
// statistics bundles), the battery's CheckIndex.
//
// It holds test files only (and this documentation): no exported API.
//
// # Lucene mapping
//
//   - BaseIndexFileFormatTestCase / RandomIndexWriter with a model → the
//     randgen workload and the model driver.
//   - TestUtil.checkIndex on close → the storetest epilogue.
//   - TestStressNRT concurrent writers → the UNIQUE race.
//   - TestIndexWriterExceptions (a failed operation leaves the index intact) →
//     the refused constraint and write rows.
//
// Deviations, each for a GoGraph reason: Lucene has no constraints; the
// relationship constraints are absent from the Cypher rows because the Cypher
// DDL refuses them (cypher/ir/ddl_parser.go), and the paged write surface does
// not enforce NOT NULL or PROPERTY TYPE (graph/lpg/paged package
// documentation), so those rows go through Cypher, the enforcing surface.
//
// # Concurrency contract
//
// Tests run sequentially; TestUniqueRace drives one store from eight
// goroutines, each owning its transaction. The package holds no mutable
// package-level state.
package index
