package extfs

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"

	"samuelks.com/datarescue/internal/testext"
)

// Every panic these parsers can reach is reachable from bytes alone, so the
// invariant each target asserts is the same: parse anything, panic on nothing.

func FuzzParseSuperblock(f *testing.F) {
	// A minimally valid superblock, plus shapes that break a careless parser.
	good := make([]byte, 1024)
	binary.LittleEndian.PutUint16(good[56:], SuperblockMagic)
	binary.LittleEndian.PutUint32(good[32:], 8192) // BlocksPerGroup
	binary.LittleEndian.PutUint32(good[40:], 1024) // InodesPerGroup
	binary.LittleEndian.PutUint32(good[4:], 4096)  // BlocksCount
	binary.LittleEndian.PutUint32(good[20:], 1)    // FirstDataBlock
	f.Add(good)
	f.Add(make([]byte, 1024))
	f.Add([]byte{})

	hugeBlocks := append([]byte(nil), good...)
	binary.LittleEndian.PutUint32(hugeBlocks[24:], 0xFFFFFFFF) // LogBlockSize
	f.Add(hugeBlocks)

	f.Fuzz(func(t *testing.T, data []byte) {
		sb, err := parseSuperblock(data)
		if err != nil {
			return
		}
		// A superblock that parses must be usable without overflowing anything
		// derived from it.
		if sb.LogBlockSize > 6 {
			t.Fatalf("accepted LogBlockSize %d", sb.LogBlockSize)
		}
		if sb.BlocksPerGroup == 0 || sb.InodesPerGroup == 0 {
			t.Fatal("accepted a zero group size")
		}
	})
}

func FuzzParseInode(f *testing.F) {
	good := make([]byte, 256)
	binary.LittleEndian.PutUint16(good[0:], ModeIFREG|0o644)
	binary.LittleEndian.PutUint32(good[4:], 1024)
	f.Add(good, true)
	f.Add(make([]byte, 128), false)
	f.Add([]byte{}, true)

	dirWithACL := make([]byte, 256)
	binary.LittleEndian.PutUint16(dirWithACL[0:], ModeIFDIR|0o755)
	binary.LittleEndian.PutUint32(dirWithACL[108:], 0xFFFFFFFF)
	f.Add(dirWithACL, true)

	f.Fuzz(func(t *testing.T, data []byte, largeFile bool) {
		ino, err := parseInode(data, largeFile, false)
		if err != nil {
			return
		}
		if ino.Size < 0 {
			t.Fatalf("negative size %d", ino.Size)
		}
		// i_size_high is i_dir_acl on a directory, so it must never widen one.
		if ino.IsDir() && ino.Size > 1<<32 {
			t.Fatalf("directory size %d came from i_dir_acl", ino.Size)
		}
	})
}

func FuzzParseDirData(f *testing.F) {
	good := make([]byte, 1024)
	binary.LittleEndian.PutUint32(good[0:], 11)
	binary.LittleEndian.PutUint16(good[4:], 1024)
	good[6] = 5
	copy(good[8:], "hello")
	f.Add(good, 1024, true, false)
	f.Add(make([]byte, 64), 64, false, true)
	f.Add([]byte{}, 1024, true, true)

	// A corrupt name_len that would splice bytes out of the entries after it.
	overrun := make([]byte, 256)
	binary.LittleEndian.PutUint32(overrun[0:], 11)
	binary.LittleEndian.PutUint16(overrun[4:], 12)
	overrun[6] = 200
	f.Add(overrun, 256, false, true)

	f.Fuzz(func(t *testing.T, data []byte, blkSize int, hasFiletype, includeDeleted bool) {
		if blkSize <= 0 || blkSize > 1<<16 {
			t.Skip()
		}
		entries, _ := parseDirBlock(data[:min(blkSize, len(data))], hasFiletype, includeDeleted)
		for _, e := range entries {
			// A name must have come from inside the buffer it was parsed from.
			if len(e.Name) > len(data) {
				t.Fatalf("name of %d bytes from a %d-byte buffer", len(e.Name), len(data))
			}
		}
	})
}

// FuzzParseExtentNode checks that a node that parses covers only what it was
// said to.
func FuzzParseExtentNode(f *testing.F) {
	f.Add([]byte{0x0A, 0xF3, 1, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0, 100, 0, 0, 0}, int64(0), int64(100))
	f.Fuzz(func(t *testing.T, data []byte, first, end int64) {
		n, err := parseExtentNode(data, first, end)
		if err != nil {
			return
		}
		at := first
		for _, e := range n.entries {
			if e.first < at || e.first+max(e.count, 1) > end {
				t.Fatalf("entry %+v is outside [%d, %d)", e, at, end)
			}
			at = e.first + max(e.count, 1)
		}
	})
}

func FuzzParseGroupDescriptor(f *testing.F) {
	f.Add(make([]byte, 32))
	f.Add(make([]byte, 17))
	f.Add([]byte{})
	f.Fuzz(func(_ *testing.T, data []byte) {
		_, _ = parseGroupDescriptor(data)
	})
}

// FuzzOpen opens a whole image and walks it, since a superblock, a descriptor
// table and an inode that each parse can still disagree with each other.
func FuzzOpen(f *testing.F) {
	sound := testext.Build()
	f.Add(sound)
	f.Add(sound[:12*testext.BlockSize])
	f.Add(ext4Fixture(f, "ext4-tiny"))
	f.Add([]byte{})
	noPrimary := bytes.Clone(sound)
	clear(noPrimary[testext.BlockSize:][:testext.BlockSize])
	f.Add(noPrimary)

	f.Fuzz(func(t *testing.T, data []byte) {
		fs, err := Open(bytes.NewReader(data), 0)
		if err != nil {
			return
		}
		read := func(path string, _ *DirEntry, ino *Inode) error {
			if ino.IsSymlink() {
				if target, err := fs.ReadLink(ino); err == nil && (target == "" || len(target) > fs.BlockSize()) {
					t.Fatalf("%s: a symlink target of %d bytes", path, len(target))
				}
				return nil
			}
			if !ino.IsRegular() {
				return nil
			}
			r, err := fs.ReadInodeData(ino)
			if err != nil {
				return nil //nolint:nilerr // refusing a damaged inode is a valid answer
			}
			n, err := io.Copy(io.Discard, io.LimitReader(r, 1<<20))
			if err == nil && n != min(ino.Size, 1<<20) {
				t.Fatalf("%s declares %d bytes and delivered %d", path, ino.Size, n)
			}
			return nil
		}
		// Each directory is walked once, so its entries are too.
		var entries int
		if _, err := fs.Walk(func(path string, e *DirEntry, ino *Inode) error {
			if entries++; entries > len(data) {
				t.Fatal("the walk yields more entries than the image has bytes")
			}
			return read(path, e, ino)
		}); err != nil {
			t.Fatal(err)
		}
		// The inode count is the volume's own claim, and each one is a read.
		if int64(len(fs.gds))*int64(fs.sb.InodesPerGroup) <= 1024 {
			if _, err := fs.WalkOrphans(true, read); err != nil {
				t.Fatal(err)
			}
		}
	})
}
