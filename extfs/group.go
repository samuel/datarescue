package extfs

import (
	"encoding/binary"
	"fmt"
)

// GroupDescriptor holds the parsed block group descriptor.
type GroupDescriptor struct {
	BlockBitmap     uint64
	InodeBitmap     uint64
	InodeTable      uint64
	FreeBlocksCount uint16
	FreeInodesCount uint16
	UsedDirsCount   uint16
	Flags           uint16

	// bitmapSum is the inode bitmap's sum, and sumBits how much of it is stored.
	bitmapSum uint32
	sumBits   int
}

// Group descriptor flags. They are set only on a volume whose descriptors carry
// a checksum.
const (
	GroupInodeUninit = 0x1 // no inode of the group was ever used, and its bitmap was not written
	GroupBlockUninit = 0x2 // the block bitmap was not written
)

// groupDescriptorSize is the on-disk size of a group descriptor entry.
const groupDescriptorSize = 32 // without 64-bit block numbers

// parseGroupDescriptor decodes one descriptor. buf holds the descriptor and
// nothing after it, since its length says which fields there are.
func parseGroupDescriptor(buf []byte) (GroupDescriptor, error) {
	if len(buf) < groupDescriptorSize {
		return GroupDescriptor{}, fmt.Errorf("extfs: group descriptor buffer too small (%d bytes, need %d)", len(buf), groupDescriptorSize)
	}
	gd := GroupDescriptor{
		BlockBitmap:     uint64(binary.LittleEndian.Uint32(buf[0:4])),
		InodeBitmap:     uint64(binary.LittleEndian.Uint32(buf[4:8])),
		InodeTable:      uint64(binary.LittleEndian.Uint32(buf[8:12])),
		FreeBlocksCount: binary.LittleEndian.Uint16(buf[12:14]),
		FreeInodesCount: binary.LittleEndian.Uint16(buf[14:16]),
		UsedDirsCount:   binary.LittleEndian.Uint16(buf[16:18]),
		Flags:           binary.LittleEndian.Uint16(buf[18:20]),
		bitmapSum:       uint32(binary.LittleEndian.Uint16(buf[26:28])),
		sumBits:         16,
	}
	if len(buf) >= 2*groupDescriptorSize {
		gd.BlockBitmap |= uint64(binary.LittleEndian.Uint32(buf[32:])) << 32
		gd.InodeBitmap |= uint64(binary.LittleEndian.Uint32(buf[36:])) << 32
		gd.InodeTable |= uint64(binary.LittleEndian.Uint32(buf[40:])) << 32
		gd.bitmapSum |= uint32(binary.LittleEndian.Uint16(buf[58:])) << 16
		gd.sumBits = 32
	}
	return gd, nil
}

// GroupHasSuperBackup reports whether block group g holds a copy of the
// superblock and group descriptor table. With SPARSE_SUPER only groups 0, 1 and
// the powers of 3, 5 and 7 do; without it, every group does.
func GroupHasSuperBackup(g uint32, sparseSuperEnabled bool) bool {
	if g == 0 || g == 1 {
		return true
	}
	if !sparseSuperEnabled {
		return true
	}
	return isPowerOf(g, 3) || isPowerOf(g, 5) || isPowerOf(g, 7)
}

// isPowerOf returns true if n equals base^k for some integer k ≥ 1.
func isPowerOf(n, base uint32) bool {
	if base < 2 || n == 0 {
		return false
	}
	for n%base == 0 {
		n /= base
	}
	return n == 1
}
