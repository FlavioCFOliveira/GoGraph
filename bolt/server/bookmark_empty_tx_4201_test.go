package server_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestBookmarkOfAnEmptyTransaction_4201: a statement that sets the value that is already there ends
// without a COMMIT record. Its bookmark is still as new as the commit that it read, and a session that
// begins with it sees that commit, at once. One session makes the commit, a second one the statement
// without a change, a third one begins with the bookmark.
func TestBookmarkOfAnEmptyTransaction_4201(t *testing.T) {
	env := testfw.Begin(t)
	o, err := store.Open(filepath.Join(env.TempDir(), "store"), store.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		t.Fatal(err)
	}
	addr := startTestServerWithEngine(t, cypher.NewEngineWithOpened(o), server.Options{})
	defer func() {
		if err := o.Close(); err != nil {
			t.Error(err)
		}
	}()
	writer, idle := openReady(t, addr, 5, 4), openReady(t, addr, 5, 4)
	defer writer.close(t)
	defer idle.close(t)

	// write runs q as an autocommit statement or in a transaction, and returns its bookmark.
	write := func(c *boltTestClient, explicit bool, q string) string {
		t.Helper()
		if explicit {
			c.begin(t)
		}
		c.run(t, q, nil)
		_, end := c.pullAll(t)
		if explicit {
			c.sendRequest(t, &proto.Commit{})
			end = c.recvSuccess(t)
		}
		b, _ := end.Metadata["bookmark"].(string)
		return b
	}
	// instant is the last part of a bookmark, 16 hexadecimal digits: it compares as text.
	instant := func(b string) string {
		t.Helper()
		parts := strings.Split(b, ":")
		if len(parts) != 4 || len(parts[3]) != 16 {
			t.Fatalf("the bookmark %q has no instant", b)
		}
		return parts[3]
	}

	write(writer, false, "CREATE (:E {v: 0})")
	for i, explicit := range []bool{false, true} {
		v := i + 1
		made := write(writer, explicit, fmt.Sprintf("MATCH (n:E) SET n.v = %d", v))
		empty := write(idle, explicit, fmt.Sprintf("MATCH (n:E) SET n.v = %d", v))
		if instant(empty) < instant(made) {
			t.Errorf("explicit %v: the bookmark %s of the statement without a change is older than %s, which it read", explicit, empty, made)
		}
		if instant(empty) > instant(made) {
			t.Errorf("explicit %v: the bookmark %s is newer than %s: the statement was a commit and tests nothing", explicit, empty, made)
		}

		// Each way to begin with a bookmark, in a session of its own.
		extra := map[string]packstream.Value{"bookmarks": []packstream.Value{empty}}
		for _, begin := range []bool{false, true} {
			c := openReady(t, addr, 5, 4)
			start := time.Now()
			run := &proto.Run{Query: "MATCH (n:E) RETURN n.v AS v", Parameters: map[string]packstream.Value{}, Extra: extra}
			if begin {
				c.sendRequest(t, &proto.Begin{Extra: extra})
				c.recvSuccess(t) // a FAILURE ends the test here
				run.Extra = map[string]packstream.Value{}
			}
			c.sendRequest(t, run)
			c.recvSuccess(t)
			rows, _ := c.pullAll(t)
			if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != int64(v) {
				t.Errorf("explicit %v, BEGIN %v: the session with the bookmark reads %v, want %d", explicit, begin, rows, v)
			}
			// Nothing commits any more: a wait for a later instant would end only with a timeout.
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("explicit %v, BEGIN %v: the session with the bookmark waited %v", explicit, begin, d)
			}
			if begin {
				c.sendRequest(t, &proto.Commit{})
				c.recvSuccess(t)
			}
			c.close(t)
		}
	}
}
