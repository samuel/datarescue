package extfs

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"
)

// RootInodeNum is the inode number of the root directory (always 2 in ext2).
const RootInodeNum = 2

// inodeRawMinSize is the minimum on-disk inode size for standard ext2.
const inodeRawMinSize = 128

// File type bits in i_mode.
const (
	ModeIFMT   = 0xF000 // mask for file type
	ModeIFSOCK = 0xC000 // socket
	ModeIFLNK  = 0xA000 // symbolic link
	ModeIFREG  = 0x8000 // regular file
	ModeIFBLK  = 0x6000 // block device
	ModeIFDIR  = 0x4000 // directory
	ModeIFCHR  = 0x2000 // character device
	ModeIFIFO  = 0x1000 // FIFO / named pipe
)

// Inode flag bits (i_flags).
const (
	InodeFlagExtents = 0x00080000 // Block holds the root of an extent tree
	InodeFlagInline  = 0x10000000 // the inode holds the contents
	InodeFlagEAInode = 0x00200000 // holds an extended attribute, not a file
	InodeFlagDirIdx  = 0x00001000 // htree directory index
)

// Inode holds the parsed inode fields.
type Inode struct {
	Number     uint32
	Mode       uint16
	UID        uint32
	GID        uint32
	Size       int64 // file size in bytes (i_size | i_size_high<<32 when LARGE_FILE)
	ATime      time.Time
	CTime      time.Time
	MTime      time.Time
	DTime      time.Time // non-zero means the inode was deleted
	LinksCount uint16
	Blocks     uint32 // allocated blocks in 512-byte units (not filesystem blocks)
	Flags      uint32
	Block      [15]uint32 // block pointers: [0..11]=direct, [12]=indir, [13]=dindir, [14]=tindir
	Generation uint32
	FileACL    uint64
	// BadChecksum says the inode disagrees with its own sum, so any field of it
	// can be wrong.
	BadChecksum bool
	// inline is the contents of a file kept in its inode, which can be longer
	// than the file.
	inline []byte
}

// rawBlock is the area of the inode that Block was decoded from.
func (ino *Inode) rawBlock() []byte {
	b := make([]byte, 0, 4*len(ino.Block))
	for _, v := range ino.Block {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

// extraSize is how many bytes of fields follow the first 128 of an inode, or 0
// when there are none or the field saying so is damaged.
func extraSize(raw []byte) int {
	if len(raw) < inodeRawMinSize+4 {
		return 0
	}
	n := int(binary.LittleEndian.Uint16(raw[inodeRawMinSize:]))
	if n < 4 || inodeRawMinSize+n > len(raw) {
		return 0
	}
	return n
}

// IsDir reports whether the inode is a directory.
func (ino *Inode) IsDir() bool { return ino.Mode&ModeIFMT == ModeIFDIR }

// IsRegular reports whether the inode is a regular file.
func (ino *Inode) IsRegular() bool { return ino.Mode&ModeIFMT == ModeIFREG }

// IsSymlink reports whether the inode is a symbolic link.
func (ino *Inode) IsSymlink() bool { return ino.Mode&ModeIFMT == ModeIFLNK }

// Deleted reports whether the inode has a deletion time, or no links but a
// non-zero mode showing the slot was once in use.
func (ino *Inode) Deleted() bool {
	return !ino.DTime.IsZero() || (ino.LinksCount == 0 && ino.Mode != 0)
}

func parseInode(buf []byte, largeFile, largeDir bool) (*Inode, error) {
	if len(buf) < inodeRawMinSize {
		return nil, fmt.Errorf("extfs: inode buffer too small (%d bytes)", len(buf))
	}
	mode := binary.LittleEndian.Uint16(buf[0:2])
	size := int64(binary.LittleEndian.Uint32(buf[4:8]))
	// Offset 108 is i_size_high only for regular files, and for directories on a
	// volume with large ones; on any other directory the field is i_dir_acl, and treating it as a size gives a bogus
	// multi-GB directory.
	if largeFile && mode&ModeIFMT == ModeIFREG || largeDir && mode&ModeIFMT == ModeIFDIR {
		// Assembled unsigned: a high word with bit 31 set would otherwise shift
		// into the sign bit and yield a negative size, which every caller would
		// then report or do arithmetic on as if it were real.
		full := uint64(binary.LittleEndian.Uint32(buf[108:112]))<<32 | uint64(binary.LittleEndian.Uint32(buf[4:8]))
		if full > math.MaxInt64 {
			return nil, fmt.Errorf("extfs: inode declares a size of %d bytes, which is not representable", full)
		}
		size = int64(full)
	}
	ino := &Inode{
		Mode:       mode,
		UID:        uint32(binary.LittleEndian.Uint16(buf[2:4])) | uint32(binary.LittleEndian.Uint16(buf[120:]))<<16,
		Size:       size,
		ATime:      unixSec(binary.LittleEndian.Uint32(buf[8:12])),
		CTime:      unixSec(binary.LittleEndian.Uint32(buf[12:16])),
		MTime:      unixSec(binary.LittleEndian.Uint32(buf[16:20])),
		DTime:      unixSec(binary.LittleEndian.Uint32(buf[20:24])),
		GID:        uint32(binary.LittleEndian.Uint16(buf[24:26])) | uint32(binary.LittleEndian.Uint16(buf[122:]))<<16,
		LinksCount: binary.LittleEndian.Uint16(buf[26:28]),
		Blocks:     binary.LittleEndian.Uint32(buf[28:32]),
		Flags:      binary.LittleEndian.Uint32(buf[32:36]),
		Generation: binary.LittleEndian.Uint32(buf[100:104]),
		FileACL:    uint64(binary.LittleEndian.Uint32(buf[104:108])) | uint64(binary.LittleEndian.Uint16(buf[118:]))<<32,
	}
	for i := range 15 {
		ino.Block[i] = binary.LittleEndian.Uint32(buf[40+i*4 : 44+i*4])
	}
	extra := buf[:inodeRawMinSize+extraSize(buf)]
	ino.CTime = extendTime(ino.CTime, extra, 0x84)
	ino.MTime = extendTime(ino.MTime, extra, 0x88)
	ino.ATime = extendTime(ino.ATime, extra, 0x8C)
	if ino.Flags&InodeFlagInline != 0 {
		ino.inline = inlineData(buf)
	}
	return ino, nil
}

// extendTime adds the field at off that ext4 has for each timestamp: two more
// bits of seconds, then nanoseconds. With them the 32-bit seconds are signed.
func extendTime(t time.Time, raw []byte, off int) time.Time {
	if t.IsZero() || off+4 > len(raw) {
		return t
	}
	v := binary.LittleEndian.Uint32(raw[off:])
	nsec := int64(v >> 2)
	if nsec >= int64(time.Second) {
		nsec = 0
	}
	sec := int64(int32(t.Unix())) + int64(v&3)<<32 //nolint:gosec // the stored field is 32 bits and signed
	return time.Unix(sec, nsec)
}

func unixSec(t uint32) time.Time {
	if t == 0 {
		return time.Time{}
	}
	return time.Unix(int64(t), 0)
}
