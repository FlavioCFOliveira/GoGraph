package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// cmdCheckpoint forces a checkpoint of the paged store: the store's fuzzy
// checkpointer writes every dirty page back to the data files and logs a
// checkpoint record whose redo position bounds the WAL a later reopen must
// redo. It does not stop writers and writes no copy of the graph.
//
// On success cmdCheckpoint writes a single JSON object to stdout:
//
//	{"checkpoint_lsn":<redo position>,"pages_flushed":<n>,"status":"ok"}
//
// If the data directory has not been initialised, the command returns an
// error from openStore that points users at `init -d <dir>`.
func cmdCheckpoint(args []string) error {
	dir, _, prof, err := parseDataDir("checkpoint", args)
	if err != nil {
		return err
	}
	return prof.Run(os.Stdout, func() error {
		return runCheckpoint(context.Background(), dir, os.Stdout)
	})
}

// runCheckpoint is the entry point used by both cmdCheckpoint and its test.
func runCheckpoint(ctx context.Context, dir string, out io.Writer) (retErr error) {
	o, err := openStore(ctx, dir)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := o.Close(); cerr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("checkpoint: close store: %w", cerr))
		}
	}()

	cp := o.opened.Paged().Components().Checkpoint
	if err := cp.TriggerCtx(ctx); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	st := cp.Stats()
	if st.LastError != "" {
		return fmt.Errorf("checkpoint: %s", st.LastError)
	}
	return writeJSONObject(out, map[string]any{
		"status":         "ok",
		"checkpoint_lsn": st.RedoLSN,
		"pages_flushed":  st.LastPagesFlushed,
	})
}
