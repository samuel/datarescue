package hfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf16"
)

// ForkData describes one fork in an HFS+ volume header or catalog record.
type ForkData struct {
	LogicalSize uint64
	ClumpSize   uint32
	TotalBlocks uint32
	Extents     ExtentsRecord
}

// maxForkSize keeps an untrusted 64-bit length far enough from the top of int64
// for the offsets added to it.
const maxForkSize = math.MaxInt64 / 4

func (f *ForkData) size() int64 {
	return int64(min(f.LogicalSize, maxForkSize)) //nolint:gosec // bounded here
}

// VolumeHeader is the on-disk HFS+ and HFSX volume header, 512 bytes.
type VolumeHeader struct {
	Signature          [2]byte // "H+" or "HX"
	Version            uint16
	Attributes         uint32
	LastMountedVersion [4]byte
	JournalInfoBlock   uint32
	// CreateDate is local time, unlike every other date on the volume.
	CreateDate      uint32
	ModifyDate      uint32
	BackupDate      uint32
	CheckedDate     uint32
	FileCount       uint32
	FolderCount     uint32
	BlockSize       uint32
	TotalBlocks     uint32
	FreeBlocks      uint32
	NextAllocation  uint32
	RsrcClumpSize   uint32
	DataClumpSize   uint32
	NextCatalogID   uint32
	WriteCount      uint32
	EncodingsBitmap uint64
	FinderInfo      [8]uint32
	AllocationFile  ForkData
	ExtentsFile     ForkData
	CatalogFile     ForkData
	AttributesFile  ForkData
	StartupFile     ForkData
}

// maxPlusBlockSize bounds an HFS+ allocation block so that no block number
// times it can overflow int64. Real ones are 4 KiB to 64 KiB.
const maxPlusBlockSize = 64 << 20

// isHFSPlus reports whether the block at a master directory block's position is
// an HFS+ or HFSX volume header. The version follows the signature.
func isHFSPlus(b []byte) bool {
	return len(b) >= 4 && (string(b[:4]) == "H+\x00\x04" || string(b[:4]) == "HX\x00\x05")
}

func validateHeader(h *VolumeHeader) error {
	switch {
	case h.BlockSize < logicalBlockSize || h.BlockSize > maxPlusBlockSize || h.BlockSize&(h.BlockSize-1) != 0:
		return fmt.Errorf("hfs: allocation block size %d is not a power of two between %d and %d",
			h.BlockSize, logicalBlockSize, maxPlusBlockSize)
	case h.TotalBlocks == 0:
		return errors.New("hfs: the volume declares no allocation blocks")
	}
	return nil
}

// Permissions is the BSD information of an HFS+ catalog record.
type Permissions struct {
	OwnerID, GroupID uint32
	AdminFlags       uint8
	OwnerFlags       uint8
	FileMode         uint16 // 0 when none was recorded
	// Special is the number of the inode file a hard link refers to, a file's
	// link count, or a device number.
	Special uint32
}

const (
	modeFormat  = 0xF000
	modeSymlink = 0xA000
	// ownerFlagCompressed marks a file whose contents are compressed, in an
	// extended attribute or the resource fork, with the data fork left empty.
	ownerFlagCompressed = 0x20
	// flagHasLinkChain is the record flag of a file that is part of a hard link.
	flagHasLinkChain = 0x20
)

type plusFolder struct {
	RecordType    int16
	Flags         uint16
	Valence       uint32
	CNID          uint32
	CreateDate    uint32
	ModifyDate    uint32
	AttrDate      uint32
	AccessDate    uint32
	BackupDate    uint32
	Permissions   Permissions
	FinderInfo    [16]byte
	FinderInfoExt [16]byte
	TextEncoding  uint32
	FolderCount   uint32
}

type plusFile struct {
	RecordType    int16
	Flags         uint16
	Reserved1     uint32
	CNID          uint32
	CreateDate    uint32
	ModifyDate    uint32
	AttrDate      uint32
	AccessDate    uint32
	BackupDate    uint32
	Permissions   Permissions
	FinderInfo    [16]byte
	FinderInfoExt [16]byte
	TextEncoding  uint32
	Reserved2     uint32
	DataFork      ForkData
	RsrcFork      ForkData
}

// uniStr decodes a counted UTF-16 string. The count is clamped to the bytes
// there are, and to the 255 units the format allows.
func uniStr(b []byte) string {
	if len(b) < 2 {
		return ""
	}
	n := min(int(binary.BigEndian.Uint16(b)), (len(b)-2)/2, 255)
	units := make([]uint16, n)
	for i := range units {
		units[i] = binary.BigEndian.Uint16(b[2+2*i:])
	}
	return string(utf16.Decode(units))
}

// decodePlusRecord adds one HFS+ catalog record to recs. key starts with its
// two-byte length.
func decodePlusRecord(key, data []byte, recs *CatalogRecords) error {
	if len(key) < 8 || len(data) < 2 {
		return errors.New("hfs: catalog record is too short")
	}
	parent, name := binary.BigEndian.Uint32(key[2:]), uniStr(key[6:])
	switch int16(binary.BigEndian.Uint16(data)) { //nolint:gosec // the field is signed on disk
	case CatalogRecordFolder:
		var d plusFolder
		if err := binary.Read(bytes.NewReader(data), binary.BigEndian, &d); err != nil {
			return fmt.Errorf("hfs: read folder record: %w", err)
		}
		recs.Dirs = append(recs.Dirs, RawDir{
			ParentID: parent, Name: name, CNID: d.CNID, Valence: d.Valence,
			Created: MacTime(d.CreateDate), Modified: MacTime(d.ModifyDate), Backup: MacTime(d.BackupDate),
			FInfo: d.FinderInfo, FXInfo: d.FinderInfoExt, Permissions: d.Permissions,
		})
	case CatalogRecordFile:
		var f plusFile
		if err := binary.Read(bytes.NewReader(data), binary.BigEndian, &f); err != nil {
			return fmt.Errorf("hfs: read file record: %w", err)
		}
		recs.Files = append(recs.Files, RawFile{
			ParentID: parent, Name: name, CNID: f.CNID, Flags: f.Flags,
			DataExtents: f.DataFork.Extents, DataSize: f.DataFork.size(),
			RsrcExtents: f.RsrcFork.Extents, RsrcSize: f.RsrcFork.size(),
			Created: MacTime(f.CreateDate), Modified: MacTime(f.ModifyDate), Backup: MacTime(f.BackupDate),
			FInfo: f.FinderInfo, FXInfo: f.FinderInfoExt, Permissions: f.Permissions,
		})
	case CatalogRecordFolderThread, CatalogRecordFileThread:
		if len(data) < 10 {
			return errors.New("hfs: thread record is too short")
		}
		recs.Threads = append(recs.Threads, RawThread{
			CNID: parent, ParentID: binary.BigEndian.Uint32(data[4:]), Name: uniStr(data[8:]),
		})
	}
	return nil
}

// guessNodeSize finds the node size of an HFS+ B-tree whose header is lost. The
// last two bytes of a node are the offset of its first record, which directly
// follows the 14-byte descriptor, so the right size is the one with the most
// nodes that begin and end as a node does.
func guessNodeSize(f *fork) uint16 {
	const sample = 1 << 20
	best, most := uint16(4096), 0
	for size := int64(logicalBlockSize); size <= maxNodeSize; size *= 2 {
		var found int
		for off := int64(0); off+size <= min(f.covered(), sample); off += size {
			var desc [btreeDescriptorSize]byte
			var tail [2]byte
			if _, err := f.readAt(desc[:], off); err != nil {
				continue
			}
			if _, err := f.readAt(tail[:], off+size-2); err != nil {
				continue
			}
			kind := BTreeNodeType(desc[8]) //nolint:gosec // the field is signed on disk
			if kind >= BTreeNodeTypeLeaf && kind <= BTreeNodeTypeMap &&
				binary.BigEndian.Uint16(desc[10:]) > 0 && binary.BigEndian.Uint16(tail[:]) == btreeDescriptorSize {
				found++
			}
		}
		if found > most {
			best, most = uint16(size), found //nolint:gosec // at most maxNodeSize
		}
	}
	return best
}

// Folders at the root that hold what hard links refer to. Mac OS hides them.
const (
	linkFolder    = "\x00\x00\x00\x00HFS+ Private Data"
	dirLinkFolder = ".HFS+ Private Directory Data\r"
)

// ErrCompressed reports a file whose contents HFS+ stores compressed.
var ErrCompressed = errors.New("hfs: the file is stored compressed, which is not supported")

var errLinkLost = errors.New("hfs: the file this hard link refers to was not found")

// resolveLinks gives each hard link the contents of the file it refers to, and
// drops that file from the list along with the folders Mac OS hides, when they
// then have nothing left in them. A file no link refers to stays: it is data
// that cannot be reached any other way.
func resolveLinks(entries []Entry, issues []CatalogIssue) ([]Entry, []CatalogIssue) {
	var hidden []uint32
	inodes := make(map[string]int)
	for _, e := range entries {
		if e.IsDir && e.ParentID == RootFolderID && (e.Name == linkFolder || e.Name == dirLinkFolder) {
			hidden = append(hidden, e.CNID)
		}
	}
	isHidden := func(cnid uint32) bool {
		return slices.Contains(hidden, cnid)
	}
	for i, e := range entries {
		if !e.IsDir && isHidden(e.ParentID) {
			inodes[e.Name] = i
		}
	}
	used := make(map[int]bool)
	for i := range entries {
		e := &entries[i]
		if e.IsDir || string(e.Type[:]) != "hlnk" || string(e.Creator[:]) != "hfs+" {
			continue
		}
		at, ok := inodes[fmt.Sprintf("iNode%d", e.Permissions.Special)]
		if !ok || at == i {
			e.Err = errLinkLost
			issues = append(issues, CatalogIssue{CNID: e.CNID, Path: joinIssuePath(e.Path), Err: errLinkLost})
			continue
		}
		used[at] = true
		target := entries[at]
		target.Path, target.Name, target.ParentID = e.Path, e.Name, e.ParentID
		*e = target
	}

	holds := make(map[uint32]bool)
	for i, e := range entries {
		if !used[i] {
			holds[e.ParentID] = true
		}
	}
	out := entries[:0]
	for i, e := range entries {
		if used[i] || e.IsDir && isHidden(e.CNID) && !holds[e.CNID] {
			continue
		}
		out = append(out, e)
	}
	return out, issues
}

// IsSymlink reports whether the entry is a symbolic link.
func (e Entry) IsSymlink() bool { return !e.IsDir && e.Permissions.FileMode&modeFormat == modeSymlink }

// maxLinkTarget is the longest path Mac OS allows.
const maxLinkTarget = 1024

// ReadLink returns the target of a symbolic link, which is its data fork.
func (v *Volume) ReadLink(e Entry) (string, error) {
	if !e.IsSymlink() {
		return "", errors.New("hfs: not a symbolic link")
	}
	if e.DataSize <= 0 || e.DataSize > maxLinkTarget {
		return "", fmt.Errorf("hfs: a symbolic link's target cannot be %d bytes", e.DataSize)
	}
	f, err := v.openFork(e.DataFork())
	if err != nil {
		return "", err
	}
	buf := make([]byte, e.DataSize)
	if _, err := f.readAt(buf, 0); err != nil {
		return "", fmt.Errorf("hfs: read symbolic link: %w", err)
	}
	if bytes.IndexByte(buf, 0) >= 0 {
		return "", errors.New("hfs: the symbolic link's target holds a zero byte")
	}
	return string(buf), nil
}
