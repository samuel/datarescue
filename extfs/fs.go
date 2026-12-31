package extfs

import (
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

	"samuelks.com/datarescue/ddrescue"
)

// FS is the filesystem handle. All exported methods are safe for concurrent reads.
type FS struct {
	mu      sync.Mutex
	r       io.ReadSeeker
	off     int64 // byte offset of FS start within r (partition start)
	size    int64 // total size of r in bytes, 0 when unknown
	sb      *Superblock
	gds     []GroupDescriptor
	blkSize int
	// diags records non-fatal problems found while opening the filesystem, such
	// as falling back to a backup superblock or descriptor table. It is written
	// only from Open, before the handle has been given to anyone, so
	// Diagnostics is safe to call without taking mu.
	diags []Diagnostic
}

// Diagnostic is a non-fatal problem noticed while opening the filesystem.
type Diagnostic struct {
	Text string
	// Damage marks a problem with the medium. A volume that was not unmounted
	// cleanly is worth a remark but has lost nothing.
	Damage bool
}

func (d Diagnostic) String() string { return d.Text }

// Diagnostics returns the non-fatal problems noticed while opening the
// filesystem. They are returned as data rather than logged, so a caller can
// render or serialize them. Nothing appends to them after Open returns.
func (fs *FS) Diagnostics() []Diagnostic { return fs.diags }

// diag records damage that Open worked around. Only Open and the calls beneath it reach
// it, so the slice needs no lock; see the field comment.
func (fs *FS) diag(format string, args ...any) {
	fs.diags = append(fs.diags, Diagnostic{Text: fmt.Sprintf(format, args...), Damage: true})
}

// Open parses the ext2, ext3 or ext4 filesystem at byte offset off within r; off is the
// partition start, 0 for a raw image. If the primary superblock is unreadable,
// the group-1 backups are tried. Open fails on an incompatible feature flag it
// does not implement; journal flags are accepted, since journal replay is
// skipped for read-only recovery.
func Open(r io.ReadSeeker, off int64) (*FS, error) {
	fs := &FS{r: r, off: off}
	// The image size bounds allocations sized from disk fields. A reader that
	// cannot report it leaves size zero and those checks are skipped.
	if end, err := r.Seek(0, io.SeekEnd); err == nil {
		fs.size = end
	}

	sb, primaryErr := fs.readSuperblockAt(superblockOffset)
	if primaryErr == nil && sb.badChecksum {
		// A backup that is sound is the better one, and this one is still better
		// than nothing.
		if fs.openFromBackup(errSuperblockChecksum) == nil {
			return fs, nil
		}
		fs.diag("%s, and no backup is usable", errSuperblockChecksum)
	}
	if primaryErr == nil {
		if err := fs.load(sb); err != nil {
			return nil, err
		}
		return fs, nil
	}
	if err := fs.openFromBackup(primaryErr); err != nil {
		return nil, err
	}
	return fs, nil
}

var errSuperblockChecksum = errors.New("the superblock does not match its checksum")

// load takes sb as the volume's superblock and reads the group descriptors.
func (fs *FS) load(sb *Superblock) error {
	if unsupported := sb.unsupportedIncompatFlags(); unsupported != 0 {
		return &UnsupportedError{Flags: unsupported}
	}
	if sb.FeatureIncompat&FeatureIncompatRecover != 0 {
		fs.diags = append(fs.diags, Diagnostic{
			Text: "filesystem has the needs_recovery flag; journal replay is skipped in read-only recovery mode",
		})
	}

	fs.sb = sb
	fs.blkSize = 1024 << sb.LogBlockSize
	volume := int64(sb.BlocksCount) * int64(fs.blkSize) //nolint:gosec // parseSuperblock bounds the count
	if missing := volume - (fs.size - fs.off); fs.size > 0 && missing > 0 {
		fs.diag("the volume is larger than the image, which is missing its last %d bytes", missing)
	}

	if err := fs.readGroupDescriptors(); err != nil {
		return fmt.Errorf("extfs: read block group descriptors: %w", err)
	}
	return nil
}

// readSuperblockAt reads and parses the superblock at byteOffset from the FS start.
func (fs *FS) readSuperblockAt(byteOffset int64) (*Superblock, error) {
	buf := make([]byte, 1024)
	if err := fs.readAt(byteOffset, buf); err != nil {
		return nil, err
	}
	return parseSuperblock(buf)
}

// geometry is one candidate filesystem layout used to locate backup copies
// before the real superblock has been read.
type geometry struct {
	blkSize    int64
	bpg        int64
	firstDataB int64 // s_first_data_block
}

// For 1 KiB blocks s_first_data_block=1 shifts every group start by one block.
// Blocks per group is 8×blockSize, one block being the allocation bitmap.
var geometries = []geometry{
	{blkSize: 1024, bpg: 8192, firstDataB: 1},
	{blkSize: 4096, bpg: 32768, firstDataB: 0},
	{blkSize: 2048, bpg: 16384, firstDataB: 0},
}

// backupGroups lists the groups holding superblock and GDT backups. With
// sparse_super only groups 0, 1 and the powers of 3, 5 and 7 carry a copy;
// without it every group does, and this prefix is still valid.
var backupGroups = []uint32{1, 3, 5, 7, 9, 25, 27, 49, 81, 125, 243, 343, 625, 729}

// blockOf returns the first block of group g under this geometry.
func (g geometry) blockOf(group int64) int64 { return g.firstDataB + group*g.bpg }

// matches reports whether a parsed superblock agrees with the geometry the
// candidate offset assumed. Without this check the first copy with a valid
// magic wins, so stale data left at a wrong-block-size offset is accepted.
func (g geometry) matches(sb *Superblock) bool {
	return int64(1024)<<sb.LogBlockSize == g.blkSize &&
		int64(sb.BlocksPerGroup) == g.bpg &&
		int64(sb.FirstDataBlock) == g.firstDataB
}

// openFromBackup opens the volume from the first backup superblock that proves
// to be this volume's. When none does it returns primaryErr, which separates
// "this is not ext2" from "the superblock was never recovered".
func (fs *FS) openFromBackup(primaryErr error) error {
	diags := len(fs.diags)
	result := primaryErr
	for _, group := range backupGroups {
		for _, g := range geometries {
			byteOff := g.blockOf(int64(group)) * g.blkSize
			sb, err := fs.readSuperblockAt(byteOff)
			if err != nil || sb.badChecksum || !g.matches(sb) {
				continue
			}
			// The copies say which group they are in. One that disagrees is a
			// superblock of a volume that starts somewhere else.
			if sb.RevLevel >= RevDynamic && uint32(sb.BlockGroup) != group {
				continue
			}
			sb.BackupGroup = group
			fs.diag("primary superblock unusable (%s); using the backup from group %d at byte offset %d",
				primaryErr, group, byteOff)
			err = fs.load(sb)
			if err == nil {
				err = fs.checkRoot()
			}
			if err == nil {
				return nil
			}
			// A volume that is here and cannot be opened is worth more to the
			// operator than what was wrong with the primary copy.
			if !errors.Is(err, errNoRoot) && errors.Is(result, ErrNotExt2) {
				result = err
			}
			fs.diags, fs.sb, fs.gds = fs.diags[:diags], nil, nil
		}
	}
	return result
}

// errNoRoot reports that the root inode is not a directory.
var errNoRoot = errors.New("extfs: the root inode is not a directory")

// checkRoot looks for a directory at the root inode, which a superblock left
// behind by an older filesystem does not have. A root that was never recovered
// says nothing against the volume.
func (fs *FS) checkRoot() error {
	ino, err := fs.ReadInode(RootInodeNum)
	switch {
	case errors.Is(err, ddrescue.ErrNotRecovered):
		return nil
	case err != nil:
		return fmt.Errorf("%w: %w", errNoRoot, err)
	case !ino.IsDir():
		return errNoRoot
	}
	return nil
}

// readGroupDescriptors reads the block group descriptor table, which starts in
// the block after the one holding the superblock.
func (fs *FS) readGroupDescriptors() error {
	sb := fs.sb
	// Block numbering starts at FirstDataBlock (1 on 1 KiB-block filesystems),
	// so those blocks are not part of any group. Counting them creates a phantom
	// trailing group whose descriptor is read out of the block bitmap.
	dataBlocks := int64(sb.BlocksCount) - int64(sb.FirstDataBlock) //nolint:gosec // parseSuperblock bounds the count
	if dataBlocks <= 0 {
		return fmt.Errorf("extfs: superblock has %d blocks with FirstDataBlock %d", sb.BlocksCount, sb.FirstDataBlock)
	}
	groups := (dataBlocks + int64(sb.BlocksPerGroup) - 1) / int64(sb.BlocksPerGroup)
	// The group count is derived entirely from disk fields, and the table it
	// sizes is read in one allocation: a corrupt BlocksPerGroup asks for
	// gigabytes. The table cannot be larger than the image that holds it.
	if fs.size > 0 && groups > (fs.size-fs.off)/int64(sb.descSize) {
		return fmt.Errorf("extfs: %d block groups need a %d-byte descriptor table, larger than the %d-byte image",
			groups, groups*int64(sb.descSize), fs.size-fs.off)
	}
	if groups > math.MaxUint32 {
		return fmt.Errorf("extfs: superblock describes %d block groups", groups)
	}
	numGroups := int(groups)

	// The GDT follows the superblock in each group that carries a copy. Each
	// descriptor is taken from the first copy where it reads and makes sense,
	// so copies damaged in different places complete each other.
	fs.gds = make([]GroupDescriptor, numGroups)
	missing, err := fs.fillGroupDescriptors(0, fs.soundDescriptor)
	if missing == 0 {
		return nil
	}
	if err == nil {
		err = errors.New("the entries are damaged")
	}
	fs.diag("primary group descriptor table: %d of %d descriptors unusable (%s); trying backups", missing, numGroups, err)
	for _, group := range backupGroups {
		if missing == 0 {
			break
		}
		left, _ := fs.fillGroupDescriptors(group, fs.soundDescriptor) // a copy that will not read supplies nothing
		if left < missing {
			fs.diag("using %d descriptor(s) from the backup group descriptor table in group %d", missing-left, group)
		}
		missing = left
	}
	if missing > 0 {
		// One whose bitmaps are wrong still leads to the group's inodes.
		missing, _ = fs.fillGroupDescriptors(0, func(group int, gd GroupDescriptor, _ []byte) bool {
			return fs.plausibleInodeTable(group, gd)
		})
	}
	switch {
	case missing == numGroups:
		return err
	case missing > 0:
		fs.diag("no usable copy of %d of %d group descriptors; the inodes of those groups are lost", missing, numGroups)
	}
	return nil
}

// descriptorBlock locates the nth block of the descriptor table. backup is 0
// for the primary copy, or the group of the superblock whose copy is wanted.
//
// With meta_bg each block of descriptors is in the first group it describes, and
// its copies in the second and the last.
func (fs *FS) descriptorBlock(n int64, backup uint32) (int64, bool) {
	sb := fs.sb
	group := int64(backup)
	offset := n
	if sb.FeatureIncompat&FeatureIncompatMetaBG != 0 && n >= int64(sb.firstMetaBG) {
		perBlock := int64(fs.blkSize / sb.descSize)
		group, offset = n*perBlock, 0
		switch backup {
		case 0:
		case backupGroups[0]:
			group++
		case backupGroups[1]:
			group += perBlock - 1
		default:
			return 0, false
		}
		if !GroupHasSuperBackup(uint32(group), sb.FeatureROCompat&FeatureROCompatSparseSuperblock != 0) { //nolint:gosec // checked against the group count below
			offset--
		}
	}
	if group >= int64(len(fs.gds)) {
		return 0, false
	}
	return int64(sb.FirstDataBlock) + group*int64(sb.BlocksPerGroup) + 1 + offset, true
}

// fillGroupDescriptors reads one copy of the descriptor table and takes from it
// the descriptors not found yet that accept allows, returning how many are still
// missing. It reads a sector at a time, so a bad one costs the descriptors it
// holds. The error is the first read failure.
func (fs *FS) fillGroupDescriptors(backup uint32, accept func(int, GroupDescriptor, []byte) bool) (missing int, firstErr error) {
	size := fs.sb.descSize
	perRead := max(512/size, 1)
	perBlock := fs.blkSize / size
	raw := make([]byte, perRead*size)
	for g := 0; g < len(fs.gds); g += perRead {
		n := min(perRead, len(fs.gds)-g)
		buf := raw[:n*size]
		clear(buf)
		if blk, ok := fs.descriptorBlock(int64(g/perBlock), backup); ok {
			if err := fs.readAt(blk*int64(fs.blkSize)+int64(g%perBlock*size), buf); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				clear(buf)
			}
		}
		for i := range n {
			if fs.gds[g+i] != (GroupDescriptor{}) {
				continue
			}
			b := buf[i*size:][:size]
			gd, err := parseGroupDescriptor(b)
			if err != nil || !accept(g+i, gd, b) {
				missing++
				continue
			}
			if backup != 0 && fs.sb.FeatureROCompat&(FeatureROCompatMetadataChecksum|FeatureROCompatGDTChecksum) != 0 {
				// The copies are not kept up to date, so only where things are
				// can be taken from one.
				gd.Flags, gd.sumBits = 0, 0
			}
			fs.gds[g+i] = gd
		}
	}
	return missing, firstErr
}

// placed reports whether n blocks starting at blk can hold the group's metadata.
// Without flex_bg that is always inside the group itself.
func (fs *FS) placed(group int, blk uint64, n int64) bool {
	start, end := int64(fs.sb.FirstDataBlock), int64(fs.sb.BlocksCount) //nolint:gosec // parseSuperblock bounds the count
	if fs.sb.FeatureIncompat&FeatureIncompatFlexBG == 0 {
		start += int64(group) * int64(fs.sb.BlocksPerGroup)
		end = min(start+int64(fs.sb.BlocksPerGroup), end)
	}
	return blk != 0 && blk < fs.sb.BlocksCount && int64(blk) >= start && int64(blk)+n <= end //nolint:gosec // below the block count
}

func (fs *FS) plausibleInodeTable(group int, gd GroupDescriptor) bool {
	bs := int64(fs.blkSize)
	return fs.placed(group, gd.InodeTable, (int64(fs.sb.InodesPerGroup)*int64(fs.sb.InodeSize)+bs-1)/bs)
}

// soundDescriptor reports whether a descriptor matches its checksum and every
// block it names is plausible.
func (fs *FS) soundDescriptor(group int, gd GroupDescriptor, raw []byte) bool {
	return fs.sb.descriptorOK(group, raw) && fs.plausibleInodeTable(group, gd) &&
		fs.placed(group, gd.BlockBitmap, 1) && fs.placed(group, gd.InodeBitmap, 1)
}

// Superblock returns the parsed superblock. BackupGroup is non-zero when Open
// fell back to a backup copy.
func (fs *FS) Superblock() *Superblock { return fs.sb }

// BlockSize returns the filesystem block size in bytes.
func (fs *FS) BlockSize() int { return fs.blkSize }

// InodeCount returns the total number of inodes in the filesystem.
func (fs *FS) InodeCount() uint32 { return fs.sb.InodesCount }

// ReadInode reads and returns inode inodeNum (1-based).
func (fs *FS) ReadInode(inodeNum uint32) (*Inode, error) {
	if inodeNum == 0 || inodeNum > fs.sb.InodesCount {
		return nil, fmt.Errorf("extfs: inode number %d out of range [1, %d]",
			inodeNum, fs.sb.InodesCount)
	}
	idx := inodeNum - 1
	group := idx / fs.sb.InodesPerGroup
	localIdx := idx % fs.sb.InodesPerGroup
	if int(group) >= len(fs.gds) {
		return nil, fmt.Errorf("extfs: inode %d: block group %d out of range", inodeNum, group)
	}
	gd := fs.gds[group]
	inodeOff := fs.blockOffset(gd.InodeTable) + int64(localIdx)*int64(fs.sb.InodeSize)
	if gd.InodeTable == 0 {
		return nil, fmt.Errorf("extfs: read inode %d: the descriptor of group %d names no inode table", inodeNum, group)
	}
	if err := fs.checkBlock(gd.InodeTable + uint64(localIdx)*uint64(fs.sb.InodeSize)/uint64(fs.blkSize)); err != nil { //nolint:gosec // a block size is positive
		return nil, fmt.Errorf("extfs: read inode %d: %w", inodeNum, err)
	}
	buf := make([]byte, fs.sb.InodeSize)
	if err := fs.readAt(inodeOff, buf); err != nil {
		return nil, fmt.Errorf("extfs: read inode %d: %w", inodeNum, err)
	}
	largeFile := fs.sb.FeatureROCompat&FeatureROCompatLargeFile != 0
	largeDir := fs.sb.FeatureIncompat&FeatureIncompatLargeDir != 0
	ino, err := parseInode(buf, largeFile, largeDir)
	if err != nil {
		return nil, err
	}
	ino.Number = inodeNum
	ino.BadChecksum = !fs.sb.inodeOK(inodeNum, buf)
	return ino, nil
}

// readAt reads exactly len(buf) bytes at offset, relative to the FS start.
func (fs *FS) readAt(offset int64, buf []byte) error {
	_, err := fs.readAtN(offset, buf)
	return err
}

// readAtN reads into buf at offset, relative to the FS start, and reports how
// much came back before any failure. A short read is not an error by itself:
// through a rescue map, the recovered prefix arrives before the failure, and
// those bytes belong to the file. Without them there is nothing to keep and
// nothing to retry.
//
// It has ddrescue.ReadFunc's shape, so a reader recovering a block can pass it
// straight to the gap machinery as the retry.
//
// fs.mu serializes access to the shared io.ReadSeeker.
func (fs *FS) readAtN(offset int64, buf []byte) (int, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if _, err := fs.r.Seek(fs.off+offset, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(fs.r, buf)
}
