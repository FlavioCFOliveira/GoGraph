# Importing and Exporting Graphs

This document describes the data exchange formats GoGraph speaks
and the compatibility matrix with common external tooling.

## Type restriction

All graph/io readers and writers (CSV, DOT, GraphML, JSON Lines) and
the store/bulk Loader are concretely typed as
`adjlist.AdjList[string, int64]`. Genericising over `[N comparable, W any]`
is on the roadmap but is deferred: the parsers must
serialise/deserialise N to bytes, which needs a typed `NodeCodec[N]`
interface plus an implementation per N. Threading that interface
across four file-format packages, the bulk loader, the recovery
path, every test and every example is a sizable refactor.

Callers with non-string node IDs or non-int64 weights should keep an
in-memory mapping layer (e.g. `fmt.Sprintf` the user value into the
string slot the reader expects) until the generic surface lands.


## Supported formats

| Format     | Reader | Writer | Package                  | Notes                                 |
|------------|--------|--------|--------------------------|---------------------------------------|
| CSV        | ✓      | ✓      | `graph/io/csv`           | `src,dst[,weight]` rows; `#` comments |
| GraphML    | ✓      | ✓      | `graph/io/graphml`       | XML; directed edges; weights          |
| DOT        |        | ✓      | `graph/io/dot`           | Graphviz text; for visualisation      |
| JSON Lines | ✓      | ✓      | `graph/io/jsonl`         | `{type: node\|edge, …}` per line      |

For bulk ingestion that bypasses the WAL, use
[`store/bulk`](../store/bulk/bulk.go); for the on-disk Tier 2 CSR
binary format, see [`csrfile`](csrfile-v1.md) and [`tier2.md`](tier2.md).

## CSV

Default options match the most common conventions:

- comma delimiter,
- `#` comment lines skipped,
- no header (override with `Options.HasHeader = true`).

```go gate:given=file,out
adj, n, err := csv.ReadInto(file, csv.DefaultOptions())
// ... check err, use adj ...
n, err = csv.Write(out, adj, csv.DefaultOptions())
```

A third optional column is parsed as an `int64` edge weight.

The byte cap (`Options.MaxBytes`) draws at most cap+1 bytes from the source; once exceeded, every later read fails with `ErrInputTooLarge` without reading.

A node key containing a carriage return followed by a line feed (CR LF) is refused: `Write`, `WriteCtx`, `WriteStore` and `WriteStoreCtx` fail with `csv.ErrCRLFInKey`. The reader parses with `encoding/csv`, which removes the CR of every CR LF, inside a quoted field too, and CSV has no escape that could carry it (rmp #3761). A lone CR or LF in a key round-trips. In a file written by another tool, a CR LF inside a quoted field is read as LF.

The readers skip a UTF-8 byte order mark at the start of the input. A first key that itself starts with U+FEFF is therefore written quoted, and round-trips (rmp #4000).

## GraphML

The reader accepts the conventional shape:

```xml
<graphml xmlns="http://graphml.graphdrawing.org/xmlns">
  <key id="w" for="edge" attr.name="weight" attr.type="long"/>
  <graph id="G" edgedefault="directed">
    <node id="alice"/>
    <node id="bob"/>
    <edge source="alice" target="bob"><data key="w">7</data></edge>
  </graph>
</graphml>
```

Each `<edge>` is read as one directed relationship from `source` to
`target`; the `<graph>` `edgedefault` attribute, `"undirected"` included, is
not consulted. The writers always emit `edgedefault="directed"`. Other
attributes on `<node>` / `<edge>` / `<graph>` are accepted and ignored.

GraphML declares `attr.type` per `<key>`, not per value. When a property
name carries the *same* kind on every node, the writer emits a single
`<key id="p_<name>">` (the legacy, byte-stable form). When the same name
appears with *different* kinds across nodes (e.g. `v=42` on one node,
`v="hello"` on another), the writer emits one `<key>` per kind — each with
its own id `p_<name>_<attr.type>` and the shared `attr.name` — and every
`<data>` references the id matching that value's kind, so each value
round-trips with its own type rather than failing the import or silently
degrading (#1791). The reader resolves each `<data>` purely by its key id,
so this is transparent and back-compatible with single-key files. When
such an id is already the id of another property (`a` of two kinds beside a
property `a_long`), a `_` is appended until it is free (rmp #4000).

The key named `weight` holds the edge weights when it is declared
`for="edge"`, `for="all"` or without `for`. In the last two cases a node's
`<data>` of that key is a property of the node.

## DOT (Graphviz)

DOT is write-only in v1. The exporter emits a `digraph G` with one
`<id> -> <id> [label="<w>"]` edge per stored edge, with the weight
label omitted when zero. Identifiers containing non-alphanumeric
characters are double-quoted with proper escaping. A key that is not valid
UTF-8 is refused with `dot.ErrInvalidUTF8` (rmp #4000).

```go gate:given=adj
err := dot.Write(os.Stdout, adj)
```

## JSON Lines (NDJSON)

One JSON object per line:

```
{"type":"node","id":"alice"}
{"type":"node","id":"bob"}
{"type":"edge","src":"alice","dst":"bob","weight":7}
```

The reader/writer accept the `Record` shape and the writer
suppresses HTML escaping so the output matches conventional JSON
tooling.

JSON text is UTF-8. A node key or string property value (a list element included) that is not valid UTF-8 is refused: every JSON Lines writer fails with `jsonl.ErrInvalidUTF8` instead of writing U+FFFD (rmp #3763), as the GraphML writer refuses it with `graphml.ErrInvalidXMLChar`. Labels and property keys are always valid UTF-8, because the store refuses any other name. Arbitrary bytes belong in a `PropBytes` value, written as base64.

Readers refuse an input line that is not valid UTF-8 with an error wrapping `jsonl.ErrInvalidUTF8` that names the row (rmp #3766), and stop there as for any malformed line. A lone surrogate written as a JSON escape (`\ud800`) names no character and is refused with the same error, in the text of a list value too; `encoding/json` alone reads it as U+FFFD (rmp #4000). The JSON text of lists and labels inside GraphML follows the same rule, with an error wrapping `graphml.ErrInvalidXMLChar`.

## What a format does not carry

The formats exchange node keys, edges with an `int64` weight and, in the
property-aware GraphML and JSON Lines functions, node labels and node
properties. The rest is left out without an error:

- **Exports** leave out relationship types and relationship properties; `Write`
  and `WriteStore`, CSV and DOT leave out labels and node properties too.
- **CSV import** reads the first three columns of a row and ignores the others.
- **CSV line ends** are LF or CR LF. A file with a CR outside quotes that no LF follows is refused with
  `csv.ErrBareCR`; `gograph-import` refuses it too.
- **GraphML import** ignores the `<data>` of an edge other than its weight, a
  `<data>` whose key has no `<key>` before the `<graph>`, the `<default>` of a
  key, and every `<graph>` after the first. An unknown `attr.type` is read as a
  string.
- **JSON Lines import** ignores fields it does not know.

None of these formats is a backup: they leave out what is listed here. For a copy of a store use
[`Opened.BackupDir`](persistence.md#11-backup-and-restore).

## Merging with the nodes of a store

`ImportStore` adds a file to a store that may hold nodes already. **A node of the file whose key the store has is the same
node:** its labels are added, a property replaces the one of its name, and every relationship of the file is added, also
when an equal one exists. Importing one file twice therefore gives its relationships twice.

**A file with nodes that Cypher created goes into an empty store.** Cypher gives such a node a key of its own, `__cx_` and
a number, which starts at one in every graph: the same key in two graphs names two nodes that have nothing in common. An
import that meets such a key in a store that has it fails with `ErrGeneratedKey` of its package. So does one whose file
declares such a node twice, as two exports joined into one file do; `ReadInto`, `ReadWithProps`, `BuildStore` and the
nodes file of `gograph-import` refuse that too (rmp #4070). A key of that form that a program chose itself is treated in the same way.

* The import is one transaction. The refusal can come late in a large file; everything is then rolled back, and no other
  reader has seen any of it. A process that ends during an import leaves nothing behind either: begin again.
* **CSV has no records of nodes**, so two CSV exports joined into one file cannot be told from one. Do not join files with
  generated keys.
* After an import into an empty store, Cypher gives new nodes keys that the store does not have.
* To add such data to a store that is in use, give its nodes keys of your own: create them with `lpg.Graph.AddNode` or in
  a file with other keys.

## Bounds

**An import with default options reads what an export wrote.** A writer applies the bounds of the readers, and refuses
what they would refuse with the same typed error, which names the node and the property (rmp #4062). An export that
returns an error is not complete: do not keep its output.

| Bound | Value | Writer and reader fail with |
|---|---|---|
| JSON Lines: one line, that is one value, one key with its labels, or the two keys of an edge | 128 MiB (`jsonl.MaxLineBytes`) | `jsonl.ErrLineTooLong` |
| GraphML: one value, one label list, or the keys in one tag, as XML text | 128 MiB (`graphml.MaxElementBytes`) | `graphml.ErrElementTooLarge` |
| GraphML: memory of the `<key>` declarations, one for each property name and kind | 128 MiB, some 400,000 names of 20 bytes | `graphml.ErrTooManyKeys` |
| GraphML: `<data>` of one element | 65,536, or the number of declared keys and one more when that is higher | `graphml.ErrTooManyData` (reader only: no export has more) |
| CSV: one row | 16 MiB (`csv.Options.MaxRecordBytes`, on both sides) | `csv.ErrRecordTooLarge` |
| CSV: cells of one row | 65,536 | `csv.ErrTooManyFields` (reader only: an export has 3) |
| List value: levels, and text | 64; 64 MiB | `ErrPropertyNestingTooDeep`, `ErrPropertyValueTooLarge`; the JSON Lines reader `ErrListTooDeep` |

The store holds values and keys up to 4 GiB, so an export can refuse one. The text can be longer than the value: JSON
takes 6 bytes for a control character, XML 5 for a quote, base64 4 for 3 bytes. A reader holds one line or element and
its decoded values, a small multiple of the bound. A quote that is never closed ends a CSV row at its bound, and the
error names its line.

**Size of the whole input.** What builds the graph in memory has a ceiling, because the input's size bounds the memory:
128 MiB for `graphml.ReadInto`, `csv.ReadInto` and `csv.BuildStore`, 1 GiB for `jsonl.ReadInto` (`DefaultMaxBytes` of
each package). A larger export needs a higher one: the `Capped` functions and `csv.Options.MaxBytes` take it. The others
have none by default: `ReadWithProps`, which builds its graph on disk under `$TMPDIR`, and `ImportStore`. For input from
an untrusted source, give them one, or it can fill the disk. `BuildStore` of GraphML and JSON Lines takes `maxBytes`
and holds the nodes in memory until it writes the store.

**Size of an import.** `ImportStore` runs in one transaction, so `MaxTxUndoBytes` (2 GiB by default) bounds it: a larger
file fails with `undo.ErrTxUndoLimit`, and nothing is imported. Raise the option, or use `BuildStore`. It writes the
labels and the properties of a node together when they follow one another in the file, as in every export.

`gograph-import` reads rows of up to 16 MiB (`-max-record` sets another limit) and 262,144 columns.

A number in text is read as the nearest `float64`. The three spellings of a
non-finite float stand for one NaN and two infinities, so the payload bits of a
NaN are not kept. A `PropTime` value is an instant: the store returns it in UTC,
so its original zone reaches no export.

## Node labels

The property-aware encoders (`WriteWithProps` / `ReadWithProps`) carry node
labels so a labelled graph round-trips faithfully (#1793):

- **JSON Lines** adds a `labels` array to each `node` record, e.g.
  `{"type":"node","id":"alice","labels":["Person"]}`. The field is omitted
  when the node has no labels, so label-less output is byte-identical and
  older files (which never wrote the field) still import.
- **GraphML** emits a reserved `<key id="labels" for="node"
  attr.name="labels" attr.type="string"/>` (only when at least one node is
  labelled) and one `<data key="labels">` per labelled node holding the
  labels as a JSON array, so any label text — including commas — round-trips.
  The reserved id never collides with a property key (those are `p_`-prefixed).

The reader restores labels via `SetNodeLabel`. **CSV** (an edge list) and
**DOT** (a write-only visualisation format) cannot carry node labels; a graph
exported through them preserves topology but not labels. Edge labels are not
carried by any format yet.

## Non-finite float properties

Float (`PropFloat64`) property values may be `NaN`, `+Inf`, or `-Inf`.
The two encoders handle them as follows:

- **GraphML** emits the XML-Schema `xs:double` lexical forms `NaN`,
  `INF`, and `-INF` inside the `attr.type="double"` `<data>` element, so
  conformant external parsers (NetworkX, the Java GraphML stack) accept
  them. The reader parses all three back via `strconv.ParseFloat`.
- **JSON Lines** carries every float as a JSON *string* (never a bare
  JSON number), so it is not bound by JSON's prohibition on non-finite
  numerics. Non-finite values are written with Go's `strconv` form —
  `"NaN"`, `"+Inf"`, `"-Inf"` — and round-trip losslessly within GoGraph.
  External consumers reading the value as a numeric float must treat
  these three tokens specially.

Both encoders round-trip every non-finite value exactly within GoGraph.

## Temporal property values

A temporal property (`PropTemporal`: Date, LocalTime, Time, LocalDateTime,
DateTime, Duration) is exported as `<kind>:<canonical text>`, for example
`date:2024-02-29` or `datetime:2024-07-01T09:00+01:00[Europe/Lisbon]`: JSON Lines
writes it with kind `temporal`, GraphML with `attr.type="temporal"`. Both readers
parse it back to the same value (rmp #3186).

A JSON Lines export written before rmp #3186 carried a temporal as kind `string`
with a first byte that tagged its kind (`0x01` … `0x06`). The reader keeps that
meaning: a `string` value with such a first byte whose text parses as the tagged
kind is imported as the temporal. The writer therefore exports a genuine string
with such a first byte as kind `rawstring`, which is always imported as a string.

A Date, LocalDateTime or DateTime property must lie within the openCypher year range −999999999 to +999999999 (the TCK's `Temporal10.feature`); a DateTime is judged on its wall clock at its offset. Every property write (`SetNodeProperty`, `SetEdgeProperty`, `CreateNode`, `CreateRel` and the other setters, and Cypher writes) refuses a value outside it, inside a list too, with an error wrapping `lpg.ErrInvalidTemporal`, and writes nothing (rmp #3767). `store/bulk.Build` applies the same rule: its error also wraps `bulk.ErrInvalidInput`, and nothing is created. Time, LocalTime and Duration carry no year and are unaffected.

A value stored before this check still decodes and reads back exactly, and its `MarshalText` form is exact. Migrating such a store (`internal/migrate`) copies the value unchanged. The GraphML and JSON Lines writers refuse to export it, and both readers refuse it, with an error wrapping `lpg.ErrInvalidTemporal` (rmp #3762). A legacy tagged temporal string outside the range is not converted by `UpgradeLegacyTagged` and stays a string.

## Point property values

A point property (`PropPoint`) is exported as `<srid>;<x>;<y>` or
`<srid>;<x>;<y>;<z>`, each coordinate in Go's shortest round-tripping float form,
for example `4326;12.994341;55.611784`: JSON Lines writes it with kind `point`,
GraphML with `attr.type="point"`. Both readers parse it back to the same value
(rmp #2048).

## List property value limits

Both encoders serialise a list (`PropList`) property as a JSON array of
`[kind, value]` pairs, embedding each nested level as a re-escaped JSON
string, so its text at least doubles with each level. A writer refuses a list
nested deeper than **64 levels** (`ErrPropertyNestingTooDeep`) or with more than
**64 MiB** of text (`ErrPropertyValueTooLarge`).

## Tooling compatibility matrix

| Tool                | CSV | GraphML | DOT | JSON Lines |
|---------------------|-----|---------|-----|------------|
| Gephi               | ✓   | ✓       | ✓   |            |
| Cytoscape           | ✓   | ✓       | ✓   |            |
| NetworkX            | ✓   | ✓       | ✓   |            |
| Graphviz            |     |         | ✓   |            |
| jq / line-oriented  |     |         |     | ✓          |

## Round-trip tests

The per-package tests cover round trips for every read/write pair:

- `graph/io/csv/csv_test.go::TestWrite_Roundtrip` — read, write,
  re-read.
- `graph/io/graphml/writer_test.go::TestWrite_Roundtrip` — Write
  + ReadInto preserve directed edges and weights.
- `graph/io/jsonl/jsonl_test.go::TestWrite_Roundtrip` — same
  pattern over the NDJSON encoder.

DOT is write-only, so its round trip is asserted by feeding the
output through `dot` externally; the unit tests cover the wire
contract (header, edge operator, weight labelling, quoting).
