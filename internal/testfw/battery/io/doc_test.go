// Package iobattery is the interchange-format battery of GoGraph's test
// framework (rmp #3656): the tests of graph/io that are not a writer → reader
// identity (internal/testfw/conform/ioconf holds those), modelled on the
// Apache Lucene test framework's use of hostile readers and byte-counting
// wrappers.
//
//   - DOT (TestDOTGolden, TestDOTGrammar): the 4-cycle golden file, and random
//     graphs whose output a DOT grammar checker written here parses back into
//     the same nodes and weighted edges.
//   - Hostile readers (TestReadersIOTest): every reader fed
//     testing/iotest.OneByteReader, HalfReader and DataErrReader reads the
//     same graph; TimeoutReader and ErrReader errors are propagated.
//   - Caps (TestInputCap, TestCancelledContext): input above a reader's byte
//     cap fails with the format's ErrInputTooLarge after at most cap+1 bytes
//     drawn from the source; a cancelled context fails with a context error.
//   - Fuzz targets (FuzzReadCSV, FuzzReadGraphML, FuzzReadJSONL): arbitrary
//     bytes never panic a reader, which reads at most its cap.
//   - Spool (TestBuildStoreSpool): a BuildStore whose relationship spool
//     cannot be created, or whose input fails after the spool exists, returns
//     an error and leaves no spool file and no store behind.
//
// It holds tests only.
package iobattery_test
