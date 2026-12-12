# Example 21 — Typed recovery

## What it demonstrates

Durable recovery of a typed `(int64, float64)` graph through the generic
`store.OpenPaged[N, W]` path. It builds a seeded, scale-parametrised weighted
network with numeric node IDs and real-valued edge weights on a paged store
(data files of 16 KiB pages, a bounded page cache and a write-ahead log),
closes it (the final checkpoint writes every dirty page back), then reopens it
from disk with the matching codec pair — the reopen recovers the WAL tail after
the checkpoint without loading the graph into memory — confirming that edges
(with **bit-exact** float64 weights), labels, and four kinds of typed property
all survive the round-trip. Because it is a persistence example, it also
reports the evidence that matters for the subject: on-disk bytes, recovery
wall-clock and work, and live heap before versus after the reopen.

## Domain / scenario

A weighted **routing network**: numeric `int64` station IDs (counting up from a
fixed base so the int64 codec sees realistic, large keys) and real-valued
`float64` edge distances in kilometres. A fraction of the nodes are promoted to
`:HUB` (interchanges); the rest are `:STATION`. Roads are directed out-edges —
each node connects to a random fan-out of distinct other nodes — and carry a
road-class label (`:HIGHWAY` / `:REGIONAL` / `:LOCAL`).

```
(:STATION|:HUB {name, zone, elevation_m})
(:STATION|:HUB)-[:HIGHWAY|:REGIONAL|:LOCAL {distance_km, lanes, toll}]->(:STATION|:HUB)
```

Every node carries three typed properties — `name` (string), `zone` (int64),
`elevation_m` (float64) — and every edge three more — `distance_km` (float64,
**equal to the edge weight**), `lanes` (int64), `toll` (bool). The float64
weights are drawn to exercise the IEEE-754 round-trip: most are
transcendental-scaled (full 52-bit mantissa), with a guaranteed exact integer
and a guaranteed denormal-adjacent (`1e-300`) value sprinkled in, so the
bit-exact check has something non-trivial to verify. The nodes and
their labels are committed in one transaction, their properties in a second,
and each node's out-edges — with their road classes and typed properties — in
one transaction per node, through the typed `txn.Store` of the paged store
(`Opened.Store`). The store fixes its weight encoding at creation from the
weight codec, and a reopen with another codec is refused.

## How to run

```sh
go run ./examples/21_typed_recovery                            # small deterministic default
go run ./examples/21_typed_recovery -nodes 500000 -fanout-max 12 -seed 7  # observable-scale run
```

## Scale and flags

| Flag | Meaning | Default | Large value |
|---|---|---|---|
| `-nodes` | number of nodes (`:STATION` + `:HUB`) | `256` | `500000` |
| `-fanout-min` | minimum out-degree per node | `3` | `3` |
| `-fanout-max` | maximum out-degree per node | `6` | `12` |
| `-hub-frac` | fraction of nodes promoted to `:HUB`, in `[0,1]` | `0.1` | `0.1` |
| `-seed` | RNG seed (fixes the data shape exactly) | `1` | `7` |

The default is tiny so `go test` stays far under the 60 s short-test budget;
the large run is where the on-disk footprint and the commit cost become
observable.

## Expected output

```
config.nodes=256
config.fanout=[3,6]
config.seed=1
recovered.nodes=256
recovered.edges=1139
recovered.labels_in_use=2
recovered.node_properties=768
recovered.rel_properties=3417
recovered.checkpoint_found=true
weights.verified=1139
weights.bit_exact=true
sample.node_name=Northmoor
sample.node_zone=8
sample.edge_distance_bits=0x40629773ae3dcb2a
sample.edge_toll=false
# build.elapsed=95.951ms
# close.elapsed=3.02ms
# disk.data_bytes=24.25 MiB
# disk.wal_bytes=3.24 MiB
# recovery.elapsed=5.748ms
# recovery.wal_records=41
# recovery.redo_applied=39
# mem.heap_before_recovery=21.76 MiB
# mem.heap_after_recovery=20.43 MiB
# mem.heap_growth=0 B
```

The bare lines are deterministic **facts** pinned by the regression test;
`recovered.node_properties` and `recovered.rel_properties` are counted by a scan
of every node and every relationship of the recovered store with the kernel's
cursors: `256*3` node properties and `1139*3` relationship properties. The
lines prefixed with `# ` are volatile **telemetry** —
durations, on-disk bytes, and heap — that vary per run and per machine and are
never pinned. The example persists to an `os.MkdirTemp` directory removed on
exit, and that absolute path is deliberately kept out of the report so the
deterministic output stays byte-stable.

## Evidence it collects

For a persistence subject the example reports the recovery footprint and cost:

- **on-disk bytes** — `disk.data_bytes` (the paged data files) and
  `disk.wal_bytes` (the write-ahead log segments and control file), apparent
  file sizes: both are allocated in large units, so the small default is
  dominated by the fixed allocation;
- **close and recovery wall-clock** — `close.elapsed` (the final checkpoint),
  `recovery.elapsed`, the WAL records scanned from the checkpoint's redo
  position (`recovery.wal_records`) and the redo blocks applied
  (`recovery.redo_applied`);
- **live heap before versus after the reopen** — `mem.heap_before_recovery`,
  `mem.heap_after_recovery`, and their `mem.heap_growth`, each measured after a
  forced GC so the figure reflects reachable bytes. The reopen loads no graph
  into the heap: pages are read on demand through the off-heap page cache.

Scale `-nodes` up and watch the data bytes grow with the graph while the
recovery work stays bounded by the WAL tail after the last checkpoint, and
`weights.bit_exact` stays `true` — the durability and the bit-exact codec
contract hold at any size.

## Key APIs

- `store.OpenPagedCtx[N, W]` / `store.Options[N, W]` — create, or reopen and recover, a typed paged store with a codec pair, honouring context cancellation; `Opened.PagedRecovery` reports `IsClean`, `CheckpointFound` and the recovery `Stats`.
- `store/txn.Store.Begin` / `Tx.Commit` (`Opened.Store`) / `txn.NewInt64Codec` / `txn.NewFloat64WeightCodec` — the typed transactional store and the codecs that make int64 keys and float64 weights round-trip bit-for-bit.
- `DB.CloseCtx` (embedded in `store.Opened`) — final checkpoint, then the WAL.
- `lpg.Graph.View` / `graph.View.Neighbours` — read every relationship weight at one snapshot for the bit-exact check.
- `lpg.Graph.NodePropertyCtx` / `EdgePropertyCtx` and `lpg.Float64Value` / `lpg.Int64Value` / `lpg.StringValue` / `lpg.BoolValue` — the error-returning readers and the typed property constructors.
- `paged.Graph.BeginRead` / `PagedView` and `kernel.NodeCursor` / `kernel.RelCursor` / `kernel.PropertyCursor` — count the recovered properties by a scan at one snapshot.

## Further reading

- [`store`](../../store) — the paged store's open, close and format gate
- [`store/recovery`](../../store/recovery) — WAL-tail recovery of a paged store
- [`store/txn`](../../store/txn) — the transactional store and codec API
- [Example 04 — persistence](../04_persistence) — the string-keyed persistence round-trip
- [Example 17 — transactional log](../17_transactional_log) — WAL + background checkpoint flow
- [Example 26 — social scale bench](../26_social_scale_bench) — the reference example for the standard this one follows
- [docs/examples-standard.md](../../docs/examples-standard.md) — the standard every example follows
```
