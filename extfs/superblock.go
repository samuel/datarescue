package extfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

// ErrNotExt2 reports that no ext2 superblock was found, as opposed to an I/O
// failure reaching one. A caller probing an image has to tell those apart: on
// damaged media "this is not ext2" and "the superblock was never recovered" are
// different answers, and reporting the second as the first sends an operator
// looking for the wrong problem.
var ErrNotExt2 = errors.New("extfs: no ext2 superblock found")

const (
	SuperblockMagic  = 0xEF53
	superblockOffset = 1024 // always at byte 1024 from FS start

	RevOriginal = 0
	RevDynamic  = 1 // variable inode size, feature flags

	StateClean  = 1
	StateErrors = 2

	// Compatible feature flags — safe to ignore for read-only access.
	FeatureCompatDirPrealloc  = 0x0001
	FeatureCompatImagicInodes = 0x0002
	FeatureCompatHasJournal   = 0x0004
	FeatureCompatExtAttr      = 0x0008
	FeatureCompatResizeIno    = 0x0010
	FeatureCompatDirIndex     = 0x0020 // htree directory index
	FeatureCompatOrphanFile   = 0x1000 // a hidden file lists the orphaned inodes

	// Incompatible feature flags — must support to read correctly.
	FeatureIncompatCompression = 0x0001
	FeatureIncompatFiletype    = 0x0002 // dir entries carry file_type byte
	FeatureIncompatRecover     = 0x0004 // journal needs recovery
	FeatureIncompatJournalDev  = 0x0008 // external journal device
	FeatureIncompatMetaBG      = 0x0010 // meta block groups
	FeatureIncompatExtents     = 0x0040 // ext4 extent trees
	FeatureIncompat64Bit       = 0x0080 // ext4 64-bit block numbers
	FeatureIncompatMMP         = 0x0100 // multiple mount protection
	FeatureIncompatFlexBG      = 0x0200 // a group's metadata can be in another group
	FeatureIncompatEAInode     = 0x0400 // large extended attributes in inodes of their own
	FeatureIncompatDirData     = 0x1000 // data in directory entries
	FeatureIncompatCsumSeed    = 0x2000 // the checksum seed is stored, not made from the UUID
	FeatureIncompatLargeDir    = 0x4000 // directories over 2 GiB
	FeatureIncompatInlineData  = 0x8000 // small files stored in their inode
	FeatureIncompatEncrypt     = 0x10000
	FeatureIncompatCasefold    = 0x20000 // case-insensitive directories

	// Read-only compatible feature flags — can mount read-only without support.
	FeatureROCompatSparseSuperblock = 0x0001
	FeatureROCompatLargeFile        = 0x0002
	FeatureROCompatBTreeDir         = 0x0004
	FeatureROCompatHugeFile         = 0x0008
	FeatureROCompatGDTChecksum      = 0x0010
	FeatureROCompatDirNlink         = 0x0020
	FeatureROCompatExtraIsize       = 0x0040
	FeatureROCompatBigalloc         = 0x0200 // blocks are allocated in clusters
	FeatureROCompatMetadataChecksum = 0x0400
)

// supportedIncompat is the set of INCOMPAT flags this package handles. Any
// other bit fails Open rather than risk misreading the filesystem. Journal
// flags are accepted because journal replay is skipped by design, and those that
// change only how a volume is written or searched need nothing here.
const supportedIncompat = FeatureIncompatFiletype |
	FeatureIncompatRecover |
	FeatureIncompatJournalDev |
	FeatureIncompatMetaBG |
	FeatureIncompatExtents |
	FeatureIncompat64Bit |
	FeatureIncompatMMP |
	FeatureIncompatFlexBG |
	FeatureIncompatEAInode |
	FeatureIncompatCsumSeed |
	FeatureIncompatLargeDir |
	FeatureIncompatInlineData |
	FeatureIncompatCasefold

// Superblock holds the ext2/ext3/ext4 superblock fields used for read-only access.
type Superblock struct {
	InodesCount     uint32
	BlocksCount     uint64
	FreeBlocksCount uint64
	FreeInodesCount uint32
	FirstDataBlock  uint32 // 0 for blockSize≥2KiB, 1 for 1KiB blocks
	LogBlockSize    uint32 // blockSize = 1024 << LogBlockSize
	BlocksPerGroup  uint32
	InodesPerGroup  uint32
	Mtime           uint32 // last mount time (unix)
	Wtime           uint32 // last write time (unix)
	State           uint16
	RevLevel        uint32
	InodeSize       uint16 // 128 for RevOriginal; s_inode_size for RevDynamic
	FeatureCompat   uint32
	FeatureIncompat uint32
	FeatureROCompat uint32
	UUID            [16]byte
	VolumeName      string
	BlockGroup      uint16 // the group this copy says it belongs to; 0 for RevOriginal
	BackupGroup     uint32 // which group this copy came from; 0 = primary

	// descSize is the size of a group descriptor.
	descSize int
	// firstMetaBG is the first block of descriptors placed by the meta_bg
	// layout.
	firstMetaBG uint32
	// checksumSeed starts every metadata sum on the volume.
	checksumSeed uint32
	// hidden holds the inodes the filesystem uses itself besides the reserved
	// ones, which no directory names.
	hidden [2]uint32
	// badChecksum says the superblock disagrees with its own sum.
	badChecksum bool
}

// unsupportedIncompatFlags returns the INCOMPAT bits that are set but not
// handled by this implementation.
func (sb *Superblock) unsupportedIncompatFlags() uint32 {
	return sb.FeatureIncompat &^ supportedIncompat
}

// ext4Incompat is the set of INCOMPAT flags only ext4 has.
const ext4Incompat = FeatureIncompatExtents | FeatureIncompat64Bit | FeatureIncompatFlexBG |
	FeatureIncompatMMP | FeatureIncompatEAInode | FeatureIncompatDirData | FeatureIncompatCsumSeed |
	FeatureIncompatLargeDir | FeatureIncompatInlineData | FeatureIncompatEncrypt | FeatureIncompatCasefold

// ext4ROCompat is the set of read-only compatible flags only ext4 has.
const ext4ROCompat = FeatureROCompatHugeFile | FeatureROCompatGDTChecksum | FeatureROCompatDirNlink |
	FeatureROCompatExtraIsize | FeatureROCompatBigalloc | FeatureROCompatMetadataChecksum

// Format names the filesystem by the features the volume uses.
func (sb *Superblock) Format() string {
	switch {
	case sb.FeatureIncompat&ext4Incompat != 0 || sb.FeatureROCompat&ext4ROCompat != 0:
		return "ext4"
	case sb.FeatureCompat&FeatureCompatHasJournal != 0:
		return "ext3"
	}
	return "ext2"
}

var incompatNames = map[uint32]string{
	FeatureIncompatCompression: "compression",
	FeatureIncompatMetaBG:      "meta_bg",
	FeatureIncompatExtents:     "extents",
	FeatureIncompat64Bit:       "64bit",
	FeatureIncompatFlexBG:      "flex_bg",
	FeatureIncompatMMP:         "mmp",
	FeatureIncompatEAInode:     "ea_inode",
	FeatureIncompatDirData:     "dirdata",
	FeatureIncompatCsumSeed:    "metadata_csum_seed",
	FeatureIncompatLargeDir:    "large_dir",
	FeatureIncompatInlineData:  "inline_data",
	FeatureIncompatEncrypt:     "encrypt",
	FeatureIncompatCasefold:    "casefold",
}

// UnsupportedError reports a sound superblock of a volume that uses features
// this package does not read.
type UnsupportedError struct {
	// Flags holds the INCOMPAT feature bits that are not supported.
	Flags uint32
}

func (e *UnsupportedError) Error() string {
	kind := "ext2/ext3"
	if e.Flags&ext4Incompat != 0 {
		kind = "ext4"
	}
	var names []string
	for bit := uint32(1); bit != 0; bit <<= 1 {
		if e.Flags&bit == 0 {
			continue
		}
		name, ok := incompatNames[bit]
		if !ok {
			name = fmt.Sprintf("0x%x", bit)
		}
		names = append(names, name)
	}
	return fmt.Sprintf("extfs: this is an %s volume with features that are not supported: %s", kind, strings.Join(names, ", "))
}

// parseSuperblock parses a 1024-byte superblock from buf.
func parseSuperblock(buf []byte) (*Superblock, error) {
	if len(buf) < 1024 {
		return nil, fmt.Errorf("extfs: superblock buffer too small (%d bytes)", len(buf))
	}
	magic := binary.LittleEndian.Uint16(buf[56:58])
	if magic != SuperblockMagic {
		return nil, fmt.Errorf("%w: bad superblock magic 0x%04X (want 0x%04X)", ErrNotExt2, magic, SuperblockMagic)
	}
	sb := &Superblock{
		InodesCount:     binary.LittleEndian.Uint32(buf[0:4]),
		BlocksCount:     uint64(binary.LittleEndian.Uint32(buf[4:8])),
		FreeBlocksCount: uint64(binary.LittleEndian.Uint32(buf[12:16])),
		FreeInodesCount: binary.LittleEndian.Uint32(buf[16:20]),
		FirstDataBlock:  binary.LittleEndian.Uint32(buf[20:24]),
		LogBlockSize:    binary.LittleEndian.Uint32(buf[24:28]),
		BlocksPerGroup:  binary.LittleEndian.Uint32(buf[32:36]),
		InodesPerGroup:  binary.LittleEndian.Uint32(buf[40:44]),
		Mtime:           binary.LittleEndian.Uint32(buf[44:48]),
		Wtime:           binary.LittleEndian.Uint32(buf[48:52]),
		State:           binary.LittleEndian.Uint16(buf[58:60]),
		RevLevel:        binary.LittleEndian.Uint32(buf[76:80]),
		InodeSize:       inodeRawMinSize,
		descSize:        groupDescriptorSize,
	}
	if sb.RevLevel >= RevDynamic {
		sb.InodeSize = binary.LittleEndian.Uint16(buf[88:90])
		sb.BlockGroup = binary.LittleEndian.Uint16(buf[90:92])
		sb.FeatureCompat = binary.LittleEndian.Uint32(buf[92:96])
		sb.FeatureIncompat = binary.LittleEndian.Uint32(buf[96:100])
		sb.FeatureROCompat = binary.LittleEndian.Uint32(buf[100:104])
		copy(sb.UUID[:], buf[104:120])
		nameEnd := 136
		for nameEnd > 120 && buf[nameEnd-1] == 0 {
			nameEnd--
		}
		sb.VolumeName = string(buf[120:nameEnd])
		if err := sb.parseExt4(buf); err != nil {
			return nil, err
		}
	}
	// blkSize is 1024 << LogBlockSize; ext2/3/4 cap the block size at 64 KiB.
	// Without this bound the shift overflows and every derived size is nonsense.
	if sb.LogBlockSize > 6 {
		return nil, fmt.Errorf("extfs: superblock has invalid LogBlockSize %d", sb.LogBlockSize)
	}
	if sb.BlocksPerGroup == 0 {
		return nil, errors.New("extfs: superblock has zero BlocksPerGroup")
	}
	if sb.InodesPerGroup == 0 {
		return nil, errors.New("extfs: superblock has zero InodesPerGroup")
	}
	// Each group has one block for each of its two bitmaps, with a bit per block
	// and per inode.
	most := uint64(8*1024) << sb.LogBlockSize
	mostBlocks := most
	if logCluster := binary.LittleEndian.Uint32(buf[28:]); sb.FeatureROCompat&FeatureROCompatBigalloc != 0 &&
		logCluster > sb.LogBlockSize && logCluster <= maxLogClusterSize {
		mostBlocks <<= logCluster - sb.LogBlockSize // a bit per cluster
	}
	if uint64(sb.BlocksPerGroup) > mostBlocks || uint64(sb.InodesPerGroup) > most {
		return nil, fmt.Errorf("extfs: superblock has %d blocks and %d inodes per group, more than the %d and %d a bitmap covers",
			sb.BlocksPerGroup, sb.InodesPerGroup, mostBlocks, most)
	}
	if sb.BlocksCount > math.MaxInt64>>(10+sb.LogBlockSize) {
		return nil, fmt.Errorf("extfs: superblock has an impossible block count of %d", sb.BlocksCount)
	}
	if sb.InodeSize < inodeRawMinSize || int(sb.InodeSize) > 1024<<sb.LogBlockSize {
		return nil, fmt.Errorf("extfs: superblock has invalid InodeSize %d", sb.InodeSize)
	}
	return sb, nil
}

// maxLogClusterSize is 512 MiB, as a power of two over 1 KiB.
const maxLogClusterSize = 19

// parseExt4 reads the fields ext4 added.
func (sb *Superblock) parseExt4(buf []byte) error {
	if sb.FeatureIncompat&FeatureIncompat64Bit != 0 {
		sb.BlocksCount |= uint64(binary.LittleEndian.Uint32(buf[0x150:])) << 32
		sb.FreeBlocksCount |= uint64(binary.LittleEndian.Uint32(buf[0x158:])) << 32
		sb.descSize = int(binary.LittleEndian.Uint16(buf[0xFE:]))
		if sb.descSize < 2*groupDescriptorSize || sb.descSize > 1024 || sb.descSize&(sb.descSize-1) != 0 {
			return fmt.Errorf("extfs: superblock has an invalid group descriptor size of %d", sb.descSize)
		}
	}
	sb.firstMetaBG = binary.LittleEndian.Uint32(buf[0x104:])
	if sb.FeatureCompat&FeatureCompatOrphanFile != 0 {
		sb.hidden[0] = binary.LittleEndian.Uint32(buf[0x280:])
	}
	sb.hidden[1] = binary.LittleEndian.Uint32(buf[0x26C:]) // project quotas
	if sb.hasChecksums() {
		sb.checksumSeed = crc32c(0xFFFFFFFF, sb.UUID[:])
		if sb.FeatureIncompat&FeatureIncompatCsumSeed != 0 {
			sb.checksumSeed = binary.LittleEndian.Uint32(buf[0x270:])
		}
		sb.badChecksum = crc32c(0xFFFFFFFF, buf[:0x3FC]) != binary.LittleEndian.Uint32(buf[0x3FC:])
	}
	return nil
}
