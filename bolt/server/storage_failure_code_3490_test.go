package server

// storage_failure_code_3490_test.go — rmp #3490: FailureCode of every paged
// storage error class against the final table (rmp #3393 DECISION 4183, rmp
// #3471 DECISIONs 4978/4979), and the entity encoders returning a property
// read failure instead of a partial structure.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/db"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The codes of the final table.
const (
	codeDatabaseUnavailable = "Neo.TransientError.General.DatabaseUnavailable"
	codeUnknown             = "Neo.DatabaseError.General.UnknownError"
	codeResourceExhaustion  = "Neo.TransientError.Request.ResourceExhaustion"
	codeMemoryPool          = "Neo.TransientError.General.MemoryPoolOutOfMemoryError"
	codeTxOutOfMemory       = "Neo.ClientError.General.TransactionOutOfMemoryError"
	codeOutdated            = "Neo.TransientError.Transaction.Outdated"
)

// TestFailureCode_PagedStorageErrors_3490 asserts one row per error class of
// the final table: the status code, its classification and the real driver's
// retry decision, and the message the client receives. Every row is checked
// bare, wrapped once and wrapped twice with %w, as the engine returns them
// (for example "cypher: …: %w"). Fail-stop rows are listed first and carry a
// cause that also matches a later row, which pins the order of the arms.
func TestFailureCode_PagedStorageErrors_3490(t *testing.T) {
	t.Parallel()
	enospc := &fs.PathError{Op: "ftruncate", Path: "/data/pages/props.bin", Err: syscall.ENOSPC}
	corruptPage := &pagefile.CorruptError{Reason: "checksum mismatch", Page: 7, File: pagefile.FileKindProps}
	cases := []struct {
		name      string
		err       error
		code      string
		transient bool // classification TransientError, retried by the driver
		forwarded bool // message sent as is (a client fault); otherwise masked
	}{
		// Fail-stop: tested first (DECISION 4789).
		{name: "ErrStoreUnavailable", err: store.ErrStoreUnavailable, code: codeDatabaseUnavailable, transient: true},
		{name: "lpg.ErrClosed", err: lpg.ErrClosed, code: codeDatabaseUnavailable, transient: true},
		{name: "pager fail-stop over a checksum mismatch", err: fmt.Errorf("%w: %w", pagecache.ErrFailed, corruptPage), code: codeDatabaseUnavailable, transient: true},
		{name: "undo fail-stop over an I/O failure", err: fmt.Errorf("%w: %w", undo.ErrFailed, store.ErrIOFailure), code: codeDatabaseUnavailable, transient: true},
		{name: "fail-stop over a WAL durability failure", err: fmt.Errorf("%w: %w", pagecache.ErrFailed, wal.ErrDurabilityFailed), code: codeDatabaseUnavailable, transient: true},
		// Corruption and I/O: never retryable.
		{name: "ErrCorruption", err: store.ErrCorruption, code: codeUnknown},
		{name: "CorruptError (checksum mismatch)", err: corruptPage, code: codeUnknown},
		{name: "decoder bounds (ErrOutOfBounds)", err: pagefile.ErrOutOfBounds, code: codeUnknown},
		{name: "ErrIOFailure", err: store.ErrIOFailure, code: codeUnknown},
		{name: "corruption beside cache exhaustion", err: errors.Join(store.ErrCacheExhausted, store.ErrCorruption), code: codeUnknown},
		{name: "undo.ErrCorrupt (bare sentinel)", err: undo.ErrCorrupt, code: codeUnknown},
		{name: "undo.CorruptError", err: &undo.CorruptError{Reason: "bad record kind", Page: 3}, code: codeUnknown},
		// Resource exhaustion: retryable.
		{name: "ErrCacheExhausted", err: store.ErrCacheExhausted, code: codeResourceExhaustion, transient: true},
		{name: "ErrDiskFull", err: store.ErrDiskFull, code: codeResourceExhaustion, transient: true},
		{name: "ENOSPC classified as disk full", err: pagefile.WrapDiskFull(enospc), code: codeResourceExhaustion, transient: true},
		{name: "ErrUndoSpace", err: undo.ErrUndoSpace, code: codeResourceExhaustion, transient: true},
		{name: "mvcc.ErrNoUndoStream", err: mvcc.ErrNoUndoStream, code: codeResourceExhaustion, transient: true},
		{name: "ErrNoWriteSlot", err: store.ErrNoWriteSlot, code: txQuotaRefusalCode, transient: true},
		// Transaction undo above its own bound: a client error, not retried
		// (sprint 382 DECISION 560).
		{name: "undo.ErrTxUndoLimit", err: undo.ErrTxUndoLimit, code: codeTxOutOfMemory, forwarded: true},
		// Memory pools.
		{name: "memtrack.ErrPoolExhausted", err: memtrack.ErrPoolExhausted, code: codeMemoryPool, transient: true},
		{name: "memtrack.ErrStatementExceeded", err: memtrack.ErrStatementExceeded, code: codeTxOutOfMemory, forwarded: true},
		// Revoked snapshot.
		{name: "ErrSnapshotTooOld", err: mvcc.ErrSnapshotTooOld, code: codeOutdated, transient: true},
	}
	sess := newSession(newTestEngine(t), NoAuthHandler{}, "")
	for _, tc := range cases {
		for _, w := range []struct {
			name string
			err  error
		}{
			{"bare", tc.err},
			{"wrapped", fmt.Errorf("cypher: read %s: %w", "props", tc.err)},
			{"wrapped twice", fmt.Errorf("cypher: statement: %w", fmt.Errorf("exec: scan: %w", tc.err))},
		} {
			t.Run(tc.name+"/"+w.name, func(t *testing.T) {
				t.Parallel()
				code := FailureCode(w.err)
				if code != tc.code {
					t.Fatalf("FailureCode = %q, want %q", code, tc.code)
				}
				msg := sess.sanitiseErr(w.err)
				dErr := &db.Neo4jError{Code: code, Msg: msg}
				if got := dErr.Classification() == "TransientError"; got != tc.transient {
					t.Errorf("classification %q, want transient=%v", dErr.Classification(), tc.transient)
				}
				if got := neo4j.IsRetryable(dErr); got != tc.transient {
					t.Errorf("neo4j.IsRetryable = %v, want %v", got, tc.transient)
				}
				if tc.forwarded {
					if msg != w.err.Error() {
						t.Errorf("message = %q, want the client fault forwarded as %q", msg, w.err.Error())
					}
					return
				}
				if !strings.HasPrefix(msg, internalErrPrefix) || strings.Contains(msg, w.err.Error()) {
					t.Errorf("message = %q, want the masked generic text", msg)
				}
				if strings.Contains(msg, "props.bin") || strings.Contains(msg, "pagefile") {
					t.Errorf("message %q discloses internal detail", msg)
				}
			})
		}
	}
}

// TestPagedErrorReExports_3490 pins that the storage-neutral names the Bolt
// mapping matches are the same sentinels the paged components return, so a
// component error is never missed by the mapping.
func TestPagedErrorReExports_3490(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		got, want error
	}{
		{"store.ErrStoreUnavailable", store.ErrStoreUnavailable, pagefile.ErrStoreUnavailable},
		{"store.ErrCorruption", store.ErrCorruption, pagefile.ErrCorrupt},
		{"store.ErrIOFailure", store.ErrIOFailure, pagefile.ErrIOFailure},
		{"store.ErrDiskFull", store.ErrDiskFull, pagefile.ErrDiskFull},
		{"store.ErrCacheExhausted", store.ErrCacheExhausted, pagecache.ErrCacheExhausted},
		{"lpg.ErrStoreUnavailable", lpg.ErrStoreUnavailable, pagefile.ErrStoreUnavailable},
		{"lpg.ErrCorruption", lpg.ErrCorruption, pagefile.ErrCorrupt},
		{"lpg.ErrIOFailure", lpg.ErrIOFailure, pagefile.ErrIOFailure},
		{"lpg.ErrDiskFull", lpg.ErrDiskFull, pagefile.ErrDiskFull},
		{"lpg.ErrCacheExhausted", lpg.ErrCacheExhausted, pagecache.ErrCacheExhausted},
		{"pagecache.ErrFailed is a fail-stop", pagecache.ErrFailed, pagefile.ErrStoreUnavailable},
		{"undo.ErrFailed is a fail-stop", undo.ErrFailed, pagefile.ErrStoreUnavailable},
		{"undo.ErrCorrupt is a corruption", undo.ErrCorrupt, pagefile.ErrCorrupt},
	} {
		if !errors.Is(tc.got, tc.want) {
			t.Errorf("%s does not match %v", tc.name, tc.want)
		}
	}
}

// propsReadFS is a pagefile.FS whose props.bin reads fail while armed.
type propsReadFS struct {
	pagefile.FS
	armed atomic.Bool
	hits  atomic.Int64
}

func (f *propsReadFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.FS.OpenFile(path, flag, mode)
	if err != nil || filepath.Base(path) != "props.bin" {
		return file, err
	}
	return &propsReadFile{File: file, fs: f}, nil
}

type propsReadFile struct {
	pagefile.File
	fs *propsReadFS
}

func (pf *propsReadFile) ReadAt(p []byte, off int64) (int, error) {
	if pf.fs.armed.Load() {
		pf.fs.hits.Add(1)
		return 0, &fs.PathError{Op: "pread", Path: "props.bin", Err: syscall.EIO}
	}
	return pf.File.ReadAt(p, off)
}

// TestEntityEncoders_ReturnPropertyReadError_3490 proves, below the session,
// that entityToStruct and fillPackRow return the storage error of a property
// read (rmp #3471 DECISION 4979) instead of a structure with an incomplete
// property map, and that the row is left unfilled. The node's only property
// value is stored out of line in props.bin, whose reads fail once the row is
// positioned.
func TestEntityEncoders_ReturnPropertyReadError_3490(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "db")
	opts := store.Options[string, float64]{Codec: txn.NewStringCodec()}
	o, err := store.OpenPaged(dir, opts, &paged.Options{NoSync: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	big := strings.Repeat("v", 2*pagefile.BigValueBytes)
	r, err := cypher.NewEngineWithOpened(o).RunAny(t.Context(), "CREATE (:N {big: $big})", map[string]any{"big": big})
	if err == nil {
		err = r.Close()
	}
	if cerr := o.CloseCtx(t.Context()); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	pfs := &propsReadFS{FS: pagefile.NewOSFS(nil)}
	o, err = store.OpenPaged(dir, opts, &paged.Options{NoSync: true, FS: pfs})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() {
		pfs.armed.Store(false)
		_ = o.CloseCtx(context.Background()) // the store is healthy: a read error does not fail-stop it
	})
	res, err := cypher.NewEngineWithOpened(o).NewSession().RunAnyStreamed(t.Context(), "MATCH (n:N) RETURN n", nil)
	if err != nil {
		t.Fatalf("RunAnyStreamed: %v", err)
	}
	t.Cleanup(func() { _ = res.Close() })
	if !res.ReadEntitiesDirectly() || !res.Next() {
		t.Fatalf("no direct-read row: %v", res.Err())
	}
	if _, ok := res.EntityAt(0); !ok {
		t.Fatal("column 0 is not a direct entity")
	}
	pfs.armed.Store(true)

	e, _ := res.EntityAt(0)
	st, err := entityToStruct(e, 5)
	checkReadErr(t, "entityToStruct", err)
	if st.Tag != 0 || st.Fields != nil {
		t.Errorf("entityToStruct returned a structure with its error: %+v", st)
	}
	row := make([]packstream.Value, 1)
	checkReadErr(t, "fillPackRow", fillPackRow(row, res, 5))
	checkReadErr(t, "fillRowRawScalar", fillRowRawScalar(row, res, 5))
	if row[0] != nil {
		t.Errorf("row cell filled despite the error: %#v", row[0])
	}
	if pfs.hits.Load() == 0 {
		t.Fatal("no props.bin read was faulted")
	}
}

func checkReadErr(t *testing.T, fn string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrIOFailure) || !errors.Is(err, syscall.EIO) {
		t.Fatalf("%s error = %v, want one wrapping store.ErrIOFailure and EIO", fn, err)
	}
	if got := FailureCode(err); got != codeUnknown {
		t.Errorf("%s: FailureCode = %q, want %q", fn, got, codeUnknown)
	}
}
