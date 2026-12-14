// Package main implements `24_social_network_cli`, an example one-shot CLI
// that demonstrates how to build, persist and query a labelled property
// graph for a social-network domain using GoGraph.
//
// The example exercises five pillars of the module in a single deliverable:
//
//  1. Graph initialisation with a labelled property graph (LPG) backend.
//  2. Crash-safe ACID persistence on a paged store: data files of 16 KiB
//     pages, a bounded page cache, a write-ahead log and a fuzzy
//     checkpointer (store.OpenPagedCtx / store.OpenCtx[string, float64]).
//  3. CRUD via Cypher through a WAL-backed engine
//     (cypher.NewEngineWithOpened and Engine.RunInTx).
//  4. A small CLI surface that accepts ad-hoc Cypher queries from
//     positional arguments or stdin and streams results as JSON Lines.
//  5. Count-store-gated query optimisation: the `plandiff` subcommand
//     exercises the single-edge anchor swap (#2090) and the disjoint-
//     component reorder (#2091), surfacing the EXPLAIN plan-diff and the
//     exact work contrast the cost model compares.
//
// # Schema
//
// Node labels and their natural keys:
//
//   - User    — `username` (string, unique natural key)
//   - Post    — `id`       (string, unique natural key)
//   - Comment — `id`       (string, unique natural key)
//
// Node properties (all timestamps are ISO-8601 UTC strings, fixed values
// in the seed fixture so the regression baseline is byte-deterministic):
//
//   - User.username     string
//   - User.display_name string
//   - User.created_at   string
//   - Post.id           string
//   - Post.text         string
//   - Post.created_at   string
//   - Comment.id        string
//   - Comment.text      string
//   - Comment.created_at string
//
// Relationship types:
//
//   - (:User)-[:FOLLOWS]->(:User)             a user follows another user
//   - (:User)-[:AUTHORED]->(:Post|:Comment)   authorship of a post or comment
//   - (:Comment)-[:ON]->(:Post)               a comment is attached to a post
//   - (:Comment)-[:REPLY_OF]->(:Comment)      a comment is a reply to another
//   - (:User)-[:LIKED]->(:Post|:Comment)      polymorphic like edge
//
// # Subcommands
//
// All subcommands require the data directory flag `-d <dir>`. The
// directory holds a paged store: its data files and its write-ahead log. The CLI exits with code 0 on success, 1 on runtime failure
// (I/O, Cypher, validation), or 2 on usage errors (unknown subcommand,
// missing or malformed flags).
//
//	init -d <dir>
//	    Open or create the data directory. If the directory does not
//	    exist it is created (mkdir -p). An empty paged store is
//	    created so that subsequent reopens via store.OpenCtx succeed
//	    even before any writes. Idempotent: running init twice
//	    on the same directory is a no-op.
//	    On success prints one JSON object:
//	        {"data_dir":"<absolute path>","status":"ok"}
//
//	seed -d <dir> [-users N] [-friends K] [-seed S] [-evidence]
//	    Populate the graph with a deterministic fixture: 5 users
//	    (alice, bob, carol, dave, erin), 8 :FOLLOWS edges, 3 :Post
//	    nodes with their :AUTHORED edges, 5 :Comment nodes attached
//	    via :ON (some chained via :REPLY_OF) and 7 :LIKED edges
//	    spanning both posts and comments. The writes go through the
//	    direct txn.Store / txn.Tx API, mirroring the canonical
//	    pattern in examples/04_persistence so the seed remains
//	    independent of the Cypher write planner. Idempotent: running
//	    seed twice is a no-op when at least one :User node is
//	    already present. The reply is:
//	        {"seeded":<bool>,"status":"ok"}
//
//	    Scale knobs (all opt-in; the default reproduces the fixture
//	    byte-for-byte so the regression goldens stay valid):
//	        -users N    append N extra seeded :User nodes on top of the
//	                    fixture (0, the default, = fixture only).
//	        -friends K  :FOLLOWS out-degree per synthetic user (default 8).
//	        -seed S     RNG seed that fixes the synthetic data shape
//	                    (default 1). The same seed yields byte-identical
//	                    deterministic facts on any machine.
//	    The synthetic users carry the same username / display_name /
//	    created_at shape as the fixture and share keys with neither the
//	    fixture (alice..erin) nor the Cypher CREATE counter, so they are
//	    counted by stats and walked by FOLLOWS traversals just like the
//	    hand-written fixture. The whole seed — fixture plus synthetic
//	    population — commits in one durable transaction.
//
//	    With -evidence the JSON reply is followed by "# "-prefixed
//	    telemetry: synthetic-population throughput (nodes/s, edges/s),
//	    elapsed wall-clock, and live Go heap. Telemetry varies per run
//	    and per machine and is never part of the deterministic output.
//
//	query -d <dir> [cypher]
//	    Run a Cypher query (read or write) against the data directory.
//	    The query is read from the positional argument; if absent, the
//	    entire stdin stream is consumed and used as the query. Each
//	    Cypher Record is emitted as a single JSON object on its own
//	    line (JSON Lines, RFC 7464 framing). No envelope, no summary.
//	    Examples:
//	        social query -d data 'MATCH (u:User) RETURN u.username AS username'
//	        echo 'MATCH (p:Post) RETURN p.id AS id' | social query -d data
//
//	checkpoint -d <dir>
//	    Force a checkpoint of the paged store: the fuzzy checkpointer
//	    writes every dirty page back to the data files and logs a
//	    checkpoint record whose redo position bounds the WAL a reopen
//	    must redo. On success prints one JSON object with that redo
//	    position and the number of pages the checkpoint wrote back:
//	        {"checkpoint_lsn":N,"pages_flushed":N,"status":"ok"}
//
//	stats -d <dir> [-evidence]
//	    Count nodes by label and edges by relationship type. The
//	    output is a single JSON object with alphabetically ordered
//	    integer keys:
//	        {"authored":N,"comments":N,"follows":N,"likes":N,
//	         "on":N,"posts":N,"replies":N,"users":N}
//	    (`replies` counts :REPLY_OF edges.)
//
//	    With -evidence the JSON object is followed by "# "-prefixed
//	    telemetry: the graph order and size read from the store,
//	    the live Go heap, and the per-query wall-clock latency of
//	    each of the eight count queries. The counts stay the
//	    deterministic facts; only the telemetry varies per run.
//
//	plandiff -d <dir> [-scale N]
//	    Exercise GoGraph's two count-store-gated query-reordering
//	    peepholes and print the before/after evidence. On first run it
//	    seeds, in one durable transaction, a deterministic synthetic
//	    content layer on top of the fixture (2000 extra :User, 1500 extra
//	    :Post, 100 extra :Comment each :ON a distinct post; -scale N
//	    multiplies these). The layer gives the graph a long-tail
//	    engagement skew (|Post| ≫ |Comment|, |User| ≫ |Comment|) the
//	    peepholes exploit; re-running skips re-seeding (the dp_post_0
//	    sentinel node is present). It then runs two read scenarios on a
//	    reordering-ENABLED engine and a -DISABLED engine over the same
//	    recovered graph:
//	        anchor-swap        MATCH (p:Post)<-[:ON]-(c:Comment) …
//	            The single-edge anchor swap (#2090) re-roots the pattern
//	            from a full :Post scan onto the far smaller :Comment side,
//	            flipping the reverse DirIn expand to a forward DirOut one.
//	        disjoint-reorder   MATCH (u:User), (c:Comment) RETURN count(*)
//	            The disjoint-component ordering (#2091) drives the smaller
//	            :Comment side of the Cartesian, so the inner plan is
//	            re-initialised |Comment| times instead of |User|.
//	    For each scenario it prints the EXPLAIN plan-diff (the chosen
//	    operator order / expand direction differs ENABLED vs DISABLED), an
//	    exact "work" contrast read from the count-store (scanned start rows
//	    for the anchor swap; inner re-initialisations for the disjoint
//	    reorder — the db-hits-style figure the cost model compares), and
//	    the median wall-clock ENABLED vs DISABLED. All of it is emitted as
//	    "# "-prefixed telemetry and bare report lines; the wall-clock is
//	    volatile, the plan-diff and work contrast are deterministic.
//
// # Output Format (JSON Lines)
//
// Every Cypher Record returned by `query` is encoded as one JSON object
// per line, terminated by `\n`. Map keys are emitted in alphabetical
// order so that the byte stream is reproducible.
//
// Value type mapping from the Cypher runtime value model (expr.Value)
// to JSON, performed by output.go's jsonValue / jsonExprValue helpers:
//
//   - expr.IntegerValue       -> JSON integer
//   - expr.FloatValue         -> JSON float
//   - expr.StringValue        -> JSON string
//   - expr.BoolValue          -> JSON boolean
//   - expr.ListValue          -> JSON array
//   - expr.MapValue           -> JSON object (alphabetically keyed)
//   - expr.NodeValue          -> JSON object with the leading-underscore
//     fields {_id, _labels, _properties}
//     (neo4j-go-driver compatible)
//   - expr.RelationshipValue  -> JSON object with the fields
//     {_id, _type, _start, _end, _properties}
//   - expr.Null               -> JSON null
//   - graph.NodeID            -> JSON integer
//   - native Go scalars       -> passthrough
//   - []byte                  -> JSON string (avoids base64)
//   - other values            -> Stringer or %v fallback
//
// A write-only Cypher statement (CREATE / SET / DELETE without RETURN)
// produces one synthetic empty row that the engine uses to drive its
// pipeline; query filters those rows out so the stream stays a
// faithful "rows" view.
//
// # Persistence Contract
//
// The data directory holds a paged store (storage format v1): the data
// files under <dir>/pages, and the write-ahead log (<dir>/wal, its control
// file and its segments under <dir>/wal.d). On open, store.OpenCtx's format
// gate selects the paged engine, which recovers only the WAL tail after the
// last checkpoint (redo, then the undo of any transaction that never
// committed) and reads the graph's pages on demand through its page cache;
// nothing is loaded into memory up front. Every write performed through
// Engine.RunInTx or a txn.Tx is a storage transaction made durable by a WAL
// fsync before its commit returns, so a process crash mid-write leaves the
// data directory recoverable.
//
// The CLI is one-shot: every invocation opens the data directory,
// performs its operation, and closes the store (final checkpoint, then the
// WAL). There is no
// background process and no long-running file lock between invocations.
//
// # Example Invocation
//
// A typical end-to-end session, in a fresh temporary data directory:
//
//	DATA_DIR=$(mktemp -d)
//	go run ./examples/24_social_network_cli init     -d "$DATA_DIR"
//	go run ./examples/24_social_network_cli seed     -d "$DATA_DIR"
//	go run ./examples/24_social_network_cli stats    -d "$DATA_DIR"
//	go run ./examples/24_social_network_cli query    -d "$DATA_DIR" \
//	    'MATCH (u:User)-[:FOLLOWS]->(v:User) RETURN u.username AS from, v.username AS to'
//	go run ./examples/24_social_network_cli checkpoint -d "$DATA_DIR"
//
// An observable-scale session that seeds a synthetic population and
// reports the evidence (build throughput, live heap, per-query latency):
//
//	DATA_DIR=$(mktemp -d)
//	go run ./examples/24_social_network_cli init  -d "$DATA_DIR"
//	go run ./examples/24_social_network_cli seed  -d "$DATA_DIR" \
//	    -users 100000 -friends 20 -seed 7 -evidence
//	go run ./examples/24_social_network_cli stats -d "$DATA_DIR" -evidence
//
// # Evidence
//
// The CLI follows the persistence-and-Cypher evidence taxonomy from
// docs/examples-standard.md. The seed subcommand reports synthetic-build
// throughput (nodes/s, edges/s) and live heap; the stats subcommand
// reports graph order and size, live heap, and per-query latency for each
// count. Deterministic facts (the JSON replies, the counts) are printed as
// bare lines and pinned by the regression tests; volatile telemetry is
// printed only as "# "-prefixed lines so a test ignores it. The synthetic
// population is produced by a seeded math/rand generator, so a given -seed
// fixes the deterministic facts exactly across machines.
//
// # History
//
// The three engine constraints originally documented here — CREATE
// with RETURN, multi-edge CREATE, and cross-process snapshot drift (on the
// retired in-memory engine) —
// were fixed in Sprint 56 of the gograph roadmap (tasks #498, #499,
// #500). The corresponding regression tests live in
// cypher/write_with_return_test.go, cypher/multi_edge_create_test.go,
// graph/mapper_stable_test.go and the cross-process round-trip in
// cross_process_test.go in this package.
package main
