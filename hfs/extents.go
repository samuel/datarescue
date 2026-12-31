package hfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// extentKeyLength is the on-disk length byte of an extents B-tree key: one byte
// of fork type, four of file ID and two of starting allocation block.
const extentKeyLength = 7

// errNoExtentsOverflow reports a volume with no extents overflow file at all,
// which is normal. It is distinct from an overflow file that would not parse.
// With no overflow file, a short fork's remaining bytes were never recorded
// anywhere, so the missing length can be measured. With an unparsable one, the
// record may exist but could not be read, so it cannot.
var errNoExtentsOverflow = errors.New("hfs: volume has no extents overflow file")

// extentsOverflow parses the extents overflow file into a lookup from
// (fork, file, starting block) to the next three extents. The result is cached,
// including a nil result for a volume that has no overflow file, since every
// fork read consults it.
func (v *Volume) extentsOverflow() (map[extentKey]ExtentsRecord, error) {
	if v.overflowLoaded {
		return v.overflow, v.overflowErr
	}
	v.overflowLoaded = true
	v.overflow, v.overflowErr = v.readExtentsOverflow()
	return v.overflow, v.overflowErr
}

// readExtentsOverflow follows the leaf chain the way WalkCatalog does. When the
// header or the chain is damaged it looks at every node in the file for leaves,
// so a bad node costs its own records and none of those after it.
//
// overflowPartial is set when records may be missing: a fork that comes back
// short must then not be treated as having a hole of measurable length.
func (v *Volume) readExtentsOverflow() (map[extentKey]ExtentsRecord, error) {
	f := &fork{v: v, extents: v.MDB.ExtentsRecord[:], size: int64(v.MDB.ExtentsFileSize)}
	if f.size == 0 {
		return nil, errNoExtentsOverflow
	}

	w := &overflowWalker{f: f, out: make(map[extentKey]ExtentsRecord), visited: make(map[uint32]struct{})}
	head, nodeSize, damage := readBTreeHeader(f)
	w.nodeSize = nodeSize
	if damage != nil {
		// Every node of a B-tree on HFS is 512 bytes.
		w.nodeSize = logicalBlockSize
		w.partial = true
	} else {
		damage = w.chain(head)
	}
	if damage != nil {
		//nolint:gosec // the fork's size is a uint32 on disk
		for n := uint32(1); n < uint32(f.covered()/int64(w.nodeSize)); n++ {
			if _, seen := w.visited[n]; seen {
				continue
			}
			if _, err := w.node(n); err != nil && !errors.Is(err, errNotLeaf) {
				w.partial = true
			}
		}
		// Finding every record the header counts means nothing was lost.
		w.partial = w.partial || w.records < uint64(head.LeafRecordCount)
		v.diag(DiagOverflowTruncated, 0,
			"the extents overflow file is damaged (%s); %d records were found by searching all of it", damage, len(w.out))
	}
	v.overflowPartial = w.partial
	return w.out, nil
}

type overflowWalker struct {
	f        *fork
	nodeSize uint16
	out      map[extentKey]ExtentsRecord
	visited  map[uint32]struct{}
	// records counts the records the leaves read so far declare.
	records uint64
	partial bool
}

// chain reads the leaves in order, returning what broke the chain, if anything
// did.
func (w *overflowWalker) chain(head BTreeHeader) error {
	var last uint32
	for node := head.FirstLeafNode; node != 0; {
		if _, seen := w.visited[node]; seen {
			return fmt.Errorf("the leaf chain loops at node %d", node)
		}
		next, err := w.node(node)
		if err != nil {
			return fmt.Errorf("node %d: %w", node, err)
		}
		last, node = node, next
	}
	if last != head.LastLeafNode || w.records < uint64(head.LeafRecordCount) {
		return fmt.Errorf("the leaf chain ends at node %d after %d records, where the header records node %d and %d",
			last, w.records, head.LastLeafNode, head.LeafRecordCount)
	}
	return nil
}

// node adds one leaf's records and returns the next node in the chain.
func (w *overflowWalker) node(n uint32) (uint32, error) {
	w.visited[n] = struct{}{}
	buf := make([]byte, w.nodeSize)
	if _, err := w.f.readAt(buf, int64(n)*int64(w.nodeSize)); err != nil {
		return 0, err
	}
	var desc BTreeDescriptor
	if err := binary.Read(bytes.NewReader(buf[:14]), binary.BigEndian, &desc); err != nil {
		return 0, err
	}
	if desc.NodeType != BTreeNodeTypeLeaf {
		return 0, fmt.Errorf("%w: it is %s", errNotLeaf, desc.NodeType)
	}
	w.records += uint64(desc.RecordCount)
	if !parseExtentNode(buf, w.nodeSize, desc, w.out) {
		w.partial = true
		w.f.v.diag(DiagOverflowTruncated, 0, "node %d of the extents overflow file holds a malformed record", n)
	}
	return desc.NextNode, nil
}

// readBTreeHeader reads node 0 of a B-tree file and returns its header record
// and validated node size.
func readBTreeHeader(f *fork) (BTreeHeader, uint16, error) {
	nodeSize := uint16(512)
	buf := make([]byte, nodeSize)
	if _, err := f.readAt(buf, 0); err != nil {
		return BTreeHeader{}, 0, fmt.Errorf("hfs: read B-tree header node: %w", err)
	}
	var head BTreeHeader
	if err := binary.Read(bytes.NewReader(buf[14:]), binary.BigEndian, &head); err != nil {
		return BTreeHeader{}, 0, fmt.Errorf("hfs: read B-tree header: %w", err)
	}
	if !validNodeSize(head.NodeSize) {
		return BTreeHeader{}, 0, fmt.Errorf("hfs: B-tree header declares invalid node size %d", head.NodeSize)
	}
	if head.NodeSize != nodeSize {
		nodeSize = head.NodeSize
		buf = make([]byte, nodeSize)
		if _, err := f.readAt(buf, 0); err != nil {
			return BTreeHeader{}, 0, fmt.Errorf("hfs: re-read B-tree header node: %w", err)
		}
		if err := binary.Read(bytes.NewReader(buf[14:]), binary.BigEndian, &head); err != nil {
			return BTreeHeader{}, 0, fmt.Errorf("hfs: re-read B-tree header: %w", err)
		}
	}
	return head, nodeSize, nil
}

// parseExtentNode decodes the records of one extents overflow leaf node into
// out, keeping a record already there. Malformed records are skipped, as in the
// catalog walker; it reports whether there were none.
func parseExtentNode(node []byte, nodeSize uint16, desc BTreeDescriptor, out map[extentKey]ExtentsRecord) bool {
	sound := true
	for i := range int(desc.RecordCount) {
		offPos := int(nodeSize) - 2*(i+1)
		if offPos < 0 {
			return false
		}
		recordOffset := int(binary.BigEndian.Uint16(node[offPos : offPos+2]))
		// The data follows the key at the next even offset, which with a key
		// of this length is directly after it.
		dataOffset := recordOffset + 1 + extentKeyLength
		if dataOffset%2 != 0 {
			dataOffset++
		}
		if dataOffset+12 > int(nodeSize) || int(node[recordOffset]) != extentKeyLength {
			sound = false
			continue
		}
		key := extentKey{
			forkType:   node[recordOffset+1],
			cnid:       binary.BigEndian.Uint32(node[recordOffset+2 : recordOffset+6]),
			startBlock: uint32(binary.BigEndian.Uint16(node[recordOffset+6 : recordOffset+8])),
		}
		if key.forkType != ForkTypeData && key.forkType != ForkTypeResource {
			sound = false
			continue
		}
		var rec ExtentsRecord
		if err := binary.Read(bytes.NewReader(node[dataOffset:dataOffset+12]), binary.BigEndian, &rec); err != nil {
			sound = false
			continue
		}
		if _, ok := out[key]; !ok {
			out[key] = rec
		}
	}
	return sound
}
