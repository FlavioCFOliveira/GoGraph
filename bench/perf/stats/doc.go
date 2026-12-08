// Package stats holds the measurement primitives of the benchmark framework:
// exact latency sample sets (and a fixed-size latency histogram), dispersion
// summaries over repeated values, runtime allocation and GC samples, and the
// peak resident set of a child process.
//
// Responsibility: turn raw observations into numbers with stated error bounds.
// It owns no clock, no worker, and no report; the engine in bench/perf decides
// what is timed and when, and later report views decide how numbers are shown.
// Cross-process aggregation and comparison statistics are out of its scope.
//
// The primitives replace the Lucene benchmark module's millisecond wall clock
// and its sums-and-means statistics (Lucene 10.6.0,
// lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask/stats/TaskStats.java
// and Points.java; study §12 #1–#4): nanosecond latency distributions,
// dispersion statistics, and allocation volume instead of two point samples of
// used memory.
package stats
