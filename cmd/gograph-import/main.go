// Command gograph-import builds a GoGraph store from CSV files, offline, at
// bulk-loader speed.
//
// It is the answer to a gap the round-3 comparative audit measured: loading
// 200 000 edges through the Cypher write path took 35 m 33 s, against 977 ms for
// Memgraph and 2.39 s for Neo4j, while the fast ingest path inside the module was
// reachable from nothing a user could call.
//
// # Why a command and not a Cypher clause
//
// The import needs exclusive ownership of the store directory: it creates the
// whole store, so it cannot run under a live server. It is also not a
// transaction (see the durability contract below), so dressing it as a Cypher
// statement inside a session would promise semantics it does not have. Neo4j
// draws the same line — neo4j-admin database import is a separate offline tool
// from LOAD CSV.
//
// # Usage
//
//	gograph-import -store DIR -nodes nodes.csv -edges edges.csv [flags]
//
// The store directory must not exist, or must exist and be empty. Importing into
// a directory that already holds data is refused, not merged. Its parent must
// exist.
//
// # CSV format
//
// The nodes file has a header row. One column is the node key; every other column
// becomes a property, except columns named in -node-labels, whose values become
// labels. A key may repeat: its rows merge into one node (labels add up, a later
// property value replaces an earlier one). The edges file likewise has a header
// row with a source column, a target column, an optional type column and an
// optional weight column; every other column becomes an edge property. Both
// endpoints of an edge must be keys of the nodes file.
//
//	nodes.csv:  id,name,age
//	            n1,Alice,30
//
//	edges.csv:  src,dst,type,since
//	            n1,n2,KNOWS,2020
//
// Property values are typed by inspection: an integer that fits 64 bits parses as
// an integer, a decimal with a point or an exponent as a float (the nearest
// float64), true/false as a boolean, anything else as a string: a longer integer,
// and words such as Nan and Infinity, keep their text. Spaces around a number or a
// boolean and leading zeros are not part of the value, so 007 is 7. An empty cell
// sets no property, quoted or not. Pass -string-props to disable inference and
// store every property as a string, which is the safe choice when a column holds
// identifiers that merely look numeric. A UTF-8 byte order mark at the start of a
// file is skipped, and a line break inside a quoted cell is read as LF.
//
// # Store format
//
// The command writes a paged store (store/bulk.Build) with string node keys
// (txn.NewStringCodec) and int64 weights (txn.NewInt64WeightCodec); open it
// with those codecs. The build chooses the node ids: 1, 2, 3, … in ascending
// key order, except that the nodes of a frequent first label (in the order of
// their label list) are stored together. Relationship ids follow the edges
// file's row order.
//
// # Resources
//
// The CSV files are streamed, never loaded whole. Edge endpoints are resolved
// to node ids by external sorts and merge-joins over scratch files, so the
// memory of the import is bounded independently of the graph's size: at most
// two 64 MiB sort buffers plus the bulk builder's own budget
// (bulk.DefaultBuildMemoryBytes). One CSV record is held in memory, with about
// four times its size: a record of more than 16 MiB (-max-record) or 262,144
// cells is refused, so a quote that is never closed ends the import early, with
// an error that names its line. The scratch files live in a private (0700)
// directory created beside the store directory and are removed when the
// command ends.
//
// # Durability contract
//
// The whole import is atomic and nothing else about it is. The store is
// committed by the durable rename of its WAL control file, the last step of
// the build; until then the directory holds data files without a control file,
// which every open refuses as an uncommitted creation. A failed import removes
// everything it wrote, and so does one interrupted by SIGINT (Ctrl-C) or
// SIGTERM, which cancels it, also within a long row; a crash or SIGKILL leaves a directory to delete
// before importing again. No reader can ever observe a partial import.
//
// What this is NOT: a transaction. There is no transaction id, no isolation level
// and no rollback once committed — undoing an import means deleting the
// directory. There is no resumption point, so a crash partway through means
// re-running the whole import. And it is concurrent with nothing: no reader,
// writer or checkpointer may touch the directory while it runs.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/claimdir"
	"github.com/FlavioCFOliveira/GoGraph/internal/csvguard"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "gograph-import: %v\n", err)
		os.Exit(1)
	}
}

// config is the resolved command line.
type config struct {
	store       string
	nodesPath   string
	edgesPath   string
	keyCol      string
	srcCol      string
	dstCol      string
	typeCol     string
	weightCol   string
	labelCols   []string
	stringProps bool
	maxRecord   int64 // bytes of one CSV record; 0 for no limit
}

// run is main's testable body: it writes progress to out and returns an error
// rather than exiting, so the whole command can be exercised in a test.
func run(args []string, out io.Writer) (err error) {
	cfg, err := parseFlags(args)
	if err != nil {
		return err
	}
	// SIGINT (Ctrl-C) and SIGTERM cancel the import: the sorts and the build
	// stop at their next ctx check, bulk.Build removes the half-built target
	// and the deferred cleanup below removes the scratch directory, instead
	// of the default signal action killing the process with both left behind.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Refuse a bad target before doing any work, as the build would only
	// after the CSV files were sorted.
	if err := requireEmptyTarget(cfg.store); err != nil {
		return err
	}
	if err := requireParent(cfg.store); err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(filepath.Dir(filepath.Clean(cfg.store)), ".gograph-import-*")
	if err != nil {
		return fmt.Errorf("scratch directory: %w", err)
	}
	p := newPipeline(&cfg, scratch)
	defer func() {
		err = errors.Join(err, p.close())
		if rerr := os.RemoveAll(scratch); rerr != nil {
			err = errors.Join(err, fmt.Errorf("remove scratch directory: %w", rerr))
		}
	}()

	start := time.Now()
	nodes, err := p.sortNodes(ctx)
	if err != nil {
		return err
	}
	edges, err := p.sortEdges(ctx)
	if err != nil {
		return err
	}
	weight, err := record.DetectWeightEncoding[int64](p.weightEnc, record.WeightCopyDefault)
	if err != nil {
		return err
	}
	in := &bulk.Input{Nodes: p.nodeSeq(ctx, nodes)}
	if edges != nil {
		in.Rels = p.relSeq(ctx, edges)
	}
	stats, err := bulk.Build(ctx, cfg.store, in, bulk.BuildOptions{Weight: weight, Codecs: pagefile.CodecNames{Key: codec.Name(txn.NewStringCodec()), Weight: codec.Name(p.weightEnc)}})
	if err != nil {
		return err
	}
	elapsed := time.Since(start)

	if _, werr := fmt.Fprintf(out, "imported %d nodes and %d edges in %v (%.2f M edges/s)\n",
		stats.Nodes, stats.Rels, elapsed.Round(time.Millisecond),
		float64(stats.Rels)/elapsed.Seconds()/1e6); werr != nil {
		return werr
	}
	_, werr := fmt.Fprintf(out, "published %s\n", cfg.store)
	return werr
}

// requireEmptyTarget refuses a store directory that exists and is not an
// empty directory, or a symbolic link to one, with an error wrapping
// bulk.ErrTargetNotEmpty.
func requireEmptyTarget(dir string) error {
	dir, err := claimdir.Follow(dir)
	if err != nil {
		return fmt.Errorf("%w: %w", bulk.ErrTargetNotEmpty, err)
	}
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("inspect target directory %q: %w", dir, err)
	case !fi.IsDir():
		return fmt.Errorf("%w: %q is not a directory", bulk.ErrTargetNotEmpty, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("inspect target directory %q: %w", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		return fmt.Errorf("%w: %q holds %d entries%s; import into a fresh directory",
			bulk.ErrTargetNotEmpty, dir, len(entries), claimdir.RootHint(names))
	}
	return nil
}

// requireParent refuses a store directory whose parent does not exist. The import does not create
// it: when the fsync that makes such a directory durable fails, or the process is killed in it, a
// rerun finds the directory and cannot know that a power failure takes it away, with the store in
// it (rmp #4095).
func requireParent(dir string) error {
	parent := filepath.Dir(filepath.Clean(dir))
	fi, err := os.Stat(parent)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("the parent %q of the store directory: %w; create it first", parent, err)
	case err != nil:
		return fmt.Errorf("inspect the parent of the store directory: %w", err)
	case !fi.IsDir():
		return fmt.Errorf("the parent %q of the store directory is not a directory", parent)
	}
	return nil
}

func parseFlags(args []string) (config, error) {
	var cfg config
	var labels string
	fs := flag.NewFlagSet("gograph-import", flag.ContinueOnError)
	fs.StringVar(&cfg.store, "store", "", "store directory to create (must be absent or empty; its parent must exist)")
	fs.StringVar(&cfg.nodesPath, "nodes", "", "CSV file of node records")
	fs.StringVar(&cfg.edgesPath, "edges", "", "CSV file of edge records (optional)")
	fs.StringVar(&cfg.keyCol, "key", "id", "nodes column holding the node key")
	fs.StringVar(&labels, "node-labels", "", "comma-separated nodes columns whose values are labels")
	fs.StringVar(&cfg.srcCol, "src", "src", "edges column holding the source key")
	fs.StringVar(&cfg.dstCol, "dst", "dst", "edges column holding the target key")
	fs.StringVar(&cfg.typeCol, "type", "type", "edges column holding the relationship type")
	fs.StringVar(&cfg.weightCol, "weight", "weight", "edges column holding an integer weight")
	fs.BoolVar(&cfg.stringProps, "string-props", false, "store every property as a string, with no type inference")
	fs.Int64Var(&cfg.maxRecord, "max-record", csvguard.DefaultRecordBytes, "largest CSV record accepted, in bytes; 0 for no limit")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if cfg.store == "" {
		return cfg, errors.New("-store is required")
	}
	if cfg.nodesPath == "" {
		return cfg, errors.New("-nodes is required")
	}
	if cfg.maxRecord < 0 {
		return cfg, fmt.Errorf("-max-record is %d; it must not be negative", cfg.maxRecord)
	}
	for _, l := range strings.Split(labels, ",") {
		if l = strings.TrimSpace(l); l != "" {
			cfg.labelCols = append(cfg.labelCols, l)
		}
	}
	return cfg, nil
}

// columnIndex returns the position of name in header, or -1.
func columnIndex(header []string, name string) int {
	for i, h := range header {
		if strings.EqualFold(strings.TrimSpace(h), name) {
			return i
		}
	}
	return -1
}

// columnList describes header for an error: up to ten names, each cut to 40 bytes, and
// how many there are when that is not all.
func columnList(header []string) string {
	const names, bytes = 10, 40
	var b strings.Builder
	for i, h := range header[:min(len(header), names)] {
		if i > 0 {
			b.WriteString(", ")
		}
		if len(h) > bytes {
			h = strings.ToValidUTF8(h[:bytes], "") + "…"
		}
		b.WriteString(strconv.Quote(h))
	}
	if len(header) > names {
		fmt.Fprintf(&b, ", … %d in all", len(header))
	}
	return b.String()
}

// isDecimal reports whether s is a decimal number with a point or an exponent.
// strconv.ParseFloat accepts more, all of it text here: an integer too large for
// an int64, whose digits a float would drop, the words Nan, Inf and Infinity, and
// hexadecimal floats (rmp #4000).
func isDecimal(s string) bool {
	return strings.ContainsAny(s, ".eE") && strings.Trim(s, "+-0123456789.eE") == ""
}

// propertyValue types a CSV cell.
//
// Inference is convenient and occasionally wrong: an identifier column of digits
// becomes an integer, which changes how it compares and which index serves it.
// -string-props turns inference off for exactly that case, rather than leaving the
// caller to discover the coercion after the import.
func propertyValue(cell string, asString bool) lpg.PropertyValue {
	if asString {
		return lpg.StringValue(cell)
	}
	trimmed := strings.TrimSpace(cell)
	if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return lpg.Int64Value(i)
	}
	if isDecimal(trimmed) {
		if f, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return lpg.Float64Value(f)
		}
	}
	switch strings.ToLower(trimmed) {
	case "true":
		return lpg.BoolValue(true)
	case "false":
		return lpg.BoolValue(false)
	}
	return lpg.StringValue(cell)
}
