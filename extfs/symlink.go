package extfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// ReadLink returns a symlink's target. A target under 60 bytes is kept in the
// inode, in place of the block pointers, and a longer one in a data block.
func (fs *FS) ReadLink(ino *Inode) (string, error) {
	if !ino.IsSymlink() {
		return "", errors.New("extfs: not a symlink")
	}
	if ino.Size <= 0 || ino.Size > int64(fs.blkSize) {
		return "", fmt.Errorf("extfs: a symlink target cannot be %d bytes", ino.Size)
	}
	if ino.Flags&InodeFlagInline != 0 && ino.Size > int64(len(ino.inline)) {
		return "", errInlineCut
	}
	// An extended attribute block is counted in Blocks and holds no data.
	blocks := int64(ino.Blocks)
	if ino.FileACL != 0 {
		blocks -= int64(fs.blkSize) / 512
	}
	var target []byte
	if ino.Flags&(InodeFlagExtents|InodeFlagInline) == 0 && blocks <= 0 && ino.Size < int64(binary.Size(ino.Block)) {
		target = ino.rawBlock()[:ino.Size]
	} else {
		r, err := fs.ReadInodeData(ino)
		if err != nil {
			return "", err
		}
		if target, err = io.ReadAll(r); err != nil {
			return "", fmt.Errorf("extfs: read symlink target: %w", err)
		}
	}
	if bytes.IndexByte(target, 0) >= 0 {
		return "", errors.New("extfs: the symlink target is damaged")
	}
	return string(target), nil
}
