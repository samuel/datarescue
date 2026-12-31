// Package testext builds a small synthetic ext2 image: one block group with a
// file, a subdirectory, both kinds of symlink and a device node. It is a normal
// package because the extfs and extdrv tests need the same image, and it is
// small enough to be a fuzzing seed.
package testext

import "encoding/binary"

// Geometry of the image.
const (
	BlockSize  = 1024
	Blocks     = 64
	inodeCount = 32
	inodeSize  = 128

	blockBitmap = 3
	inodeBitmap = 4
	inodeTable  = 5 // to 8

	// SubDirBlock holds the entries of the directory "sub".
	SubDirBlock = 10
	rootBlock   = 9
	fileBlock   = 11
	innerBlock  = 12
	slowBlock   = 13
	lostBlock   = 14 // to 14+lostBlocks-1
	lostBlocks  = 4
	usedBlocks  = lostBlock + lostBlocks
)

// Inode numbers of what the image holds.
const (
	RootInode  = 2
	lostInode  = 11
	FileInode  = 12
	SubInode   = 13
	FastInode  = 14
	SlowInode  = 15
	NodeInode  = 16
	InnerInode = 17
)

// Symlink targets: one short enough to be kept in the inode, and one that needs
// a block.
const (
	FastTarget = "sub/inner.txt"
	SlowTarget = "a/target/that/is/too/long/to/fit/in/the/sixty/bytes/of/an/inode/file.txt"
)

// FileData is what file.txt holds, and InnerData sub/inner.txt.
const (
	FileData  = "the file's data\n"
	InnerData = "the inner file's data\n"
)

// Entry is one directory entry. Type is the ext2 file type code.
type Entry struct {
	Name  string
	Inode uint32
	Type  byte
}

// Directory entry file types.
const (
	typeRegular = 1
	TypeDir     = 2
	typeChar    = 3
	typeSymlink = 7
)

// DirBlock encodes one block of a directory.
func DirBlock(entries ...Entry) []byte {
	b := make([]byte, BlockSize)
	var off int
	for i, e := range entries {
		n := (8 + len(e.Name) + 3) &^ 3
		if i == len(entries)-1 {
			n = BlockSize - off
		}
		binary.LittleEndian.PutUint32(b[off:], e.Inode)
		binary.LittleEndian.PutUint16(b[off+4:], uint16(n)) //nolint:gosec // at most a block
		b[off+6] = byte(len(e.Name))                        //nolint:gosec // test names are short
		b[off+7] = e.Type
		copy(b[off+8:], e.Name)
		off += n
	}
	return b
}

// SubEntries is what "sub" holds, for a test that adds to it.
func SubEntries() []Entry {
	return []Entry{
		{".", SubInode, TypeDir},
		{"..", RootInode, TypeDir},
		{"inner.txt", InnerInode, typeRegular},
	}
}

// InodeOffset is where an inode's record is in the image.
func InodeOffset(num int) int { return inodeTable*BlockSize + (num-1)*inodeSize }

// Build returns the image.
func Build() []byte {
	img := make([]byte, Blocks*BlockSize)
	le := binary.LittleEndian

	sb := img[BlockSize:]
	const freeInodes = inodeCount - InnerInode
	for off, v := range map[int]uint32{
		0: inodeCount, 4: Blocks, 12: Blocks - usedBlocks, 16: freeInodes,
		20: 1, // first data block
		32: 8192, 36: 8192, 40: inodeCount,
		76: 1, 84: 11, // dynamic revision, first ordinary inode
		96: 2, // directory entries carry a file type
	} {
		le.PutUint32(sb[off:], v)
	}
	for off, v := range map[int]uint16{54: 0xFFFF, 56: 0xEF53, 58: 1, 60: 1, 88: inodeSize} {
		le.PutUint16(sb[off:], v)
	}
	copy(sb[104:], "datarescue-uuid!")
	copy(sb[120:], "testext")

	gd := img[2*BlockSize:]
	le.PutUint32(gd, blockBitmap)
	le.PutUint32(gd[4:], inodeBitmap)
	le.PutUint32(gd[8:], inodeTable)
	le.PutUint16(gd[12:], Blocks-usedBlocks)
	le.PutUint16(gd[14:], freeInodes)
	le.PutUint16(gd[16:], 3) // directories

	// Bits past the end of the volume are set. Block numbering starts at 1.
	bits := func(block, used, total int) {
		b := img[block*BlockSize:][:BlockSize]
		for i := range BlockSize * 8 {
			if i < used || i >= total {
				b[i/8] |= 1 << (i % 8)
			}
		}
	}
	bits(blockBitmap, usedBlocks-1, Blocks-1)
	bits(inodeBitmap, InnerInode, inodeCount)

	inode := func(num int, mode, links uint16, size int, blocks ...uint32) {
		b := img[InodeOffset(num):]
		le.PutUint16(b, mode)
		le.PutUint32(b[4:], uint32(size)) //nolint:gosec // test sizes are small
		for _, off := range []int{8, 12, 16} {
			le.PutUint32(b[off:], 872820840) // 1997-08-29
		}
		le.PutUint16(b[26:], links)
		le.PutUint32(b[28:], uint32(len(blocks)*BlockSize/512)) //nolint:gosec // a few blocks
		for i, blk := range blocks {
			le.PutUint32(b[40+4*i:], blk)
		}
	}
	inode(RootInode, 0x41ED, 4, BlockSize, rootBlock)
	inode(lostInode, 0x41C0, 2, lostBlocks*BlockSize, lostBlock, lostBlock+1, lostBlock+2, lostBlock+3)
	inode(FileInode, 0x81A4, 1, len(FileData), fileBlock)
	inode(SubInode, 0x41ED, 2, BlockSize, SubDirBlock)
	inode(FastInode, 0xA1FF, 1, len(FastTarget))
	copy(img[InodeOffset(FastInode)+40:], FastTarget)
	inode(SlowInode, 0xA1FF, 1, len(SlowTarget), slowBlock)
	inode(NodeInode, 0x21A4, 1, 0)
	le.PutUint32(img[InodeOffset(NodeInode)+40:], 0x0103) // device 1,3
	inode(InnerInode, 0x81A4, 1, len(InnerData), innerBlock)

	at := func(block int, data []byte) { copy(img[block*BlockSize:], data) }
	at(rootBlock, DirBlock(
		Entry{".", RootInode, TypeDir}, Entry{"..", RootInode, TypeDir},
		Entry{"lost+found", lostInode, TypeDir},
		Entry{"file.txt", FileInode, typeRegular}, Entry{"sub", SubInode, TypeDir},
		Entry{"fast", FastInode, typeSymlink}, Entry{"slow", SlowInode, typeSymlink},
		Entry{"null", NodeInode, typeChar}))
	at(SubDirBlock, DirBlock(SubEntries()...))
	at(fileBlock, []byte(FileData))
	at(innerBlock, []byte(InnerData))
	at(slowBlock, []byte(SlowTarget))
	at(lostBlock, DirBlock(Entry{".", lostInode, TypeDir}, Entry{"..", RootInode, TypeDir}))
	for i := 1; i < lostBlocks; i++ {
		at(lostBlock+i, DirBlock(Entry{})) // an unused entry spanning the block
	}
	return img
}
