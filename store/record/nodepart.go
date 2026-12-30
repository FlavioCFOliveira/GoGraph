package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Partial reads of a node (rmp #4172, #4174, #4175).
//
// A reader names the part of the node body it wants, and only that is copied
// and parsed. A body in a dynamic run is copied in pieces: the page head, the
// run header, the body header and the labels first, and then, with the lengths
// the body header gives, the rest of the part. Every piece is validated against
// the page version of the first one ([frameIO.copyMore]), so all of them are
// one version of the run, as if one section had copied them. When the page has
// changed meanwhile, the whole body is copied in one section instead. That the
// run belongs to the slot is established afterwards, as for a whole read
// ([NodeStore.runTied], rmp #3940).

// nodePart is the part of a node body a read copies and parses.
type nodePart uint8

const (
	// partAll is the whole body.
	partAll nodePart = iota
	// partLabels is the label section.
	partLabels
	// partProps is the labels, the dense types and the property block.
	partProps
	// partAdj is the labels, the dense types and the adjacency section, or the
	// groups of some relationship types only.
	partAdj
)

// nodeSections holds the places of the sections of a node body (§8.3), as byte
// offsets in the body. Every offset is a multiple of 8 and within the body.
type nodeSections struct {
	denseOff, denseCount int
	propsOff, propBytes  int
	adjOff, groups       int
}

// sectionsOf returns the sections of a body of descriptor d whose first word is
// hdr. It fails with an error wrapping [ErrCorrupt] when a length exceeds its
// cap or a section before the adjacency leaves the d.BodyBytes bytes of the
// body.
func sectionsOf(d NodeDescriptor, hdr uint64) (nodeSections, error) {
	n := int(d.BodyBytes)
	propBytes := uint32(hdr) //nolint:gosec // G115: bits 0–31 by definition (§8.3)
	s := nodeSections{groups: int(hdr >> 32 & 0xFFFF), denseCount: int(hdr >> 48)}
	var err error
	if s.denseOff, err = labelPrefixBytes(d); err != nil {
		return nodeSections{}, err
	}
	switch {
	case d.Flags&BodyDenseAll != 0 && s.denseCount != 0:
		return nodeSections{}, corrupt("DENSE_ALL node lists dense types")
	case s.denseCount > MaxDenseTypes:
		return nodeSections{}, corrupt("dense type count above the cap")
	case d.Flags&BodyPropsChain != 0 && propBytes != ChainRefBytes:
		return nodeSections{}, corrupt("chained property block length is not a chain reference")
	case propBytes > PropBlockMaxBytes:
		return nodeSections{}, corrupt("property block beyond the body")
	}
	s.propBytes = int(propBytes)
	s.propsOff = s.denseOff + pad8(4*s.denseCount)
	if s.propsOff > n {
		return nodeSections{}, corrupt("id list beyond the body")
	}
	s.adjOff = s.propsOff + pad8(s.propBytes)
	if s.adjOff > n {
		return nodeSections{}, corrupt("property block beyond the body")
	}
	return s, nil
}

// parseNodePart validates part p of body, a whole node body of descriptor d,
// and stores its view in *v ([ParseNodeBody]). The rest of the body is not
// validated, and v holds nothing of it.
func parseNodePart(d NodeDescriptor, body []byte, entryBytes int, owner uint64, p nodePart, v *NodeBody) error {
	if len(body) != int(d.BodyBytes) || len(body) < NodeBodyHeaderBytes {
		return corrupt("node body length does not match its descriptor")
	}
	if p == partLabels {
		_, err := v.parseLabels(d, body)
		return err
	}
	sec, err := sectionsOf(d, binary.LittleEndian.Uint64(body))
	if err != nil {
		return err
	}
	if err := v.parseHead(d, body, &sec, p != partAdj); err != nil || p == partProps {
		return err
	}
	if v.adj, err = ParseAdjBlock(body[sec.adjOff:], sec.groups, entryBytes, owner); err != nil {
		return err
	}
	if len(v.denseTypes) > 0 && v.adj.typeIn(v.denseTypes) {
		return corrupt("relationship type both dense and inline")
	}
	return nil
}

// parseLabels resets v to the label section of body, a node body or a prefix
// that holds the section, and returns the offset after it.
func (b *NodeBody) parseLabels(d NodeDescriptor, body []byte) (int, error) {
	l, off, err := labelSection(d, body)
	if err != nil {
		return 0, err
	}
	*b = NodeBody{flags: d.Flags, labelCount: l.count, labels: l.ids, labelChain: l.chain}
	return off, nil
}

// parseHead resets v to the labels, the dense types and, when props is set,
// the property block of body, a node body or a prefix that holds them.
func (b *NodeBody) parseHead(d NodeDescriptor, body []byte, sec *nodeSections, props bool) error {
	off, err := b.parseLabels(d, body)
	if err != nil {
		return err
	}
	if b.denseTypes, _, err = idSection(body, off, sec.denseCount); err != nil || !props {
		return err
	}
	if d.Flags&BodyPropsChain != 0 {
		ref, err := DecodeChainRef(body[sec.propsOff:])
		if err != nil {
			return err
		}
		if ref.Total <= PropBlockMaxBytes {
			return corrupt("chained property block below the chaining threshold")
		}
		b.propsChain = ref
		return nil
	}
	end := sec.propsOff + sec.propBytes
	if !allZero(body[end:sec.adjOff]) {
		return corrupt("property block padding not zero")
	}
	b.props = body[sec.propsOff:end:end]
	return nil
}

// readPart reads part p of the body that slot sl of node id names in a dynamic
// run into buf, and stores its view in *v, which aliases buf; types restricts
// partAdj to the groups of those relationship types, none meaning every type.
// The run is validated as [NodeStore.Read] validates it, and the part as
// [ParseNodeBody] validates it. The page is faulted through ring r when r is not
// nil. readPart also returns the section the part was
// copied in, a failed check included, for [NodeStore.runTied].
func (s *NodeStore) readPart(ctx context.Context, r *pagecache.Ring, id uint64, sl *NodeSlot, p nodePart, types []uint32, buf *NodeBuffer, v *NodeBody) (copySection, error) {
	first, err := labelPrefixBytes(sl.Desc)
	if err != nil {
		return copySection{}, err
	}
	n := int(sl.Desc.BodyBytes)
	_, rc, err := s.readRun(ctx, r, id, sl.DynRef, n, first, buf)
	if err != nil {
		return rc, err
	}
	if same, err := s.restOfPart(rc, id, sl, p, types, buf, v); same || err != nil {
		return rc, err
	}
	// The page changed, or the first piece was copied under the shared latch,
	// which leaves no version to validate the next one against.
	if _, rc, err = s.readRun(ctx, r, id, sl.DynRef, n, n, buf); err != nil {
		return rc, err
	}
	return rc, parseNodePart(sl.Desc, buf.runBody(n), s.entryBytes, id, p, v)
}

// restOfPart copies what part p needs beyond the body header and the labels,
// which section rc copied into buf, and parses it into *v. It reports false
// when the page is no longer the version of rc: nothing it copied counts then.
func (s *NodeStore) restOfPart(rc copySection, id uint64, sl *NodeSlot, p nodePart, types []uint32, buf *NodeBuffer, v *NodeBody) (bool, error) {
	d := sl.Desc
	body := buf.run[DynRunHeaderBytes/8:] // the body's words, each at its place in the body
	hdr := body[0]
	first, err := labelPrefixBytes(d)
	if err != nil {
		return true, err
	}
	toLittleEndian(body[:first/8])
	if p == partLabels {
		_, err := v.parseLabels(d, bytesOfWords(body, first))
		return true, err
	}
	sec, err := sectionsOf(d, hdr)
	if err != nil {
		return true, err
	}
	_, unit, _ := runLocation(sl.DynRef) // readRun has checked it, and that the run fits the page
	base := runWord(unit) + DynRunHeaderBytes/8
	end := sec.adjOff
	if p == partAdj {
		end = sec.propsOff
	}
	if rest := body[first/8 : end/8]; len(rest) > 0 {
		if !s.io.copyMore(rc, base+first/8, rest) {
			return false, nil
		}
		toLittleEndian(rest)
	}
	if err := v.parseHead(d, bytesOfWords(body, end), &sec, p != partAdj); err != nil || p != partAdj {
		return true, err
	}
	return s.copyGroups(rc, id, base, int(d.BodyBytes), &sec, types, body, v)
}

// copyGroups copies the adjacency groups of the relationship types types, or
// every group when types is empty, of the body whose first word is word base of
// the page of section rc, and stores them in v.adj, one after the other. The
// header of every group is validated, those of other types included, and the
// entries of the groups it copies ([NodeStore.checkGroup]). body is the word
// buffer of the body and n its length in bytes. It reports false when the page
// is no longer the version of rc.
func (s *NodeStore) copyGroups(rc copySection, id uint64, base, n int, sec *nodeSections, types []uint32, body []uint64, v *NodeBody) (bool, error) {
	src, end := sec.adjOff/8, n/8
	if n%8 != 0 {
		return true, corrupt("adjacency section length does not match its groups")
	}
	all := len(types) == 0
	if all && src < end {
		if !s.io.copyMore(rc, base+src, body[src:end]) {
			return false, nil
		}
	}
	start, dst, kept := src, src, 0 // dst == src while every group is kept
	var prev uint32
	for gi := range sec.groups {
		if src >= end {
			return true, corrupt("adjacency group header beyond the body")
		}
		if !all && !s.io.copyMore(rc, base+src, body[dst:dst+1]) {
			return false, nil
		}
		g, err := groupHeaderFromWord(body[dst])
		if err != nil {
			return true, err
		}
		if err := g.checkNext(gi, prev, s.entryBytes); err != nil {
			return true, err
		}
		prev = g.Type
		words := g.Count() * s.entryBytes / 8
		if words > end-src-1 {
			return true, corrupt("adjacency group entries beyond the body")
		}
		if searchIDs(v.denseTypes, g.Type) {
			return true, corrupt("relationship type both dense and inline")
		}
		if all || slices.Contains(types, g.Type) {
			entries := body[dst+1 : dst+1+words]
			if !all && !s.io.copyMore(rc, base+src+1, entries) {
				return false, nil
			}
			toLittleEndian(body[dst : dst+1+words])
			grp := AdjGroup{hdr: g, b: bytesOfWords(entries, 8*words), entryBytes: s.entryBytes}
			if err := s.checkGroup(rc, base+src, grp, id); err != nil {
				return true, err
			}
			dst += 1 + words
			kept++
		}
		src += 1 + words
	}
	if src != end {
		return true, corrupt("adjacency section length does not match its groups")
	}
	v.adj = AdjBlock{b: bytesOfWords(body[start:], 8*(dst-start)), groups: kept, entryBytes: s.entryBytes}
	return true, nil
}

// markedEntries is the number of entries from which a group's order check is
// remembered: a shorter one is checked without looking for a mark. Not measured.
const markedEntries = 32

// checkGroup is [AdjGroup.check] of the group of node owner whose header is
// word word of the page of section rc, made once for each version of the page
// ([pagecache.FrameTable.MarkChecked]). The bytes of a page version never
// change, so neither does the answer. The mark is no promise: a page that holds
// more long groups than it has marks has the others checked at each read. Only
// the order of the entries and the neighbour of a self-loop are remembered;
// what bounds an access to memory is checked at each read.
func (s *NodeStore) checkGroup(rc copySection, word int, g AdjGroup, owner uint64) error {
	if !rc.ok || g.hdr.Count() < markedEntries {
		return g.check(owner)
	}
	if s.io.frames.Checked(rc.frame, rc.version, word) {
		return nil
	}
	if err := g.check(owner); err != nil {
		return err
	}
	s.io.frames.MarkChecked(rc.frame, rc.version, word)
	return nil
}

// NodeProps returns the labels, the dense types and the property block of the
// version of node id visible to s and true, or false when the node does not
// exist at s: what [Visibility.Node] followed by [NodeView.Parse] would return,
// without the relationships. The adjacency section is neither read nor
// validated: [NodeBody.Adjacency] is empty whatever the node holds, and damage
// in that section is reported by the reads of relationships
// ([Visibility.NodeAdjacency]) and by the store check, not here. Everything
// that is read is validated as [ParseNodeBody] validates it, the lengths that
// place it first.
//
// It reads and fails as [Visibility.NodeLabels] does, and checks ctx before it
// reads. The view aliases b and stays valid until b's next use.
func (v *Visibility) NodeProps(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer) (*NodeBody, bool, error) {
	return v.NodePropsVia(ctx, nil, id, s, b)
}

// NodePropsVia is [Visibility.NodeProps] for a scan: the pages of the newest
// version, the node page and the page of its run, are faulted through ring r when
// r is not nil, as [NodeStore.ReadVia] faults them. The walk of the chain and the
// body of an older version take the pager's default strategy.
func (v *Visibility) NodePropsVia(ctx context.Context, r *pagecache.Ring, id uint64, s mvcc.Snapshot, b *VisBuffer) (*NodeBody, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return v.nodePart(ctx, r, id, s, b, partProps, nil)
}

// NodeAdjacency returns the labels, the dense types and the inline adjacency of
// the version of node id visible to s and true, or false when the node does not
// exist at s. With types it may hold only the groups of those relationship
// types, in type order: [AdjBlock.Group] is then meaningful for them alone. The
// property block is neither read nor validated: [NodeBody.PropBlock] is empty
// and [NodeBody.PropsChain] is not set to a reference, whatever the node holds.
//
// The order of the entries of a long group is validated once for each version
// of its page; everything else at each read. It reads and fails as
// [Visibility.NodeLabels] does, and checks ctx before it reads. The view
// aliases b and stays valid until b's next use.
func (v *Visibility) NodeAdjacency(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer, types []uint32) (*NodeBody, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return v.nodePart(ctx, nil, id, s, b, partAdj, types)
}

// NodeAdjacencyAgain is [Visibility.NodeAdjacency] for a caller that has read
// another part of node id at s before and needs the relationships of that same
// version.
//
// A snapshot sees one version of a node for as long as its reader is
// registered: a later write does not change what is visible, and purge and
// reclamation leave the version and its run alone. So the version read now is
// the one read before, unless the reader was revoked meanwhile, which this read
// asks for when it has ended: then it fails with [mvcc.ErrSnapshotTooOld]
// whatever it found. A node that is not there any more under a reader that was
// not revoked is reported as [ErrCorrupt].
//
// s must not be a snapshot that sees every write of its own transaction
// ([mvcc.AllOwnWrites]): what that one sees changes with each of them.
func (v *Visibility) NodeAdjacencyAgain(ctx context.Context, id uint64, s mvcc.Snapshot, b *VisBuffer, types []uint32) (*NodeBody, error) {
	body, ok, err := v.NodeAdjacency(ctx, id, s, b, types)
	switch {
	case v.horizon != nil && v.horizon.SnapshotRevoked(s):
		return nil, mvcc.ErrSnapshotTooOld
	case err != nil:
		return nil, err
	case !ok:
		return nil, corrupt("node of an earlier read is absent at the same snapshot")
	}
	return body, nil
}

// nodePart returns part p of the version of node id visible to s, in b.body,
// and true, or false when the node does not exist at s ([Visibility.NodeLabels]
// states the protocol). r and types are those of [NodeStore.readPart]; the pages
// of an older version are not read through r.
func (v *Visibility) nodePart(ctx context.Context, r *pagecache.Ring, id uint64, s mvcc.Snapshot, b *VisBuffer, p nodePart, types []uint32) (*NodeBody, bool, error) {
	if v.nodes == nil {
		return nil, false, fmt.Errorf("%w: visibility has no node store", ErrInvalidConfig)
	}
	buf, eb := b.nodeBuf(), v.nodes.entryBytes
	var sl NodeSlot
	for range optimisticAttempts {
		sc, err := v.nodes.readSlotSection(ctx, r, id, &b.slot, &sl)
		if err != nil {
			return nil, false, err
		}
		exists, decided := v.newestVisibility(sl.Header, s)
		if !decided {
			ver, err := v.Resolve(ctx, sl.Header, Target{Kind: undo.TargetNode, ID: id}, s, b)
			if err != nil || !ver.Exists {
				return nil, false, err
			}
			if ver.Older {
				stands, err := v.olderPart(ctx, id, &ver, b, p, types)
				if err != nil {
					return nil, false, err
				}
				if !stands {
					continue // the replacing write may have been rolled back
				}
				return &b.body, true, nil
			}
		} else if !exists {
			return nil, false, nil
		}
		if p == partLabels && noLabels(sl.Desc) {
			b.body = NodeBody{} // an empty inline list: the slot says so
			return &b.body, true, nil
		}
		if sl.Header.Flags&FlagHasDyn == 0 {
			body := buf.slotBody(&b.slot, int(sl.Desc.BodyBytes))
			if err := parseNodePart(sl.Desc, body, eb, id, p, &b.body); err != nil {
				return nil, false, err
			}
			return &b.body, true, nil
		}
		rc, rerr := v.nodes.readPart(ctx, r, id, &sl, p, types, buf, &b.body)
		if rerr != nil && !errors.Is(rerr, ErrCorrupt) && !errors.Is(rerr, pagefile.ErrCorrupt) {
			return nil, false, rerr
		}
		tied, err := v.nodes.runTied(ctx, r, id, sc, rc, &b.slot, &buf.check)
		if err != nil {
			return nil, false, err
		}
		if !tied {
			continue // the node, or the page of its run, changed meanwhile
		}
		if rerr != nil {
			return nil, false, rerr
		}
		return &b.body, true, nil
	}
	// The node keeps changing: read its whole body, a read whose attempts are
	// bounded by the node page's shared latch.
	view, ok, err := v.NodeVia(ctx, r, id, s, b)
	if err != nil || !ok {
		return nil, false, err
	}
	if err := parseNodePart(view.Slot.Desc, view.Body, eb, id, p, &b.body); err != nil {
		return nil, false, err
	}
	return &b.body, true, nil
}

// olderPart stores part p of the older version ver of node id in b.body. It
// reports false when the write that replaced ver may have been rolled back
// while the version's run was read, and another may have rewritten the run in
// place ([NodeStore.VersionBody], rmp #3940).
func (v *Visibility) olderPart(ctx context.Context, id uint64, ver *Version, b *VisBuffer, p nodePart, types []uint32) (bool, error) {
	img, err := DecodeNodeImage(ver.Header, ver.Image)
	if err != nil {
		return false, err
	}
	switch {
	case p == partLabels && noLabels(img.Slot.Desc):
		b.body = NodeBody{}
	case img.HasBody:
		return true, parseNodePart(img.Slot.Desc, img.Body, v.nodes.entryBytes, id, p, &b.body)
	default:
		_, err = v.nodes.readPart(ctx, nil, id, &img.Slot, p, types, b.nodeBuf(), &b.body)
	}
	if ver.revertibleBy != 0 && !img.HasBody {
		stands, serr := v.nodes.headStampedBy(ctx, id, ver.revertibleBy)
		if serr != nil || !stands {
			return false, serr
		}
	}
	return true, err
}
