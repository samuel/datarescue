package hfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// The recorded length of an extents B-tree key. On HFS it is one byte of fork
// type, four of file ID and two of starting allocation block. HFS+ adds a byte
// of padding and has a four-byte block.
const (
	extentKeyLength     = 7
	plusExtentKeyLength = 10
)

// keyLengthSize is the size of the length field a B-tree key begins with.
func (v *Volume) keyLengthSize() int {
	if v.Header != nil {
		return 2
	}
	return 1
}

// errRecordCount reports a node too small for the records it declares.
var errRecordCount = errors.New("hfs: more records than fit in the node")

// splitRecord returns record i of a B-tree node: its key, beginning with a
// length field of keyLengthSize bytes, and its data, which is never empty. The
// record offsets are stored backwards from the end of the node.
func splitRecord(node []byte, i, keyLengthSize int) (key, data []byte, err error) {
	offPos := len(node) - 2*(i+1)
	if offPos < btreeDescriptorSize {
		return nil, nil, errRecordCount
	}
	start := int(binary.BigEndian.Uint16(node[offPos:]))
	if start+keyLengthSize > len(node) {
		return nil, nil, fmt.Errorf("hfs: offset %d exceeds node size %d", start, len(node))
	}
	length := int(node[start])
	if keyLengthSize == 2 {
		length = int(binary.BigEndian.Uint16(node[start:]))
	}
	end := start + keyLengthSize + length
	// The data follows the key at the next even offset.
	at := end + end%2
	if at >= len(node) {
		return nil, nil, fmt.Errorf("hfs: key of %d bytes at offset %d exceeds node size %d", length, start, len(node))
	}
	return node[start:end], node[at:], nil
}

// errNoExtentsOverflow reports a volume with no extents overflow file at all,
// which is normal. It is distinct from an overflow file that would not parse.
// With no overflow file, a short fork's remaining bytes were never recorded
// anywhere, so the missing length can be measured. With an unparsable one, the
// record may exist but could not be read, so it cannot.
var errNoExtentsOverflow = errors.New("hfs: volume has no extents overflow file")

// extentsOverflow parses the extents overflow file into a lookup from
// (fork, file, starting block) to the next extents. The result is cached,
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
	rec, size := v.MDB.ExtentsRecord.wide(), int64(v.MDB.ExtentsFileSize)
	if v.Header != nil {
		rec, size = v.Header.ExtentsFile.Extents, v.Header.ExtentsFile.size()
	}
	f := &fork{v: v, extents: rec[:], size: size}
	if f.size == 0 {
		return nil, errNoExtentsOverflow
	}

	w := &overflowWalker{f: f, out: make(map[extentKey]ExtentsRecord), visited: make(map[uint32]struct{})}
	head, nodeSize, damage := readBTreeHeader(f)
	w.nodeSize = nodeSize
	if damage != nil {
		// Every node of a B-tree on HFS is 512 bytes.
		w.nodeSize = logicalBlockSize
		if v.Header != nil {
			w.nodeSize = guessNodeSize(f)
		}
		w.partial = true
	} else {
		damage = w.chain(head)
	}
	if damage != nil {
		// The size is a field off the disk, so the volume's bounds it too.
		nodes := min(min(f.covered(), v.Bytes())/int64(w.nodeSize), math.MaxUint32)
		for n := uint32(1); int64(n) < nodes; n++ {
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
	if err := binary.Read(bytes.NewReader(buf[:btreeDescriptorSize]), binary.BigEndian, &desc); err != nil {
		return 0, err
	}
	if desc.NodeType != BTreeNodeTypeLeaf {
		return 0, fmt.Errorf("%w: it is %s", errNotLeaf, desc.NodeType)
	}
	w.records += uint64(desc.RecordCount)
	if !parseExtentNode(buf, w.f.v.keyLengthSize(), desc, w.out) {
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
func parseExtentNode(node []byte, keyLengthSize int, desc BTreeDescriptor, out map[extentKey]ExtentsRecord) bool {
	sound := true
	for i := range int(desc.RecordCount) {
		raw, data, err := splitRecord(node, i, keyLengthSize)
		if errors.Is(err, errRecordCount) {
			return false
		}
		if err != nil {
			sound = false
			continue
		}
		var key extentKey
		var rec ExtentsRecord
		if keyLengthSize == 2 {
			if len(raw) != 2+plusExtentKeyLength || len(data) < binary.Size(rec) {
				sound = false
				continue
			}
			key = extentKey{forkType: raw[2], cnid: binary.BigEndian.Uint32(raw[4:]), startBlock: binary.BigEndian.Uint32(raw[8:])}
			err = binary.Read(bytes.NewReader(data), binary.BigEndian, &rec)
		} else {
			var short ShortExtents
			if len(raw) != 1+extentKeyLength || len(data) < binary.Size(short) {
				sound = false
				continue
			}
			key = extentKey{forkType: raw[1], cnid: binary.BigEndian.Uint32(raw[2:]), startBlock: uint32(binary.BigEndian.Uint16(raw[6:]))}
			err = binary.Read(bytes.NewReader(data), binary.BigEndian, &short)
			rec = short.wide()
		}
		if err != nil || key.forkType != ForkTypeData && key.forkType != ForkTypeResource {
			sound = false
			continue
		}
		if _, ok := out[key]; !ok {
			out[key] = rec
		}
	}
	return sound
}
