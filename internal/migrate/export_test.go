package migrate

import (
	"context"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/keyident"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate/legacylog"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeeditseam"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// ReplayOps replays txns, the operations of old transactions, into g as [ReplayTail] does,
// with windows of about window bytes; 0 means the usual size.
func ReplayOps[N comparable, W any](ctx context.Context, g *paged.Graph[N, W], cons []legacylog.ConstraintRecord, txns [][]txn.Op[N, W], window int) error {
	b, err := pagedcommit.New(g)
	if err != nil {
		return err
	}
	c, _ := nodeeditseam.KeyCodec(g).(txn.Codec[N])
	r := newReplayer(b, keyident.New(c), 0, cons)
	for _, ops := range txns {
		for i := range ops {
			switch ops[i].Kind {
			case txn.OpSetEdgeLabel, txn.OpSetEdgeProperty, txn.OpDelEdgeProperty, txn.OpRemoveEdge:
				r.byPair = true
			}
		}
	}
	if window > 0 {
		r.window = window
	}
	for i, ops := range txns {
		if err := r.collect(ctx, &legacylog.TailTxn[N, W]{Ops: ops, TxnSeq: uint64(i + 1), Frame: i + 1}); err != nil {
			return err
		}
	}
	return r.commit(ctx)
}

// MarkComplete marks the staging store of dir as [Migrate] does, as made from the store in original.
func MarkComplete(dir, original string) error {
	of, err := printOf(original)
	if err != nil {
		return err
	}
	return os.Mkdir(filepath.Join(dir+StagingSuffix, markComplete+of), 0o700)
}

// Plan returns what a run would do in dir, by name, or its error.
func Plan(dir string) (string, error) {
	act, err := newPublisher().plan(dir)
	return [...]string{"none", "start", "both renames", "last rename", "renew"}[act], err
}

// PrintOf returns the print of an old store.
func PrintOf(dir string) (string, error) { return printOf(dir) }
