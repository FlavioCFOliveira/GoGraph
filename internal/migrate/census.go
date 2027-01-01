package migrate

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

// census.go — does the new store hold what the old one held? (rmp #4024). The components of
// a snapshot are compared with the counts in its manifest, and the finished store is counted
// for the report.

// Counts is what the finished store holds, the tail included. It is a plain value.
type Counts struct {
	// Nodes and Rels are the live nodes and relationships.
	Nodes, Rels uint64
	// UntypedRels are the relationships among Rels without a type.
	UntypedRels uint64
	// NodeLabels adds up the labels of every node; NodeProps and RelProps the properties of
	// every node and of every relationship.
	NodeLabels, NodeProps, RelProps uint64
	// Constraints and Indexes are the definitions.
	Constraints, Indexes int
}

// census reads every node and relationship of g once and counts them. g has no writer.
func census[N comparable, W any](ctx context.Context, g *paged.Graph[N, W]) (n Counts, err error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return n, fmt.Errorf("migrate: count the new store: %w", err)
	}
	defer func() {
		if rerr := tx.Rollback(context.WithoutCancel(ctx)); rerr != nil {
			err = errors.Join(err, fmt.Errorf("migrate: count the new store: %w", rerr))
		}
	}()
	k := g.Kernel()
	props := k.PropertyCursor()
	defer props.Close()
	nodes := k.NodeCursor()
	defer nodes.Close()
	for nodes.Scan(ctx, tx.Snapshot(), 0, 0); nodes.Next(); n.Nodes++ {
		if n.Nodes%4096 == 0 && ctx.Err() != nil {
			return n, ctx.Err()
		}
		n.NodeLabels += uint64(nodes.LabelCount()) //nolint:gosec // G115: a count, never negative
		if err := nodes.Properties(props); err != nil {
			return n, fmt.Errorf("migrate: count the new store: node %d: %w", nodes.ID(), err)
		}
		for props.Next() {
			n.NodeProps++
		}
		if err := props.Err(); err != nil {
			return n, fmt.Errorf("migrate: count the new store: node %d: %w", nodes.ID(), err)
		}
	}
	if err := nodes.Err(); err != nil {
		return n, fmt.Errorf("migrate: count the nodes of the new store: %w", err)
	}
	untyped, hasUntyped, err := g.Components().Tokens.Lookup(ctx, record.TokenRelType, paged.DefaultRelType)
	if err != nil {
		return n, fmt.Errorf("migrate: count the new store: %w", err)
	}
	rels := k.RelCursor()
	defer rels.Close()
	for rels.Scan(ctx, tx.Snapshot(), 0, 0); rels.Next(); n.Rels++ {
		if n.Rels%4096 == 0 && ctx.Err() != nil {
			return n, ctx.Err()
		}
		if hasUntyped && rels.Type() == untyped {
			n.UntypedRels++
		}
		if err := rels.Properties(props); err != nil {
			return n, fmt.Errorf("migrate: count the new store: relationship %d: %w", rels.ID(), err)
		}
		for props.Next() {
			n.RelProps++
		}
		if err := props.Err(); err != nil {
			return n, fmt.Errorf("migrate: count the new store: relationship %d: %w", rels.ID(), err)
		}
	}
	if err := rels.Err(); err != nil {
		return n, fmt.Errorf("migrate: count the relationships of the new store: %w", err)
	}
	return n, nil
}

// read counts the records of the snapshot's components as they are streamed.
type read struct {
	keys, tombstones, slots uint64
}

// checkManifestCounts compares the counts in the snapshot's manifest with what its
// components held and with the live nodes built from them. The releases that write manifest
// version 6 (v0.18.0 and v0.19.0) count the relationship slots of csr.bin, and either the
// live nodes (a checkpoint) or every key (cmd/gograph-import). What older releases counted
// is not known to be exact, so their manifests are not compared.
func checkManifestCounts(m *snapshot.Manifest, n read, live uint64) error {
	if m == nil || m.Version < snapshot.ManifestVersionSlotProps {
		return nil
	}
	if m.Size != n.slots {
		return fmt.Errorf("%w: the snapshot's manifest counts %d relationships, and %s holds %d", ErrSourceIncomplete, m.Size, snapshot.CSRFile, n.slots)
	}
	if m.Order != live && m.Order != n.keys {
		return fmt.Errorf("%w: the snapshot's manifest counts %d nodes, and its components hold %d (%d keys, %d deleted)", ErrSourceIncomplete, m.Order, live, n.keys, n.tombstones)
	}
	return nil
}
