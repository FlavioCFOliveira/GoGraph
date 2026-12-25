package server_test

// paged_failure_3490_test.go — rmp #3490: the paged engine's storage failures
// reach a real Bolt client as FAILURE with the agreed code, the masked message
// and no partial row (rmp #3471 DECISIONs 4978/4979, rmp #3393 DECISION 4183).
//
// The store is a real paged store on disk (the RAM drive under -exec TMPDIR).
// Faults are injected below the page cache by a pagefile.FS wrapper that
// fails or corrupts reads of props.bin, the file holding the out-of-line
// property values (storage format §8.4, §10.3). A node whose only big value
// lives there can be matched (node record in nodes.bin) and fail only when its
// properties are encoded for the wire, which is the entityToStruct path.
//
// Which props.bin pages a statement reads is measured, not assumed: each
// fault run allows exactly the pages a fault-free cold run of a calibration
// statement read (statistics and token chains read at plan time), and faults
// every other props.bin page.

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/neo4j/neo4j-go-driver/v5/neo4j/db"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// maskedPrefix is the start of the generic message sanitiseErr sends for
// every error that is not a client fault.
const maskedPrefix = "An internal error occurred. See server logs for details (session: "

// faultMode selects what faultPageFS does to a props.bin read.
type faultMode uint8

const (
	faultOff     faultMode = iota // pass every read through
	faultRecord                   // pass through and record the offset
	faultEIO                      // fail reads outside allow with EIO
	faultCorrupt                  // corrupt reads outside allow (CRC mismatch)
)

// faultPageFS is a pagefile.FS over the OS filesystem whose files named
// props.bin read through the fault rule. Safe for concurrent use.
type faultPageFS struct {
	pagefile.FS
	mu    sync.Mutex
	mode  faultMode
	allow map[int64]bool // offsets passed through in the fault modes
	seen  map[int64]bool // offsets read in faultRecord
	hits  int            // reads (or extensions) faulted
	full  bool           // extensions of props.bin fail with ENOSPC
}

func newFaultPageFS() *faultPageFS {
	return &faultPageFS{FS: pagefile.NewOSFS(nil), seen: map[int64]bool{}}
}

func (f *faultPageFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.FS.OpenFile(path, flag, mode)
	if err != nil || filepath.Base(path) != "props.bin" {
		return file, err
	}
	return &faultFile{File: file, fs: f}, nil
}

func (f *faultPageFS) set(mode faultMode, allow map[int64]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mode, f.allow = mode, allow
}

func (f *faultPageFS) setDiskFull(full bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.full = full
}

func (f *faultPageFS) recorded() map[int64]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.seen)
}

func (f *faultPageFS) faulted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

type faultFile struct {
	pagefile.File
	fs *faultPageFS
}

func (ff *faultFile) ReadAt(p []byte, off int64) (int, error) {
	ff.fs.mu.Lock()
	mode, allowed := ff.fs.mode, ff.fs.allow[off]
	if mode == faultRecord {
		ff.fs.seen[off] = true
	}
	inject := (mode == faultEIO || mode == faultCorrupt) && !allowed
	if inject {
		ff.fs.hits++
	}
	ff.fs.mu.Unlock()
	if inject && mode == faultEIO {
		return 0, &fs.PathError{Op: "pread", Path: "props.bin", Err: syscall.EIO}
	}
	n, err := ff.File.ReadAt(p, off)
	if inject && n > 64 {
		p[64] ^= 0xFF // inside the payload: the page CRC no longer matches
	}
	return n, err
}

// Truncate fails with ENOSPC while the device is "full"; the allocator grows a
// data file only through Truncate (store/pagefile/alloc.go grow).
func (ff *faultFile) Truncate(size int64) error {
	ff.fs.mu.Lock()
	full := ff.fs.full
	if full {
		ff.fs.hits++
	}
	ff.fs.mu.Unlock()
	if full {
		return &fs.PathError{Op: "ftruncate", Path: "props.bin", Err: syscall.ENOSPC}
	}
	return ff.File.Truncate(size)
}

// pagedBoltStore is one open of the seeded paged store behind a Bolt server.
type pagedBoltStore struct {
	fs   *faultPageFS
	addr string
	logs *syncBuffer
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// bigValue returns a string property value stored out of line (its encoding
// exceeds pagefile.BigValueBytes). It spans more than one page so that its
// chain owns whole props.bin pages: a value smaller than a page may be packed
// into a page shared with another node's value (storage format §10.5), and
// then faulting one node's pages cannot be told apart from the other's
// (rmp #3552).
func bigValue(c byte) string { return strings.Repeat(string(c), 2*pagefile.PageSize) }

// seedPagedStore creates a paged store in a fresh directory holding
// (:First {k:1, big}) and then (:Second {k:2, big}), and closes it, so every
// later open starts with a cold page cache.
func seedPagedStore(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "db")
	o, err := store.OpenPaged(dir, store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{NoSync: true})
	if err != nil {
		t.Fatalf("create paged store: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = o.CloseCtx(context.Background()) // failure path: release the engine's goroutines
		}
	}()
	eng := cypher.NewEngineWithOpened(o)
	for _, q := range []struct {
		query string
		big   string
	}{
		{"CREATE (:First {k: 1, big: $big})", bigValue('a')},
		{"CREATE (:Second {k: 2, big: $big})", bigValue('b')},
	} {
		res, err := eng.RunAny(t.Context(), q.query, map[string]any{"big": q.big})
		if err != nil {
			t.Fatalf("%s: %v", q.query, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: close result: %v", q.query, err)
		}
	}
	closed = true
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatalf("close seeded store: %v", err)
	}
	return dir
}

// openPagedBolt opens dir with a fresh faultPageFS and serves it over Bolt.
// The server stops before the store closes (cleanups run last-in first-out).
func openPagedBolt(t *testing.T, dir string) *pagedBoltStore {
	t.Helper()
	ffs := newFaultPageFS()
	o, err := store.OpenPaged(dir, store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{NoSync: true, FS: ffs})
	if err != nil {
		t.Fatalf("open paged store: %v", err)
	}
	t.Cleanup(func() {
		ffs.set(faultOff, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = o.CloseCtx(ctx) // a fail-stopped store reports its failure again at close
	})
	logs := &syncBuffer{}
	srv, err := server.NewServer(cypher.NewEngineWithOpened(o), server.Options{
		ConnTimeout: 10 * time.Second,
		Auth:        server.NoAuthHandler{},
		Logger:      slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return")
		}
	})
	return &pagedBoltStore{fs: ffs, addr: ln.Addr().String(), logs: logs}
}

// connect opens a raw Bolt 5.6 session (the highest version the server
// offers) on s.
func (s *pagedBoltStore) connect(t *testing.T) *boltTestClient {
	t.Helper()
	c := newBoltTestClient(t, s.addr)
	t.Cleanup(func() { c.close(t) })
	if v := c.negotiateVersion(t, 5, 6); v != (proto.Version{Major: 5, Minor: 6}) {
		t.Fatalf("negotiated %v, want 5.6", v)
	}
	c.hello(t)
	if _, ok := c.logon51(t, "test").(*proto.Success); !ok {
		t.Fatal("LOGON was not answered with SUCCESS")
	}
	return c
}

// coldReads opens dir cold, runs query to completion with props.bin reads
// recorded, and returns the offsets read.
func coldReads(t *testing.T, dir, query string) map[int64]bool {
	t.Helper()
	s := openPagedBolt(t, dir)
	s.fs.set(faultRecord, nil)
	c := s.connect(t)
	c.run(t, query, nil)
	c.pullAll(t)
	s.fs.set(faultOff, nil)
	return s.fs.recorded()
}

// recvRawFailure reads the next message and requires a FAILURE, returning its
// metadata map exactly as it is on the wire.
func (c *boltTestClient) recvRawFailure(t *testing.T) map[string]packstream.Value {
	t.Helper()
	raw, err := c.cr.ReadMessage()
	if err != nil {
		t.Fatalf("read message: %v", err)
	}
	dec := packstream.NewDecoder(bytes.NewReader(raw))
	tag, n, err := dec.ReadStructHeader()
	if err != nil {
		t.Fatalf("decode struct header: %v", err)
	}
	if tag != proto.TagFailure {
		msg, _ := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(raw)))
		t.Fatalf("got message tag 0x%02X (%T %+v), want FAILURE 0x7F", tag, msg, msg)
	}
	if n != 1 {
		t.Fatalf("FAILURE has %d fields, want 1", n)
	}
	v, err := dec.ReadValue()
	if err != nil {
		t.Fatalf("decode FAILURE metadata: %v", err)
	}
	m, ok := v.(map[string]packstream.Value)
	if !ok {
		t.Fatalf("FAILURE metadata is %T, want a map", v)
	}
	return m
}

// failureWant is the expected client view of one error class.
type failureWant struct {
	code      string
	transient bool // driver classification TransientError, retried
}

// checkFailure asserts the FAILURE metadata: exactly code and message (Bolt
// 5.6 carries no GQLSTATUS fields), the agreed code, the masked message, and
// the real driver's retry decision.
func checkFailure(t *testing.T, meta map[string]packstream.Value, want failureWant) {
	t.Helper()
	if len(meta) != 2 {
		t.Errorf("FAILURE metadata keys = %v, want exactly code and message (no gql_status, "+
			"neo4j_code, description or diagnostic_record before Bolt 5.7)", slices.Sorted(maps.Keys(meta)))
	}
	code, _ := meta["code"].(string)
	msg, _ := meta["message"].(string)
	if code != want.code {
		t.Errorf("code = %q, want %q", code, want.code)
	}
	if !strings.HasPrefix(msg, maskedPrefix) {
		t.Errorf("message = %q, want the masked generic message", msg)
	}
	for _, leak := range []string{"props.bin", "pagecache", "pagefile", "pread", "input/output", "checksum", "/"} {
		if strings.Contains(strings.TrimPrefix(msg, maskedPrefix), leak) {
			t.Errorf("message %q discloses %q", msg, leak)
		}
	}
	dErr := &db.Neo4jError{Code: code, Msg: msg}
	if got := dErr.Classification() == "TransientError"; got != want.transient {
		t.Errorf("driver classification of %q = %q, want transient=%v", code, dErr.Classification(), want.transient)
	}
	if got := neo4j.IsRetryable(dErr); got != want.transient {
		t.Errorf("neo4j.IsRetryable(%q) = %v, want %v", code, got, want.transient)
	}
}

// pagedFaultCases are the two faults a page read can meet: a read error
// (ErrIOFailure, the pager stays healthy) and a page that fails its checksum
// (ErrCorruption under the pager's fail-stop, so ErrStoreUnavailable).
var pagedFaultCases = []struct {
	name   string
	mode   faultMode
	want   failureWant
	sticky bool // the store refuses every later statement
}{
	{
		name: "read error",
		mode: faultEIO,
		want: failureWant{code: "Neo.DatabaseError.General.UnknownError", transient: false},
	},
	{
		name:   "checksum mismatch fail-stops the store",
		mode:   faultCorrupt,
		want:   failureWant{code: "Neo.TransientError.General.DatabaseUnavailable", transient: true},
		sticky: true,
	},
}

// TestPagedPropertyReadFailure_PullEndsWithFailure_3490 proves that a
// property read failure met while encoding a row ends PULL with FAILURE before
// any RECORD of that row, classified and masked as agreed, and that the
// session and the store behave as the class says afterwards.
func TestPagedPropertyReadFailure_PullEndsWithFailure_3490(t *testing.T) {
	t.Parallel()
	dir := seedPagedStore(t)
	const query = "MATCH (n:First) RETURN n"
	base := coldReads(t, dir, "MATCH (n:First) RETURN n.k")
	for _, tc := range pagedFaultCases {
		t.Run(tc.name, func(t *testing.T) {
			s := openPagedBolt(t, dir)
			c := s.connect(t)
			s.fs.set(tc.mode, base)
			c.run(t, query, nil)
			c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
			checkFailure(t, c.recvRawFailure(t), tc.want) // the first response: no RECORD went out
			if s.fs.faulted() == 0 {
				t.Fatal("no props.bin read was faulted: the failure did not come from the injected fault")
			}
			if !strings.Contains(s.logs.String(), "props.bin") {
				t.Errorf("server log does not carry the cause; log:\n%s", s.logs.String())
			}
			assertAfterFault(t, c, tc.sticky, tc.want)
		})
	}
}

// assertAfterFault resets the failed session and runs a statement that reads
// no faulted page: a read error leaves the store healthy, a fail-stop refuses
// it with the same code.
func assertAfterFault(t *testing.T, c *boltTestClient, sticky bool, want failureWant) {
	t.Helper()
	c.sendRequest(t, &proto.Reset{})
	c.recvSuccess(t)
	const query = "MATCH (n:First) RETURN n.k AS k"
	if sticky { // refused where its plan is chosen, which reads a counter (rmp #4096)
		c.sendRequest(t, &proto.Run{Query: query, Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}})
		checkFailure(t, c.recvRawFailure(t), want)
		return
	}
	c.run(t, query, nil)
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	rec, ok := c.recvResponse(t).(*proto.Record)
	if !ok || len(rec.Data) != 1 || rec.Data[0] != int64(1) {
		t.Fatalf("after a read error the store must keep serving: got %#v, want RECORD [1]", rec)
	}
	c.recvSuccess(t)
}

// TestPagedPropertyReadFailure_HasMorePeek_3490 proves the two has_more
// lookahead paths: PULL {n:1} sends the first row and then FAILURE when the
// peeked second row cannot be read (never a SUCCESS with has_more), and
// DISCARD {n:1} ends with FAILURE on the same peek. The peeked row is never
// sent.
func TestPagedPropertyReadFailure_HasMorePeek_3490(t *testing.T) {
	t.Parallel()
	dir := seedPagedStore(t)
	const query = "MATCH (n) RETURN n"
	base := coldReads(t, dir, "MATCH (n) RETURN n.k")
	first := coldReads(t, dir, "MATCH (n:First) RETURN n")
	withFirst := maps.Clone(base)
	maps.Copy(withFirst, first)
	// The PULL cases fault the peek only if the second node's value needs a
	// page the first node's read did not (rmp #3552: two packed values once
	// shared their only page, and the peek then succeeded).
	second := coldReads(t, dir, "MATCH (n:Second) RETURN n")
	if !slices.ContainsFunc(slices.Collect(maps.Keys(second)), func(off int64) bool { return !withFirst[off] }) {
		t.Fatalf("precondition: every props.bin page the Second node reads (%v) is also read for the First node (%v); "+
			"the peek of the second row cannot be faulted alone",
			slices.Sorted(maps.Keys(second)), slices.Sorted(maps.Keys(withFirst)))
	}

	for _, tc := range pagedFaultCases {
		t.Run("PULL/"+tc.name, func(t *testing.T) {
			s := openPagedBolt(t, dir)
			c := s.connect(t)
			s.fs.set(tc.mode, withFirst)
			c.run(t, query, nil)
			c.sendRequest(t, &proto.Pull{N: 1, QID: -1})
			rec, ok := c.recvResponse(t).(*proto.Record)
			if !ok {
				t.Fatalf("first response = %T, want the RECORD of the readable first node", rec)
			}
			node, ok := rec.Data[0].(packstream.Struct)
			if !ok || len(node.Fields) < 3 {
				t.Fatalf("first record = %#v, want a Node structure", rec.Data)
			}
			if labels, _ := node.Fields[1].([]packstream.Value); len(labels) != 1 || labels[0] != "First" {
				t.Fatalf("first node labels = %v, want [First] (scan order changed; the allowed pages no longer match)", node.Fields[1])
			}
			if props, _ := node.Fields[2].(map[string]packstream.Value); props["big"] != bigValue('a') {
				t.Fatalf("first node properties incomplete: %d keys", len(props))
			}
			checkFailure(t, c.recvRawFailure(t), tc.want)
			if s.fs.faulted() == 0 {
				t.Fatal("no props.bin read was faulted")
			}
		})
		t.Run("DISCARD/"+tc.name, func(t *testing.T) {
			s := openPagedBolt(t, dir)
			c := s.connect(t)
			s.fs.set(tc.mode, base)
			c.run(t, query, nil)
			c.sendRequest(t, &proto.Discard{N: 1, QID: -1})
			checkFailure(t, c.recvRawFailure(t), tc.want)
			if s.fs.faulted() == 0 {
				t.Fatal("no props.bin read was faulted")
			}
		})
	}
}

// TestPagedDiskFull_ResourceExhaustion_3490 proves that a full device met
// while a write statement extends props.bin reaches the client as
// Neo.TransientError.Request.ResourceExhaustion with the masked message, that
// nothing of the statement is visible, and that the same statement succeeds
// once space is back (the reason the code is transient).
func TestPagedDiskFull_ResourceExhaustion_3490(t *testing.T) {
	t.Parallel()
	dir := seedPagedStore(t)
	s := openPagedBolt(t, dir)
	c := s.connect(t)
	// Each out-of-line value costs at least its bytes in props.bin (a packed
	// chain keeps only its remainder in a shared run, storage format §10.5,
	// task 3524): values of one page and more, more of them than one growth
	// chunk holds, force props.bin to grow.
	big := strings.Repeat("c", pagefile.PageSize)
	nodes := pagefile.FileGrowthBytes/len(big) + 16
	query := "UNWIND range(1, $n) AS i CREATE (:Bulk {i: i, big: $big})"
	params := map[string]any{"n": int64(nodes), "big": big}

	s.fs.setDiskFull(true)
	c.sendRequest(t, &proto.Run{Query: query, Parameters: params, Extra: map[string]any{}})
	c.recvSuccess(t) // an autocommit write executes during the drain, not at RUN
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	checkFailure(t, c.recvRawFailure(t), failureWant{code: "Neo.TransientError.Request.ResourceExhaustion", transient: true})
	if s.fs.faulted() == 0 {
		t.Fatal("props.bin was never extended: the statement did not reach the injected disk-full")
	}
	s.fs.setDiskFull(false)

	c.sendRequest(t, &proto.Reset{})
	c.recvSuccess(t)
	count := func() int64 {
		c.run(t, "MATCH (n:Bulk) RETURN count(n) AS c", nil)
		recs, _ := c.pullAll(t)
		return recs[0][0].(int64)
	}
	if got := count(); got != 0 {
		t.Fatalf("after the failed statement %d :Bulk nodes are visible, want 0 (atomicity)", got)
	}
	c.run(t, query, params)
	c.pullAll(t)
	if got := count(); got != int64(nodes) {
		t.Fatalf("retry with space available: %d :Bulk nodes, want %d", got, nodes)
	}
}

// TestPagedSessionReadsOwnWrite_3490 is the regression test of a defect found
// by TestPagedDiskFull_ResourceExhaustion_3490: on a paged store, the first
// statement a Bolt session ran after a committed write of its own blocked
// forever, because lpg.Session waited on the store-backed graph's in-memory
// clock, which paged commits never advance, instead of the paged frontier
// (graph/lpg/session.go await). Each case writes and then reads in the same
// session, once for an autocommit write and once for an explicit transaction.
func TestPagedSessionReadsOwnWrite_3490(t *testing.T) {
	t.Parallel()
	dir := seedPagedStore(t)
	s := openPagedBolt(t, dir)
	for _, tc := range []struct {
		name     string
		label    string
		explicit bool
	}{
		{name: "autocommit", label: "OwnAuto"},
		{name: "explicit transaction", label: "OwnExplicit", explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.connect(t)
			// A hang is the defect: fail within seconds, not at the 10 s default.
			if err := c.conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if tc.explicit {
				c.begin(t)
			}
			c.run(t, "CREATE (:"+tc.label+")", nil)
			c.pullAll(t)
			if tc.explicit {
				c.commit(t)
			}
			c.run(t, "MATCH (n:"+tc.label+") RETURN count(n) AS c", nil)
			recs, _ := c.pullAll(t)
			if len(recs) != 1 || recs[0][0] != int64(1) {
				t.Fatalf("the session does not read its own write: %v", recs)
			}
		})
	}
}
