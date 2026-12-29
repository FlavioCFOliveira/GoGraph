package server_test

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestBookmarks_4148: a bookmark of the store is taken, also after the store was opened again; one of a
// commit that the store does not have fails the request; one of another store is passed over, and the
// log says so.
func TestBookmarks_4148(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "store")
	open := func() (*store.Opened[string, float64], *cypher.Engine) {
		o, err := store.Open(dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})
		if err != nil {
			t.Fatal(err)
		}
		return o, cypher.NewEngineWithOpened(o)
	}
	var kept string
	for _, again := range []bool{false, true} {
		o, eng := open()
		log := &logText{}
		addr := startTestServerWithEngine(t, eng, server.Options{Logger: slog.New(slog.NewTextHandler(log, nil))})
		c := openReady(t, addr, 5, 4)
		// ask sends BEGIN and an autocommit RUN with the bookmark and returns the codes of the refusals.
		ask := func(bookmark string) (codes []string) {
			t.Helper()
			extra := map[string]packstream.Value{"bookmarks": []packstream.Value{bookmark}}
			for _, m := range []any{&proto.Begin{Extra: extra}, &proto.Run{Query: "RETURN 1 AS x", Parameters: map[string]packstream.Value{}, Extra: extra}} {
				c.sendRequest(t, m)
				if f, ok := c.recvResponse(t).(*proto.Failure); ok {
					codes = append(codes, f.Code)
				}
				c.sendRequest(t, &proto.Reset{})
				c.recvSuccess(t)
			}
			return codes
		}
		if again {
			if codes := ask(kept); codes != nil {
				t.Errorf("the bookmark of before the store was opened again: %v", codes)
			}
		}
		c.begin(t)
		c.run(t, "CREATE (:B)", nil)
		c.pullAll(t)
		c.sendRequest(t, &proto.Commit{})
		committed, _ := c.recvSuccess(t).Metadata["bookmark"].(string)
		c.run(t, "CREATE (:B)", nil)
		_, end := c.pullAll(t)
		kept, _ = end.Metadata["bookmark"].(string)
		for _, b := range []string{committed, kept} {
			if codes := ask(b); codes != nil {
				t.Errorf("the bookmark %s of this store: %v", b, codes)
			}
		}
		parts := strings.Split(kept, ":")
		if len(parts) != 4 {
			t.Fatalf("the bookmark %q has %d parts, want 4", kept, len(parts))
		}
		if log.has("bookmarks of another store") {
			t.Error("the log speaks of another store")
		}
		if codes := ask(parts[0] + ":" + parts[1] + ":" + parts[2] + ":00000000ffffffff"); len(codes) != 2 ||
			codes[0] != "Neo.TransientError.Transaction.BookmarkTimeout" || codes[1] != codes[0] {
			t.Errorf("a bookmark of a commit that is not there: %v", codes)
		}
		for _, b := range []string{parts[0] + ":" + parts[1] + ":0123456789abcdef:00000000ffffffff", "FB:k00000001", "x"} {
			if codes := ask(b); codes != nil {
				t.Errorf("the bookmark %q of another store: %v", b, codes)
			}
		}
		if !log.has("bookmarks of another store") {
			t.Error("the log does not speak of another store")
		}
		c.close(t)
		if err := o.Close(); err != nil {
			t.Error(err)
		}
	}
}
