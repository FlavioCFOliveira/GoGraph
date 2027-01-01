// Package pagefile owns the byte-level contract shared by every page of the
// paged storage engine and the filesystem seam its data files are reached
// through.
//
// # Responsibility
//
// The package implements, exactly as docs/storage-format-v1.md fixes them:
//
//   - the format constants every page codec builds on ([PageSize],
//     [PageHeaderBytes], [PageFormatVersion]), the data-file kinds
//     ([FileKind], §3.1) and the page types ([PageType], §4.2);
//   - the 32-byte common page header ([PageHeader], §4.1), in byte form
//     ([DecodeHeader], [EncodeHeader]) and in the aligned-word form read by
//     optimistic sections ([HeaderFromWords], [PageHeader.Words]);
//   - the page checksum ([ComputeCRC], [SetCRC], [VerifyCRC], §4.3) with the
//     all-zero page rule (§1.8, [IsZeroPage]);
//   - the generic structural validation run when a frame is filled from disk
//     ([PageHeader.Validate], §4.4);
//   - overflow-safe, bounds-checked field accessors for page-body decoders
//     ([U8], [U16], [U32], [U64], [Bytes] and their Put counterparts,
//     §1.4 rule 2);
//   - the data-file filesystem seam ([File], [FS], [IOMode]) and its
//     production implementation over the os package ([OSFS]).
//
// # Boundaries
//
// The package does not own record, B+tree, undo, space-map or meta-page
// layouts (their codecs check the type-specific invariants §4.4 delegates to
// §6–§13), the creation and opening of the six data files, page I/O, caching,
// latching, or the WAL. It never decides when a CRC is computed or verified:
// callers compute it on a stable image after the page LSN is set and verify it
// only when a frame is filled under its exclusive latch, never inside an
// optimistic section (3392 R8).
//
// # Decoder rules
//
// Every decoder here follows §1.4: each field is loaded once, every offset is
// checked overflow-safely before use, no value read from a page sizes an
// allocation, loops are bounded by constants, and a failed check returns a
// typed corruption error ([ErrCorrupt]) rather than relying on a runtime
// bounds check.
package pagefile
