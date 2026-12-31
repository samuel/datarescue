package extfs

import (
	"encoding/binary"
	"errors"
)

// inlineBlockSize is how much of an inline file is where the block pointers
// would be.
const inlineBlockSize = 60

// errInlineCut reports an inline file whose second part was not found.
var errInlineCut = errors.New("extfs: the inode does not hold as much inline data as the file's size")

// inlineData collects the contents an inode holds itself: the first 60 bytes in
// place of its block pointers, and the rest in the extended attribute
// "system.data" after its fixed fields.
func inlineData(raw []byte) []byte {
	const (
		attrMagic   = 0xEA020000
		entrySize   = 16
		indexSystem = 7
	)
	data := append([]byte(nil), raw[40:40+inlineBlockSize]...)
	start := inodeRawMinSize + extraSize(raw)
	if start == inodeRawMinSize || start+4 > len(raw) || binary.LittleEndian.Uint32(raw[start:]) != attrMagic {
		return data
	}
	attrs := raw[start+4:]
	for off := 0; off+entrySize <= len(attrs); {
		e := attrs[off:]
		nameLen := int(e[0])
		if binary.LittleEndian.Uint32(e) == 0 || entrySize+nameLen > len(e) {
			break
		}
		if e[1] == indexSystem && string(e[entrySize:entrySize+nameLen]) == "data" {
			at := int64(binary.LittleEndian.Uint16(e[2:]))
			size := int64(binary.LittleEndian.Uint32(e[8:]))
			if at+size <= int64(len(attrs)) {
				data = append(data, attrs[at:at+size]...)
			}
			break
		}
		off += (entrySize + nameLen + 3) &^ 3
	}
	return data
}

// readInlineDir parses a directory stored in its inode. The parent's inode
// number stands in for the "." and ".." entries, and each of the two parts has
// its own chain of entries.
func (fs *FS) readInlineDir(dir *Inode, hasFiletype, includeDeleted bool) ([]*DirEntry, error) {
	const parentSize = 4
	data := dir.inline[:min(max(dir.Size, 0), int64(len(dir.inline)))]
	var lost DirReadError
	if short := dir.Size - int64(len(data)); short != 0 {
		lost.add(short, errInlineCut)
	}
	lost.Recovered = int64(len(data))
	var entries []*DirEntry
	var bad []int64
	for _, part := range [][2]int{{parentSize, inlineBlockSize}, {inlineBlockSize, len(data)}} {
		from, to := part[0], min(part[1], len(data))
		if from >= to {
			continue
		}
		got, sound := parseDirBlock(data[from:to], hasFiletype, includeDeleted)
		entries = append(entries, got...)
		if !sound {
			bad = append(bad, int64(from))
		}
	}
	return entries, dirErrors(&lost, bad)
}
