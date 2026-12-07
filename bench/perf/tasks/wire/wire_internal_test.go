package wire

import (
	"bytes"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
)

// TestCorpusRoundTrip checks the digest the codec tasks verify with: every
// corpus value digests equally after encode and decode, and a changed value
// does not.
func TestCorpusRoundTrip(t *testing.T) {
	t.Parallel()
	vals := Corpus(7, 300)
	want, err := digestAll(vals)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := encodeAll(packstream.NewEncoder(&buf), vals); err != nil {
		t.Fatal(err)
	}
	out := make([]packstream.Value, len(vals))
	if err := decodeAll(buf.Bytes(), out); err != nil {
		t.Fatal(err)
	}
	if err := checkDecoded(out, want); err != nil {
		t.Fatal(err)
	}
	out[17] = "changed"
	if err := checkDecoded(out, want); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a changed value verified: %v", err)
	}
	tags := map[byte]bool{}
	for _, v := range vals {
		if s, ok := v.(packstream.Struct); ok {
			tags[s.Tag] = true
		}
	}
	for _, tag := range []byte{tagNode, tagRelationship, tagPath, tagDate, tagTime, tagLocalTime, tagLocalDateTime, tagDateTime, tagDuration} {
		if !tags[tag] {
			t.Fatalf("corpus lacks structure tag 0x%02X", tag)
		}
	}
}

// TestMessagesRoundTrip checks the framing verification: a multi-chunk
// stream dechunks to the originals, and a corrupted message is caught.
func TestMessagesRoundTrip(t *testing.T) {
	t.Parallel()
	msgs := [][]byte{[]byte("a"), bytes.Repeat([]byte{7}, 150_000), []byte("z")}
	var buf bytes.Buffer
	if err := encodeChunks(&buf, msgs); err != nil {
		t.Fatal(err)
	}
	got := make([][]byte, len(msgs))
	if err := dechunk(buf.Bytes(), got); err != nil {
		t.Fatal(err)
	}
	if err := checkMessages(got, msgs); err != nil {
		t.Fatal(err)
	}
	got[1][100] = 8
	if err := checkMessages(got, msgs); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a corrupted message verified: %v", err)
	}
}
