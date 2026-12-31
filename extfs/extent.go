package extfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

const (
	extentMagic     = 0xF30A
	extentEntrySize = 12
	// maxExtentDepth is as deep as a tree over 32-bit block numbers gets.
	maxExtentDepth = 5
	// maxExtentLen is the longest written extent. A longer length marks one
	// that was allocated and never written.
	maxExtentLen = 1 << 15
)

// extentNode is one node of an ext4 extent tree. An index node's entries lead
// to the nodes below it, and a leaf's to the file's data.
type extentNode struct {
	depth   int
	entries []extentEntry
}

type extentEntry struct {
	first int64  // the first logical block it covers
	count int64  // how many it covers; 0 in an index node, whose entry runs up to the next
	phys  uint64 // the data, or the node below; 0 for data that was never written
}

var errExtentNode = errors.New("not a sound extent tree node")

// parseExtentNode decodes a node that covers the logical blocks in [first, end).
// One whose entries do not fit there, or are out of order, is damaged: using
// what is left of it would put another file's data in this one.
func parseExtentNode(buf []byte, first, end int64) (*extentNode, error) {
	if len(buf) < extentEntrySize || binary.LittleEndian.Uint16(buf) != extentMagic {
		return nil, fmt.Errorf("%w: it has no signature", errExtentNode)
	}
	n := int(binary.LittleEndian.Uint16(buf[2:]))
	node := &extentNode{depth: int(binary.LittleEndian.Uint16(buf[6:]))}
	if n > len(buf)/extentEntrySize-1 || node.depth > maxExtentDepth {
		return nil, fmt.Errorf("%w: it declares %d entries at depth %d", errExtentNode, n, node.depth)
	}
	node.entries = make([]extentEntry, 0, n)
	at := first
	for i := range n {
		b := buf[(i+1)*extentEntrySize:]
		e := extentEntry{first: int64(binary.LittleEndian.Uint32(b))}
		if node.depth > 0 {
			e.phys = uint64(binary.LittleEndian.Uint32(b[4:])) | uint64(binary.LittleEndian.Uint16(b[8:]))<<32
		} else {
			e.count = int64(binary.LittleEndian.Uint16(b[4:]))
			e.phys = uint64(binary.LittleEndian.Uint16(b[6:]))<<32 | uint64(binary.LittleEndian.Uint32(b[8:]))
		}
		if e.first < at || e.first >= end || e.phys == 0 || node.depth == 0 && e.count == 0 {
			return nil, fmt.Errorf("%w: entry %d is out of place", errExtentNode, i)
		}
		if e.count > maxExtentLen {
			e.count -= maxExtentLen
			e.phys = 0
		}
		at = e.first + max(e.count, 1)
		if at > end {
			return nil, fmt.Errorf("%w: entry %d runs past the blocks it is for", errExtentNode, i)
		}
		node.entries = append(node.entries, e)
	}
	return node, nil
}

// find returns the last entry starting at or before a logical block, and where
// the one after it starts, or end when there is none.
func (n *extentNode) find(blk, end int64) (e extentEntry, next int64, ok bool) {
	i := sort.Search(len(n.entries), func(i int) bool { return n.entries[i].first > blk })
	next = end
	if i < len(n.entries) {
		next = n.entries[i].first
	}
	if i == 0 {
		return extentEntry{}, next, false
	}
	return n.entries[i-1], next, true
}

// maxLogicalBlocks is how many blocks an extent tree can address.
const maxLogicalBlocks = int64(1) << 32

// resolveExtent is resolveBlock for a file mapped by an extent tree.
//
// The blocks a lost node covers run from its index entry to the next one. For
// the last node that is the end of the file, which is still a measured length:
// nothing comes after it.
func (r *InodeReader) resolveExtent(logBlk int64) blockSpan {
	if logBlk < 0 || logBlk >= maxLogicalBlocks {
		return blockSpan{err: fmt.Errorf("extfs: logical block %d is beyond what an extent tree can address", logBlk)}
	}
	bs := int64(r.fs.blkSize)
	fileEnd := min((r.total-1)/bs+1, maxLogicalBlocks)
	if r.root == nil {
		root, err := parseExtentNode(r.ino.rawBlock(), 0, maxLogicalBlocks)
		if err != nil {
			// Nothing in the inode says where any of the file is.
			return blockSpan{err: fmt.Errorf("extfs: the inode's extent tree: %w", err)}
		}
		r.root = root
	}
	node, first, end := r.root, int64(0), maxLogicalBlocks
	for {
		e, next, ok := node.find(logBlk, end)
		if !ok {
			return blockSpan{}
		}
		if node.depth == 0 {
			if e.phys == 0 || logBlk >= e.first+e.count {
				return blockSpan{}
			}
			return blockSpan{phys: e.phys + uint64(logBlk-e.first)} //nolint:gosec // find returned an entry at or before logBlk
		}
		first, end = e.first, next
		child, err := r.extentChild(e.phys, node.depth-1, first, end)
		if err != nil {
			return lostPointerBlock(e.phys, first, max(min(end, fileEnd), logBlk+1)-first, err)
		}
		node = child
	}
}

// extentChild reads a node below the root.
func (r *InodeReader) extentChild(phys uint64, depth int, first, end int64) (*extentNode, error) {
	if n, ok := r.nodes[phys]; ok {
		return n, nil
	}
	buf := make([]byte, r.fs.blkSize)
	if err := r.fs.ReadBlock(phys, buf); err != nil {
		return nil, err
	}
	node, err := parseExtentNode(buf, first, end)
	if err != nil {
		return nil, err
	}
	if node.depth != depth {
		return nil, fmt.Errorf("%w: it is at depth %d and says %d", errExtentNode, depth, node.depth)
	}
	if sb := r.fs.sb; sb.hasChecksums() {
		tail := extentEntrySize * (1 + int(binary.LittleEndian.Uint16(buf[4:])))
		if tail+4 > len(buf) ||
			crc32c(sb.inodeSeed(r.ino.Number, r.ino.Generation), buf[:tail]) != binary.LittleEndian.Uint32(buf[tail:]) {
			return nil, fmt.Errorf("%w: its checksum does not match", errExtentNode)
		}
	}
	if len(r.nodes) >= indirCacheMax {
		clear(r.nodes)
	}
	r.nodes[phys] = node
	return node, nil
}
