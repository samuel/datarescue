package extfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// FileType is the file-type byte in a rev1+ directory entry.
type FileType uint8

const (
	FileTypeUnknown  FileType = 0
	FileTypeRegular  FileType = 1
	FileTypeDir      FileType = 2
	FileTypeCharDev  FileType = 3
	FileTypeBlockDev FileType = 4
	FileTypeFIFO     FileType = 5
	FileTypeSocket   FileType = 6
	FileTypeSymlink  FileType = 7
)

// DirEntry is a parsed directory entry.
type DirEntry struct {
	Inode    uint32
	Name     string
	FileType FileType // valid only when FeatureIncompatFiletype is set
	Deleted  bool     // true when inode == 0
}

// WalkFunc is the callback type for Walk. Return a non-nil error to stop.
type WalkFunc func(path string, entry *DirEntry, ino *Inode) error

// dirEntryHeaderSize is the fixed part of a directory entry (before the name).
const dirEntryHeaderSize = 8

// ReadDir returns the entries of directory dirIno, including those with a zero
// inode number when includeDeleted is set.
//
// The directory is read one block at a time. Entries never span a block, so one
// that will not read costs its own entries and none of those after it. What was
// recovered is returned with a *DirReadError, a *DirParseError or both.
func (fs *FS) ReadDir(dirIno *Inode, includeDeleted bool) ([]*DirEntry, error) {
	if !dirIno.IsDir() {
		return nil, fmt.Errorf("extfs: inode is not a directory (mode 0x%04X)", dirIno.Mode)
	}
	rd, err := fs.ReadInodeData(dirIno)
	if err != nil {
		return nil, err
	}
	hasFiletype := fs.sb.FeatureIncompat&FeatureIncompatFiletype != 0
	if dirIno.Flags&InodeFlagInline != 0 {
		return fs.readInlineDir(dirIno, hasFiletype, includeDeleted)
	}
	bs := int64(fs.blkSize)
	size := dirIno.Size
	var lost DirReadError
	most, holder := int64(fs.sb.BlocksCount)*bs, "volume" //nolint:gosec // parseSuperblock bounds the count
	if held := fs.size - fs.off; fs.size > 0 && held < most {
		most, holder = held, "image"
	}
	if size > most {
		lost.add(size-most, fmt.Errorf("the directory's size of %d bytes is more than the %s holds", size, holder))
		size = most
	}

	var entries []*DirEntry
	var badBlocks []int64
	buf := make([]byte, fs.blkSize)
	for blk := int64(0); blk*bs < size; {
		sp := rd.resolveBlock(blk)
		next := blk + 1
		if sp.err != nil {
			next = max(sp.first+sp.count, next)
			if sp.count == 0 {
				next = (size + bs - 1) / bs // nothing after an impossible block number is addressable
			}
		}
		want := min(next*bs, size) - blk*bs
		off := blk * bs
		blk = next
		switch {
		case sp.err != nil:
			lost.add(want, sp.err)
			continue
		case sp.phys == 0:
			lost.add(want, errDirHole)
			continue
		}
		if err := fs.checkBlock(sp.phys); err != nil {
			lost.add(want, &BlockReadError{BlockNum: sp.phys, Lost: 1, Err: err})
			continue
		}
		n, err := fs.readAtN(fs.blockOffset(sp.phys), buf[:want])
		got, sound := parseDirBlock(buf[:n], hasFiletype, includeDeleted)
		entries = append(entries, got...)
		lost.Recovered += int64(n)
		if err != nil {
			// The chain of the part that read runs into the part that did not.
			lost.add(want-int64(n), &BlockReadError{BlockNum: sp.phys, Lost: 1, Err: err})
			continue
		}
		if !sound || !fs.dirBlockOK(dirIno, buf[:want]) {
			badBlocks = append(badBlocks, off)
		}
	}
	return entries, dirErrors(&lost, badBlocks)
}

// dirTailSize is the size of the unused entry at the end of a directory block
// that holds the block's sum.
const dirTailSize = 12

// dirBlockOK checks a directory block against its sum, when it has one. A block
// of the hash index has none here, and holds no names.
func (fs *FS) dirBlockOK(dir *Inode, blk []byte) bool {
	if !fs.sb.hasChecksums() || len(blk) != fs.blkSize {
		return true
	}
	tail := blk[len(blk)-dirTailSize:]
	if !bytes.Equal(tail[:8], []byte{0, 0, 0, 0, dirTailSize, 0, 0, 0xDE}) {
		return true
	}
	sum := crc32c(fs.sb.inodeSeed(dir.Number, dir.Generation), blk[:len(blk)-dirTailSize])
	return sum == binary.LittleEndian.Uint32(tail[8:])
}

// dirErrors joins what went wrong with a directory, or returns nil.
func dirErrors(lost *DirReadError, badBlocks []int64) error {
	var errs []error
	if lost.Err != nil {
		errs = append(errs, lost)
	}
	if len(badBlocks) > 0 {
		errs = append(errs, &DirParseError{BadBlocks: badBlocks})
	}
	return errors.Join(errs...)
}

// errDirHole reports a directory block with no address. Unlike a file, a
// directory has no holes.
var errDirHole = errors.New("a block of the directory has no address")

// DirReadError reports that parts of a directory's data did not come back. The
// entries parsed out of the rest are returned alongside it, so a caller can tell
// a complete directory from a partially recovered one.
type DirReadError struct {
	// Recovered is how many bytes of the directory's data came back.
	Recovered int64
	// Lost is how many did not.
	Lost int64
	// Err is the first failure.
	Err error
}

func (e *DirReadError) add(lost int64, err error) {
	e.Lost += lost
	if e.Err == nil {
		e.Err = err
	}
}

func (e *DirReadError) Error() string {
	return fmt.Sprintf("extfs: read directory data: %s (%d bytes recovered, %d lost)", e.Err, e.Recovered, e.Lost)
}

func (e *DirReadError) Unwrap() error { return e.Err }

// DirParseError reports directory blocks whose entry chain was malformed or
// whose checksum did not match. The
// entries recovered from the intact blocks are returned alongside it, so a
// caller can tell a complete directory from a partially recovered one.
type DirParseError struct {
	// BadBlocks holds the byte offset within the directory data of each block
	// that is damaged.
	BadBlocks []int64
}

func (e *DirParseError) Error() string {
	return fmt.Sprintf("extfs: %d damaged directory block(s), the first at offset %d",
		len(e.BadBlocks), e.BadBlocks[0])
}

// parseDirBlock parses one directory block, returning its entries and whether
// the entry chain covered the block exactly. A chain that stops short, oversteps
// the block, or holds a malformed record means the block is damaged.
func parseDirBlock(data []byte, hasFiletype, includeDeleted bool) ([]*DirEntry, bool) {
	var entries []*DirEntry
	var off int
	sound := true
	for off+dirEntryHeaderSize <= len(data) {
		inode := binary.LittleEndian.Uint32(data[off : off+4])
		recLen := int(binary.LittleEndian.Uint16(data[off+4 : off+6]))
		if len(data) == 1<<16 && (recLen == 0 || recLen == 1<<16-1) {
			recLen = 1 << 16 // more than the field can hold
		}
		nameLen := int(data[off+6])
		var ft FileType
		if hasFiletype {
			ft = FileType(data[off+7])
		}
		if recLen < dirEntryHeaderSize || off+recLen > len(data) {
			// rec_len cannot be followed: the rest of this block is unparseable.
			return entries, false
		}
		// The name must fit inside its own record, or a corrupt name_len splices
		// bytes out of the entries that follow.
		if nameLen > recLen-dirEntryHeaderSize {
			// An unused record's name is leftover bytes and loses nothing.
			sound = sound && inode == 0
			off += recLen
			continue
		}
		if nameLen > 0 {
			name := string(data[off+dirEntryHeaderSize : off+dirEntryHeaderSize+nameLen])
			deleted := inode == 0
			if !deleted || includeDeleted {
				entries = append(entries, &DirEntry{
					Inode:    inode,
					Name:     name,
					FileType: ft,
					Deleted:  deleted,
				})
			}
		}
		off += recLen
	}
	// A well-formed chain lands exactly on the end of the block.
	return entries, sound && off == len(data)
}

// Walk calls fn for each entry in the live directory tree, before descending
// into it. Entries named "." and ".." are skipped. A directory or inode that
// cannot be read is recorded in the returned issues and the rest of the tree is
// still walked; the error is non-nil only when fn asked to stop.
func (fs *FS) Walk(fn WalkFunc) ([]WalkIssue, error) {
	rootIno, err := fs.ReadInode(RootInodeNum)
	if err != nil {
		return []WalkIssue{{Path: "/", Err: fmt.Errorf("extfs: read root inode: %w", err)}}, nil
	}
	w := &walker{fs: fs, fn: fn, visited: map[uint32]struct{}{RootInodeNum: {}}}
	stopErr := w.walk("", rootIno)
	return w.issues, stopErr
}

// WalkIssue records a path that could not be read or traversed. The rest of the
// tree is still walked.
type WalkIssue struct {
	Path string
	Err  error
}

func (w WalkIssue) String() string {
	path := w.Path
	if path == "" {
		path = "/"
	}
	return fmt.Sprintf("%s: %s", path, w.Err)
}

type walker struct {
	fs      *FS
	fn      WalkFunc
	visited map[uint32]struct{} // directories, by inode number
	issues  []WalkIssue
}

func (w *walker) walk(path string, dirIno *Inode) error {
	// A partially parsed directory still yields the entries from its intact
	// blocks, so record the damage and carry on with what was recovered.
	entries, err := w.fs.ReadDir(dirIno, false)
	if err != nil {
		w.issues = append(w.issues, WalkIssue{Path: path, Err: err})
		if len(entries) == 0 {
			return nil
		}
	}
	for _, e := range entries {
		if e.Name == "." || e.Name == ".." {
			continue
		}
		entryPath := e.Name
		if path != "" {
			entryPath = path + "/" + e.Name
		}
		ino, err := w.fs.ReadInode(e.Inode)
		if err != nil {
			w.issues = append(w.issues, WalkIssue{
				Path: entryPath,
				Err:  fmt.Errorf("extfs: read inode %d: %w", e.Inode, err),
			})
			continue
		}
		if ino.Mode == 0 {
			w.issues = append(w.issues, WalkIssue{
				Path: entryPath,
				Err:  fmt.Errorf("extfs: inode %d is empty, so the file it described is lost", e.Inode),
			})
			continue
		}
		if t := ino.fileType(); e.FileType != FileTypeUnknown && t != e.FileType {
			w.issues = append(w.issues, WalkIssue{
				Path: entryPath,
				Err: fmt.Errorf("extfs: the directory says this is a file of type %d and inode %d says %d, so one of them is damaged",
					e.FileType, e.Inode, t),
			})
		}
		if ino.BadChecksum {
			w.issues = append(w.issues, WalkIssue{
				Path: entryPath,
				Err:  fmt.Errorf("extfs: inode %d does not match its checksum, so what it says about the file can be wrong", e.Inode),
			})
		}
		if err := w.fn(entryPath, e, ino); err != nil {
			return err
		}
		if ino.IsDir() {
			if _, seen := w.visited[e.Inode]; seen {
				w.issues = append(w.issues, WalkIssue{
					Path: entryPath,
					Err:  fmt.Errorf("extfs: directory inode %d is also listed elsewhere, so this entry is a loop or a duplicate", e.Inode),
				})
				continue
			}
			w.visited[e.Inode] = struct{}{}
			if err := w.walk(entryPath, ino); err != nil {
				return err
			}
		}
	}
	return nil
}

// fileType is the directory entry type the inode's mode corresponds to.
func (ino *Inode) fileType() FileType {
	switch ino.Mode >> 12 {
	case 0x8:
		return FileTypeRegular
	case 0x4:
		return FileTypeDir
	case 0x2:
		return FileTypeCharDev
	case 0x6:
		return FileTypeBlockDev
	case 0x1:
		return FileTypeFIFO
	case 0xC:
		return FileTypeSocket
	case 0xA:
		return FileTypeSymlink
	}
	return FileTypeUnknown
}

// Open walks the directory tree and returns a streaming reader for the file at
// path. It returns the concrete type so a caller that can record the holes can
// call Fill on it.
func (fs *FS) Open(path string) (*InodeReader, error) {
	rootIno, err := fs.ReadInode(RootInodeNum)
	if err != nil {
		return nil, fmt.Errorf("extfs: read root inode: %w", err)
	}
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return nil, errors.New("extfs: empty path")
	}
	return fs.openFrom(rootIno, strings.Split(trimmed, "/"))
}

func (fs *FS) openFrom(dirIno *Inode, parts []string) (*InodeReader, error) {
	// Search what was recovered; only report the parse failure if the name is
	// not among the entries that survived.
	entries, readErr := fs.ReadDir(dirIno, false)
	if readErr != nil && len(entries) == 0 {
		return nil, readErr
	}
	for _, e := range entries {
		if e.Name != parts[0] {
			continue
		}
		ino, err := fs.ReadInode(e.Inode)
		if err != nil {
			return nil, fmt.Errorf("extfs: read inode %d: %w", e.Inode, err)
		}
		if len(parts) == 1 {
			if !ino.IsRegular() {
				return nil, fmt.Errorf("extfs: %q is not a regular file", parts[0])
			}
			return fs.ReadInodeData(ino)
		}
		if !ino.IsDir() {
			return nil, fmt.Errorf("extfs: %q is not a directory", parts[0])
		}
		return fs.openFrom(ino, parts[1:])
	}
	if readErr != nil {
		return nil, fmt.Errorf("extfs: %q not found in the recovered part of the directory: %w", parts[0], readErr)
	}
	return nil, fmt.Errorf("extfs: %q not found", parts[0])
}
