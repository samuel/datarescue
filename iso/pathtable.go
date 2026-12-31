package iso

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// pathTableLocation is where one tree's path tables are. Each lists every
// directory with its location, name and parent, apart from the directories
// themselves, so it finds what a lost directory sector held.
type pathTableLocation struct {
	size int64
	// little and big hold the sector of the table in that byte order and of its
	// optional copy, 0 for a copy that does not exist.
	little, big [2]int64
}

func parsePathTableLocation(vd []byte) pathTableLocation {
	return pathTableLocation{
		size:   int64(binary.LittleEndian.Uint32(vd[132:])),
		little: [2]int64{int64(binary.LittleEndian.Uint32(vd[140:])), int64(binary.LittleEndian.Uint32(vd[144:]))},
		big:    [2]int64{int64(binary.BigEndian.Uint32(vd[148:])), int64(binary.BigEndian.Uint32(vd[152:]))},
	}
}

// pathRecord is one path table entry.
type pathRecord struct {
	lba    int64
	parent int // 1-based index of the parent's record
	name   string
}

// maxPathTable bounds the table, whose size comes off the disc. A parent is a
// 16-bit number, so no table has a use for more directories than that.
const maxPathTable = 1 << 22

// pathTable returns the records of the tree being read, from the copy that
// yields the most.
func (r *Reader) pathTable(joliet bool) []pathRecord {
	i, loc := 0, r.pathTables
	if joliet {
		i, loc = 1, r.jolietPathTables
	}
	r.pathOnce[i].Do(func() {
		for _, c := range []struct {
			lba   int64
			order binary.ByteOrder
		}{
			{loc.little[0], binary.LittleEndian},
			{loc.big[0], binary.BigEndian},
			{loc.little[1], binary.LittleEndian},
			{loc.big[1], binary.BigEndian},
		} {
			if c.lba == 0 {
				continue
			}
			recs, whole := r.readPathTable(c.lba, min(loc.size, maxPathTable), c.order, joliet)
			if len(recs) > len(r.pathRecords[i]) {
				r.pathRecords[i] = recs
			}
			if whole {
				break
			}
		}
	})
	return r.pathRecords[i]
}

// readPathTable reads one copy. Its records vary in length, so nothing after a
// lost sector can be placed.
func (r *Reader) readPathTable(lba, size int64, order binary.ByteOrder, joliet bool) (recs []pathRecord, whole bool) {
	var data []byte
	whole = true
	for ; int64(len(data)) < size; lba++ {
		sec, err := r.ReadSector(lba)
		if err != nil {
			whole = false
			break
		}
		data = append(data, sec...)
	}
	data = data[:min(int64(len(data)), size)]
	for len(data) >= 8 {
		n := int(data[0])
		if n == 0 || 8+n > len(data) {
			return recs, false
		}
		name := string(data[8 : 8+n])
		if joliet {
			name = decodeUCS2(data[8 : 8+n])
		}
		recs = append(recs, pathRecord{
			lba:    int64(order.Uint32(data[2:])) + int64(data[1]),
			parent: int(order.Uint16(data[6:])),
			name:   name,
		})
		data = data[min(8+n+n%2, len(data)):]
	}
	return recs, whole
}

// recoverSubdirs passes on the subdirectories the path table lists for a
// damaged directory and the directory itself did not.
func (d *dirWalk) recoverSubdirs(lba int64) error {
	w := d.w
	recs := w.r.pathTable(w.joliet)
	for i, rec := range recs {
		if i == 0 || rec.parent < 1 || rec.parent > len(recs) || recs[rec.parent-1].lba != lba || d.subdirs[rec.lba] {
			continue
		}
		if rec.name == "" || strings.ContainsAny(rec.name, "/\x00") || w.visited[rec.lba] {
			continue
		}
		d.subdirs[rec.lba] = true
		e := DirEntry{IsDir: true, StartLBA: rec.lba, Path: d.path + rec.name + "/"}
		size, err := w.r.dirSize(rec.lba)
		if errors.Is(err, errNotDirectory) {
			d.issue("directory %s: the path table puts %q at sector %d, which does not hold a directory", d.path, rec.name, rec.lba)
			continue
		}
		e.Size = size
		e.Mode = entryMode(e)
		d.w.issue("directory %s: found %q in the path table", d.path, rec.name)
		descend, err := d.emit(e)
		if err != nil {
			return err
		}
		if descend {
			if err := w.walkDir(rec.lba, size, e.Path, d.depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

var errNotDirectory = errors.New("iso: not the start of a directory")

// dirSize is a directory's length from its own first record. When that will not
// read, the error comes with the one sector a directory is certain to have.
func (r *Reader) dirSize(lba int64) (int64, error) {
	sec, err := r.ReadSector(lba)
	if err != nil {
		return UserDataSize, err
	}
	if len(sec) < minRecord || int(sec[0]) < minRecord || sec[32] != 1 || sec[33] != 0x00 {
		return 0, fmt.Errorf("%w: sector %d", errNotDirectory, lba)
	}
	return int64(binary.LittleEndian.Uint32(sec[10:14])), nil
}
