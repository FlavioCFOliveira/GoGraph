package server

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
)

// bookmarkSeq is the bookmark numbering of one Server (rmp #3772): each Server
// owns one and hands it to every session it creates, so two Servers in one
// process never perturb each other's numbering. The counter starts at 0, so
// the first bookmark begins with "FB:k00000001".
//
// bookmarkSeq is safe for concurrent use.
type bookmarkSeq struct {
	n atomic.Uint64
}

// next returns the sequence's next bookmark: "FB:kXXXXXXXX", where XXXXXXXX is
// the counter as a zero-padded 8-digit hexadecimal value.
func (q *bookmarkSeq) next() string {
	return formatBookmark(q.n.Add(1))
}

// storePosition is an instant in the history of one store. A bookmark carries it behind its number:
// "FB:k0000002a:<lineage>:<instant>", both 16 hexadecimal digits (rmp #4148).
//
// No commit is acknowledged before every new snapshot holds it, so a bookmark of this store is
// satisfied when it arrives. The position tells the two others:
//
//   - the instant is above every commit of the store: the store has lost commits that a client was
//     told of. The request fails with BookmarkTimeout, the code of Neo4j for a bookmark that the
//     database does not reach. Neo4j waits 30 s for its cluster first; here nothing would come;
//   - the lineage is that of another store, or the bookmark is of another form: it says nothing
//     about this store. It is passed over, as Neo4j does with a bookmark of another database
//     (TransactionBookmarkManagerImpl.getBookmarkForLocal, 5.26.0), because a session may use
//     several, and the log has a WARN. A backup that was put back has a lineage of its own.
type storePosition struct{ lineage, instant uint64 }

// String returns the part of a bookmark that holds p.
func (p storePosition) String() string { return fmt.Sprintf(":%016x:%016x", p.lineage, p.instant) }

// positionOf returns the position in bookmark b; ok is false when it has none.
func positionOf(b string) (p storePosition, ok bool) {
	parts := strings.Split(b, ":")
	if len(parts) != 4 || parts[0] != "FB" {
		return p, false
	}
	lineage, err1 := strconv.ParseUint(parts[2], 16, 64)
	instant, err2 := strconv.ParseUint(parts[3], 16, 64)
	return storePosition{lineage, instant}, err1 == nil && err2 == nil
}

// nextBookmark mints the bookmark of the work that ends now.
func (s *Session) nextBookmark() string {
	return s.bookmarks.next() + storePosition{s.lineage, s.eng.LastAcknowledged()}.String()
}

// checkBookmarks looks at the bookmarks of a RUN or BEGIN and returns the FAILURE of the request
// when this store cannot satisfy one of them. See [storePosition].
func (s *Session) checkBookmarks(extra map[string]packstream.Value) []any {
	foreign := 0
	for _, b := range ExtractBookmarks(extra) {
		switch p, ok := positionOf(b); {
		case !ok || p.lineage != s.lineage:
			foreign++
		case p.instant > s.eng.LastAcknowledged():
			return s.failWith("Neo.TransientError.Transaction.BookmarkTimeout",
				"the bookmark is of a commit that this store does not have")
		}
	}
	if foreign > 0 {
		s.events.write(recordBookmark, slog.LevelWarn, "bolt: bookmarks of another store passed over", nil,
			slog.String("session", s.id), slog.Int("bookmarks", foreign))
	}
	return nil
}

func formatBookmark(n uint64) string {
	return fmt.Sprintf("FB:k%08x", n)
}

// ExtractBookmarks returns the bookmark list from RUN/BEGIN extra metadata.
// It reads the "bookmarks" key, which may be a []packstream.Value of strings.
// Returns nil (not an error) when the key is absent or the value is not a list.
func ExtractBookmarks(extra map[string]packstream.Value) []string {
	v, ok := extra["bookmarks"]
	if !ok || v == nil {
		return nil
	}
	list, ok := v.([]packstream.Value)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, elem := range list {
		if s, ok := elem.(string); ok {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
