package server

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The tests of this file count what the server does around a statement (rmp #4179): work that
// a request does not need must not come back, and what stands in its place gives the same bytes.

// TestReadDeadline_4179: with no idle bound the reader sets one deadline, the clearing of what
// the handshake left, however many messages come; a stall bound armed inside a message is still
// cleared before the next one is awaited.
func TestReadDeadline_4179(t *testing.T) {
	r := testfw.Begin(t).Rand()
	var wire bytes.Buffer
	cw := proto.NewChunkedWriter(&wire)
	small := 5 + r.IntN(20)
	for range small {
		if err := cw.WriteMessage([]byte{0xB0, proto.TagReset}); err != nil {
			t.Fatal(err)
		}
	}
	if err := cw.WriteMessage(make([]byte, 9000)); err != nil { // over the read buffer: read in parts
		t.Fatal(err)
	}
	conn := newDeadlineRecorderConn(wire.Bytes())
	mr := &messageReader{conn: conn, stall: time.Minute}
	mr.cr = proto.NewChunkedReaderWithLimit(bufio.NewReader(mr), 1<<20)
	read := func() {
		t.Helper()
		if err := mr.startMessage(0); err != nil {
			t.Fatal(err)
		}
		if _, err := mr.cr.ReadMessage(); err != nil {
			t.Fatal(err)
		}
	}
	for range small {
		read()
	}
	if got := conn.readerDeadlines(); len(got) != 1 || !got[0].IsZero() {
		t.Fatalf("%d messages set the read deadlines %v, want the zero one once", small, got)
	}
	read()
	got := conn.readerDeadlines()
	if len(got) < 2 || got[len(got)-1].IsZero() {
		t.Fatalf("no stall bound inside the long message: %v", got)
	}
	if err := mr.startMessage(0); err != nil {
		t.Fatal(err)
	}
	if got := conn.readerDeadlines(); !got[len(got)-1].IsZero() {
		t.Fatalf("the stall bound of the message before is still armed: %v", got)
	}
	if err := mr.startMessage(time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := conn.readerDeadlines(); got[len(got)-1].IsZero() {
		t.Fatal("an idle bound was not armed")
	}
}

// TestBookmarkText_4179 compares the bookmarks with the formats they are defined by, and reads
// each back as the split of its text does.
func TestBookmarkText_4179(t *testing.T) {
	r := testfw.Begin(t).Rand()
	values := make([]uint64, 50, 57)
	for i := range values {
		values[i] = r.Uint64() >> r.IntN(64)
	}
	values = append(values, 0, 1, 0xf, 0x10, 0xffffffff, 1<<32, 1<<64-1)
	split := func(b string) (p storePosition, ok bool) {
		parts := strings.Split(b, ":")
		if len(parts) != 4 || parts[0] != "FB" {
			return p, false
		}
		lineage, err1 := strconv.ParseUint(parts[2], 16, 64)
		instant, err2 := strconv.ParseUint(parts[3], 16, 64)
		return storePosition{lineage, instant}, err1 == nil && err2 == nil
	}
	for _, n := range values {
		p := storePosition{values[r.IntN(len(values))], values[r.IntN(len(values))]}
		want := fmt.Sprintf("FB:k%08x:%016x:%016x", n, p.lineage, p.instant)
		if got := mintBookmark(n, p); got != want {
			t.Fatalf("bookmark %q, want %q", got, want)
		}
		if got, ok := positionOf(want); !ok || got != p {
			t.Fatalf("%q read as %v, %t", want, got, ok)
		}
	}
	for _, b := range []string{"", ":", "FB:", "FB:k1", "FB:k1:2", "FB:k1:2:3", "FB:k1:2:3:4", "FB::2:3", "FB:k1::", "XB:k1:2:3", "FB:k1:x:3", "FB:k1:2:-3", "FB:k1:2:12345678901234567"} {
		wantP, wantOK := split(b)
		if p, ok := positionOf(b); ok != wantOK || ok && p != wantP {
			t.Errorf("%q: %v, %t, want %v, %t", b, p, ok, wantP, wantOK)
		}
	}
}

// TestShowDefaultDatabaseText_4179 compares the test of the text with the words of the whole.
func TestShowDefaultDatabaseText_4179(t *testing.T) {
	testfw.Begin(t)
	for _, q := range []string{
		"SHOW DEFAULT DATABASE", " show\n default\tDatabase ; ", "SHOW DEFAULT DATABASE;", "SHOW DEFAULT DATABASE;;",
		"SHOW DEFAULT DATABASE YIELD *", "SHOW DEFAULT", "SHOW", "", ";", "RETURN 1", "SHOW DATABASE DEFAULT",
		"SHOW DEFAULT DATABASES", strings.Repeat(" ", 65) + "SHOW DEFAULT DATABASE",
	} {
		words := strings.Fields(strings.TrimSuffix(strings.TrimSpace(q), ";"))
		want := len(q) <= 64 && len(words) == 3 && strings.EqualFold(words[0], "SHOW") &&
			strings.EqualFold(words[1], "DEFAULT") && strings.EqualFold(words[2], "DATABASE")
		if got := isShowDefaultDatabase(q); got != want {
			t.Errorf("%q: %t, want %t", q, got, want)
		}
	}
}
