// Package codec defines how GoGraph turns node keys of type N and edge
// weights of type W into bytes and back: the [Codec] and [WeightCodec]
// interfaces, the [ErrDecode] sentinel, and the built-in codecs for the
// common key and weight types.
//
// # Responsibility
//
// The package owns the byte encodings of keys and weights and nothing
// else. It does not decide where the bytes are stored, does not frame
// them, and does not validate them beyond what decoding requires. It
// imports only the standard library, so every storage, index, and
// transaction package can depend on it without an import cycle.
//
// # Storage format
//
// The encodings are part of the on-disk storage format: they are written
// to the write-ahead log, to node and relationship records, and to index
// keys. Changing the byte layout of a built-in codec makes existing stores
// unreadable, so the layouts documented on each constructor are fixed.
//
// # Concurrency
//
// Every built-in codec is a stateless empty struct, so a value is cheap to
// copy and safe for concurrent use by any number of goroutines. A codec
// built by [BinaryMarshaler] or [BinaryMarshalerWeight] is equally
// stateless; it is safe for concurrent use as long as the user type's
// MarshalBinary and UnmarshalBinary methods are, since it calls them on a
// private copy of the value.
package codec
