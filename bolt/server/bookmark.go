package server

import (
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
)

// bookmarkSeq is the bookmark numbering of one Server (rmp #3772): each Server
// owns one and hands it to every session it creates, so two Servers in one
// process never perturb each other's numbering. The counter starts at 0, so
// the first bookmark is "FB:k00000001". A bookmark names work committed on
// its own Server; incoming bookmarks are logged and otherwise ignored (single
// host), so a bookmark issued by another Server is never interpreted.
//
// bookmarkSeq is safe for concurrent use.
type bookmarkSeq struct {
	n atomic.Uint64
}

// next returns the sequence's next bookmark, in the format of [NextBookmark].
func (q *bookmarkSeq) next() string {
	return formatBookmark(q.n.Add(1))
}

func formatBookmark(n uint64) string {
	return fmt.Sprintf("FB:k%08x", n)
}

// bookmarkCounter backs [NextBookmark] only. No Server uses it since rmp #3772:
// each Server numbers its bookmarks with its own sequence.
var bookmarkCounter atomic.Uint64

// NextBookmark generates a new bookmark string from a process-wide counter.
// The format is "FB:kXXXXXXXX" where XXXXXXXX is a monotonically increasing
// counter expressed as a zero-padded 8-digit hexadecimal value. A [Server]
// does not use it: since rmp #3772 every Server numbers its own bookmarks in
// this format, from 1.
//
// NextBookmark is safe for concurrent use.
func NextBookmark() string {
	return formatBookmark(bookmarkCounter.Add(1))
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
