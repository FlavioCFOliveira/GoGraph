// Package kernelconf is the conformance suite of the store/kernel read
// cursors, the Go form of the Apache Lucene test framework's base test cases
// with AssertingLeafReader: the paged store proves its cursors honour their
// contracts by calling [Run] from store/kernel/conform_test.go.
//
// # Responsibility and boundaries
//
// Run drives a randomised workload (internal/testfw/randgen) into a store
// opened by internal/testfw/storetest with its reference model
// (internal/testfw/model), pins a read snapshot after every committed chunk,
// and, once later writes have committed, checks each pinned snapshot against
// the model version it was taken at:
//
//   - model.AssertEqual over the whole read surface (NodeCursor and RelCursor
//     scans and point reads, PropertyCursor, LabelScanCursor, equality seeks,
//     the count store);
//   - NodeCursor and RelCursor scans of id sub-ranges, half of whose bounds lie
//     beside a live id, and NodeCursor.Single of absent ids;
//   - RelTraversalCursor ExpandAll per direction (Outgoing, Incoming, Both)
//     and per type set (all, each single type, a random subset, an unknown
//     type), and ExpandInto per neighbour, in the documented kernel order
//     (type, direction segment, neighbour, relationship id);
//   - LabelScanCursor scans of id sub-ranges drawn the same way, for each label,
//     each type and each set of labels;
//   - IndexSeekCursor numeric and string range seeks and string prefix seeks
//     (a range [p, succ(p)): the kernel has no prefix seek of its own)
//     against a brute-force evaluation of the model;
//   - CountCursor node counts per label and relationship counts per
//     (start label, type, end label) against a recount of the model.
//
// Because every check runs after later commits, it also proves that writes
// committed after a snapshot are invisible to its cursors.
//
// The misuse rows check the cursor state machine of store/kernel/invariants.go:
// under the gograph_invariants build tag an accessor of an unpositioned,
// exhausted or closed cursor and a second Close panic with
// "kernel: <Cursor>.<Method> in state <State>", and bytes lent by
// RelCursor.Weight and PropertyCursor.Text read 0xA5 once the cursor moved;
// without the tag the same calls keep their documented answers (zero values,
// ErrNoPosition, an idempotent Close).
//
// kernelconf does not open stores: the caller's factory does.
//
// # Concurrency contract
//
// Run must be called on the test goroutine; its rows run serially as
// subtests, and every cursor is used by the subtest's goroutine only.
package kernelconf
