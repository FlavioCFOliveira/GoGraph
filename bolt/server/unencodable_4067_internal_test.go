package server

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSendResponse_UnencodableLeavesTheWireClean: whatever the encoder refuses, no byte of
// the message reaches the connection, and the next message is whole (rmp #4067).
func TestSendResponse_UnencodableLeavesTheWireClean(t *testing.T) {
	testfw.Begin(t)
	var deep packstream.Value = "leaf"
	for range 200 {
		deep = []packstream.Value{deep}
	}
	long := strings.Repeat("x", 100<<10) // more than the encoder buffers
	for name, msg := range map[string]any{
		"record, too deep":         &proto.Record{Data: []packstream.Value{long, deep}},
		"record, unsupported type": &proto.Record{Data: []packstream.Value{long, struct{ a int }{1}}},
		"success, too deep":        &proto.Success{Metadata: map[string]packstream.Value{"plan": deep}},
	} {
		var wire bytes.Buffer
		cw, rb := proto.NewChunkedWriter(&wire), newRespBuf()
		var enc *encodeError
		if err := sendResponse(cw, rb, msg); !errors.As(err, &enc) {
			t.Errorf("%s: %v, want an encodeError", name, err)
		}
		if err := sendResponse(cw, rb, &proto.Success{}); err != nil {
			t.Fatal(err)
		}
		raw, err := proto.NewChunkedReader(&wire).ReadMessage()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(raw)))
		if _, ok := got.(*proto.Success); !ok || err != nil || wire.Len() != 0 {
			t.Errorf("%s: the next message is %T, %v, %d bytes behind it", name, got, err, wire.Len())
		}
	}
}

// TestUnencodable_Failure: an error of the encoder that is not the client's keeps its text
// from the client and fails the session; a session that is over stays over.
func TestUnencodable_Failure(t *testing.T) {
	testfw.Begin(t)
	for _, state := range []State{StateReady, StateDefunct} {
		sess := newSession(nil, NoAuthHandler{}, "")
		sess.state = state
		f := sess.unencodable(errors.New("packstream: unsupported value type secret.Type"))
		if f.Code != "Neo.DatabaseError.General.UnknownError" || strings.Contains(f.Message, "secret") {
			t.Errorf("FAILURE %q %q", f.Code, f.Message)
		}
		if want := map[State]State{StateReady: StateFailed, StateDefunct: StateDefunct}[state]; sess.state != want {
			t.Errorf("from %v: state %v, want %v", state, sess.state, want)
		}
	}
}
