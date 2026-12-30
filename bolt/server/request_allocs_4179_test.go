//go:build !race && !gograph_invariants

package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Not built with the race detector or the invariants: their pools drop what they are given,
// and the count is of a production build.

// requestAllocs is the most that one round trip of RETURN 1 may allocate, from the two raw
// messages to the three encoded replies. The code before rmp #4179 took 70, this one 55.
const requestAllocs = 57

// TestRequestAllocations_4179 runs RETURN 1 as a driver sends it, with the bookmark of the
// statement before, through decoding, the session and encoding, and counts the allocations.
// Not parallel: AllocsPerRun counts those of the whole process.
func TestRequestAllocations_4179(t *testing.T) {
	testfw.Begin(t)
	eng := newTestEngine(t)
	s := newSession(eng, NoAuthHandler{}, "")
	s.setBoltVersion(proto.Version{Major: 5, Minor: 8})
	cw := proto.NewChunkedWriter(io.Discard)
	cw.SetAutoFlush(false)
	rb, dec := newRespBuf(), newReqDecoder()
	var records [][]packstream.Value
	s.setRecordSink(func(rec *proto.Record) error {
		records = append(records[:0], append([]packstream.Value(nil), rec.Data...))
		return sendResponse(cw, rb, rec)
	})
	defer s.Close()
	raw := func(m any) []byte {
		var b bytes.Buffer
		enc := packstream.NewEncoder(&b)
		if err := proto.EncodeRequest(enc, m); err != nil {
			t.Fatal(err)
		}
		if err := enc.Flush(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	handle := func(b []byte) *proto.Success {
		msg, err := dec.decodeRequestBudgeted(b, nil)
		if err != nil {
			t.Fatal(err)
		}
		replies, err := s.HandleMessage(context.Background(), msg)
		if err != nil {
			t.Fatal(err)
		}
		var last *proto.Success
		for _, m := range replies {
			success, ok := m.(*proto.Success)
			if !ok {
				t.Fatalf("%T answered with %#v", msg, m)
			}
			last = success
			if err := sendResponse(cw, rb, m); err != nil {
				t.Fatal(err)
			}
		}
		return last
	}
	handle(raw(&proto.Hello{Extra: map[string]packstream.Value{"user_agent": "test/1", "scheme": "none"}}))
	if s.state != StateReady {
		handle(raw(&proto.Logon{Auth: map[string]packstream.Value{"scheme": "none"}}))
	}
	pull := raw(&proto.Pull{N: 1000, QID: -1})
	run := func(bookmarks ...packstream.Value) []byte {
		return raw(&proto.Run{Query: "RETURN 1 AS x", Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{"mode": "r", "bookmarks": bookmarks}})
	}
	next := run()
	var end *proto.Success
	for range 3 {
		handle(next)
		end = handle(pull)
		next = run(end.Metadata["bookmark"])
	}
	if want := [][]packstream.Value{{int64(1)}}; len(records) != 1 || fmt.Sprint(records) != fmt.Sprint(want) {
		t.Fatalf("records %v, want %v", records, want)
	}
	if want := []packstream.Value{map[string]packstream.Value{"gql_status": "00000", "status_description": "note: successful completion"}}; !reflect.DeepEqual(end.Metadata["statuses"], want) {
		t.Fatalf("statuses %v, want %v", end.Metadata["statuses"], want)
	}
	got := testing.AllocsPerRun(200, func() {
		handle(next)
		handle(pull)
	})
	t.Logf("%.0f allocations for one request", got)
	if got > requestAllocs {
		t.Errorf("one request allocates %.0f times, want at most %d", got, requestAllocs)
	}
}
