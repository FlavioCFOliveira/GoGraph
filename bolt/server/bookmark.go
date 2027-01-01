package server

import (
	"log/slog"
	"math/bits"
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

// positionOf returns the position in bookmark b; ok is false when it has none.
func positionOf(b string) (p storePosition, ok bool) {
	rest, ok := strings.CutPrefix(b, "FB:")
	if !ok || strings.Count(rest, ":") != 2 {
		return p, false
	}
	_, rest, _ = strings.Cut(rest, ":") // the number
	first, second, _ := strings.Cut(rest, ":")
	lineage, err1 := strconv.ParseUint(first, 16, 64)
	instant, err2 := strconv.ParseUint(second, 16, 64)
	return storePosition{lineage, instant}, err1 == nil && err2 == nil
}

// nextBookmark mints the bookmark of the work that ends now. Every reply that ends a
// statement carries one, so it is written into one buffer (rmp #4179).
func (s *Session) nextBookmark() string {
	return mintBookmark(s.bookmarks.n.Add(1), storePosition{s.lineage, s.eng.LastAcknowledged()})
}

// mintBookmark returns the bookmark with number n and position p.
func mintBookmark(n uint64, p storePosition) string {
	var buf [64]byte
	b := appendBookmarkNumber(buf[:0], n)
	b = appendHex(append(b, ':'), p.lineage, 16)
	b = appendHex(append(b, ':'), p.instant, 16)
	return string(b)
}

// appendHex appends v in lower-case hexadecimal, with zeros in front up to width digits.
func appendHex(b []byte, v uint64, width int) []byte {
	for digits := max(1, (bits.Len64(v)+3)/4); digits < width; digits++ {
		b = append(b, '0')
	}
	return strconv.AppendUint(b, v, 16)
}

// checkBookmarks looks at the bookmarks of a RUN or BEGIN and returns the FAILURE of the request
// when this store cannot satisfy one of them. See [storePosition].
func (s *Session) checkBookmarks(extra map[string]packstream.Value) []any {
	list, _ := extra["bookmarks"].([]packstream.Value)
	foreign := 0
	for _, e := range list {
		b, isString := e.(string)
		if !isString {
			continue
		}
		if b != "" && b == s.bookmark {
			// This session minted it, of this store, at an instant that was acknowledged:
			// a driver sends back the bookmark of the statement before.
			continue
		}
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
	return string(appendBookmarkNumber(nil, n))
}

// appendBookmarkNumber appends what [formatBookmark] returns for n.
func appendBookmarkNumber(b []byte, n uint64) []byte { return appendHex(append(b, "FB:k"...), n, 8) }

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
