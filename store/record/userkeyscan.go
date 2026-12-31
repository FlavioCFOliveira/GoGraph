package record

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

func init() {
	readseam.Register(readseam.UserKeyScan, func(ctx context.Context, u *UserKeys[string]) readseam.KeyScan { return u.scan(ctx) })
}

// userKeyScan answers [UserKeys.KeyOf] for ids asked in ascending order, as a scan of the nodes
// asks for them: it walks KEY_BY_ID, which is in that order, with one cursor beside the scan,
// where KeyOf descends the tree for each id (rmp #4234).
//
// The entry of a node that the caller's snapshot sees was in the tree before the snapshot and
// stays as long as the snapshot is registered, so the cursor meets it. An id the cursor does not
// find, or one below the last, is looked up in the tree before it counts as having no key.
//
// A userKeyScan is owned by one goroutine. The caller must call [userKeyScan.Close].
type userKeyScan[N comparable] struct {
	u    *UserKeys[N]
	ctx  context.Context //nolint:containedctx // a scan is a scoped iteration bound to its caller's context
	cur  *btree.Cursor   // nil before the first id
	id   uint64          // of the entry the cursor is on, while more is set
	more bool
	// descents counts the descents of the tree that the scan asked for.
	descents int
}

// scan starts a scan of the user keys. As for [UserKeys.KeyOf], the caller asks only for ids that
// its snapshot sees.
func (u *UserKeys[N]) scan(ctx context.Context) *userKeyScan[N] {
	return &userKeyScan[N]{u: u, ctx: ctx}
}

// Has reports whether node id has a key, without decoding it.
func (k *userKeyScan[N]) Has(id uint64) (bool, error) {
	e, found, err := k.entry(id)
	if err != nil || found {
		return found && e.form != keyByIDCursor, err
	}
	s := k.u.s
	sc := s.scratch()
	defer s.bufs.Put(sc)
	k.descents++
	e, err = s.readKeyByID(k.ctx, id, sc)
	return err == nil && (e.form == keyByIDInline || e.form == keyByIDChain), err
}

// KeyOf is [UserKeys.KeyOf].
func (k *userKeyScan[N]) KeyOf(id uint64) (N, bool, error) {
	var zero N
	e, found, err := k.entry(id)
	if err != nil {
		return zero, false, err
	}
	if !found {
		k.descents++
		return k.u.KeyOf(k.ctx, id)
	}
	if e.form == keyByIDInline {
		key, err := k.u.decode(e.inline)
		return key, err == nil, err
	}
	b, ok := k.u.bufs.Get().(*userKeyBuf)
	if !ok {
		b = new(userKeyBuf)
	}
	defer k.u.put(b)
	enc, found, err := k.u.s.entryKey(k.ctx, &e, id, b.b[:0])
	b.b = enc[:0]
	if err != nil || !found {
		return zero, false, err
	}
	key, err := k.u.decode(enc)
	return key, err == nil, err
}

// Close ends the scan and returns the number of descents of the tree that it asked for. A scan
// that is used after it starts again.
func (k *userKeyScan[N]) Close() (descents int) {
	if k.cur != nil {
		k.cur.Close()
		k.cur, k.more = nil, false
	}
	descents, k.descents = k.descents, 0
	return descents
}

// entry moves the cursor to the entry of id and returns it, or found false when the cursor
// passes the place of id without it. An inline key is valid until the next call.
func (k *userKeyScan[N]) entry(id uint64) (e keyByIDEntry, found bool, err error) {
	if k.cur == nil {
		lo := keyByIDKey(id)
		k.descents++
		k.cur = k.u.s.byID.Seek(k.ctx, lo[:], nil)
		if err := k.next(); err != nil {
			return e, false, err
		}
	}
	for k.more && k.id < id {
		if err := k.next(); err != nil {
			return e, false, err
		}
	}
	if !k.more || k.id != id {
		return e, false, nil
	}
	e, err = decodeKeyByIDValue(k.cur.Value(), k.cur.Flags())
	return e, err == nil, err
}

// next moves the cursor to the next entry.
func (k *userKeyScan[N]) next() error {
	if k.more = k.cur.Next(); !k.more {
		return k.cur.Err()
	}
	key := k.cur.Key()
	if len(key) != keyByIDKeyBytes {
		return corrupt("KEY_BY_ID key has the wrong length")
	}
	k.id = binary.BigEndian.Uint64(key)
	return nil
}

// decode decodes the user key enc, all of it.
func (u *UserKeys[N]) decode(enc []byte) (N, error) {
	var zero N
	key, rest, err := u.codec.Decode(enc)
	if err != nil {
		return zero, fmt.Errorf("%w: KEY_BY_ID key does not decode: %w", ErrCorrupt, err)
	}
	if len(rest) != 0 {
		return zero, corrupt("KEY_BY_ID key has bytes after the codec's value")
	}
	return key, nil
}
