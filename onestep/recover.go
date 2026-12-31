package onestep

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"slices"
)

// sectorSize is the unit a failed read is retried in.
const sectorSize = 512

// findContainer searches a disk for the catalog's member directory, for a
// header whose catalog offset is lost or wrong. The magic number is only a
// hint: the directory behind it has to decode.
func findContainer(d *diskFile) (int64, bool) {
	const (
		window  = 1 << 16
		overlap = 3
	)
	magic := binary.LittleEndian.AppendUint32(nil, containerMagic)
	buf := make([]byte, window)
	for off := int64(HeaderSize); off < d.size; {
		n, err := d.r.ReadAt(buf, off)
		for i := 0; ; i++ {
			j := bytes.Index(buf[i:n], magic)
			if j < 0 {
				break
			}
			i += j
			if _, err := readContainer(d.r, off+int64(i), d.size); err == nil {
				return off + int64(i), true
			}
		}
		if n == window {
			off += window - overlap
			continue
		}
		if err == nil {
			break
		}
		off = nextSector(off + int64(n))
	}
	return 0, false
}

func nextSector(off int64) int64 { return (off/sectorSize + 1) * sectorSize }

// chooseCatalog picks the disk the catalog is read from. A header that names a
// catalog decides it. Failing that, the disks whose headers are damaged are
// searched for one.
func (a *Archive) chooseCatalog() *diskFile {
	var found *diskFile
	for _, d := range a.disks {
		if d.header.CatalogOffset == 0 {
			continue
		}
		if found != nil {
			a.diags.add(DiagDiskMismatch, "%s and %s both carry a catalog; using %s",
				found.source.Path, d.source.Path, found.source.Path)
			continue
		}
		found = d
	}
	if found != nil {
		return found
	}
	var suspects []*diskFile
	for _, d := range a.disks {
		if d.headerLost || d.offsetBad {
			suspects = append(suspects, d)
		}
	}
	for _, d := range suspects {
		if off, ok := findContainer(d); ok {
			a.diags.add(DiagDirectoryScan, "%s: found the catalog by searching, at %d", d.source.Path, off)
			d.setCatalog(off)
			return d
		}
	}
	// The directory itself may be damaged, which leaves the tables to scan for.
	for _, d := range suspects {
		if a.holdsTables(d) {
			d.header.CatalogOffset = HeaderSize
			return d
		}
	}
	return nil
}

// numberDisks works out which disk of the set each damaged header belonged to.
// The numbers no other disk has are the candidates, and a disk is given one
// when its data agrees with the chunks the catalog puts there.
func (a *Archive) numberDisks() {
	var lost []*diskFile
	taken := map[int]bool{}
	for _, d := range a.disks {
		switch {
		case d.headerLost:
			lost = append(lost, d)
		case !d.excluded:
			taken[d.header.Disk] = true
		}
	}
	if len(lost) == 0 {
		return
	}
	chunks := map[int][]*Chunk{}
	var last int
	for i := range a.cat.chunks {
		c := &a.cat.chunks[i]
		chunks[c.Disk] = append(chunks[c.Disk], c)
		last = max(last, c.Disk)
	}
	var free []int
	for n := range chunks {
		if n > 0 && !taken[n] {
			free = append(free, n)
		}
	}
	slices.Sort(free)

	assign := func(d *diskFile, n int, why string) {
		d.header.Disk, d.numbered = n, true
		free = slices.DeleteFunc(free, func(m int) bool { return m == n })
		a.diags.add(DiagHeaderLost, "%s: its header is damaged; it is taken as disk %d, %s", d.source.Path, n, why)
	}
	// The catalog goes on the last disk of a set, which can hold no data.
	if a.catDisk.headerLost {
		if taken[last] || a.catDisk.holds(chunks[last]) == matchNo {
			last = max(last+1, a.cat.job.Disks)
		}
		if !taken[last] {
			assign(a.catDisk, last, "the last, since it carries the catalog")
		}
	}
	for _, d := range lost {
		if d.numbered {
			continue
		}
		for _, n := range free {
			if d.holds(chunks[n]) == matchYes {
				assign(d, n, "whose data it holds")
				break
			}
		}
	}
	// What is left cannot be checked by content, so only elimination settles it.
	left := slices.DeleteFunc(slices.Clone(lost), func(d *diskFile) bool { return d.numbered })
	if len(left) == 1 && len(free) == 1 && left[0].holds(chunks[free[0]]) == matchUnknown {
		assign(left[0], free[0], "the only one missing")
		return
	}
	for _, d := range left {
		d.excluded = true
		a.diags.add(DiagHeaderLost, "%s: its header is damaged and which disk of the set it is could not be worked out, so it is not used", d.source.Path)
	}
}

type match uint8

const (
	matchUnknown match = iota
	matchYes
	matchNo
)

// maxMatchChunks bounds how many chunks are tried when a disk's data is
// checked against the catalog.
const maxMatchChunks = 16

// holds tests whether the disk holds the given chunks, by the checksums the
// catalog records for them. A chunk with no checksum still says something when
// it is compressed, since other data does not expand to its exact size.
func (d *diskFile) holds(chunks []*Chunk) match {
	result := matchUnknown
	var tried int
	for _, c := range chunks {
		if c.lost || c.Empty() || c.Level != LevelDeflate && !c.HasChecksum() ||
			c.Offset < HeaderSize || c.CompSize <= 0 || c.CompSize > 2*ChunkSize || c.OrigSize > ChunkSize {
			continue
		}
		if tried++; tried > maxMatchChunks {
			break
		}
		raw := make([]byte, c.CompSize)
		if n, _ := d.r.ReadAt(raw, c.Offset); int64(n) < c.CompSize {
			continue // it did not read, which says nothing
		}
		var r io.Reader = bytes.NewReader(raw)
		if c.Level == LevelDeflate {
			r = inflate(r)
		}
		data, _ := io.ReadAll(io.LimitReader(r, c.OrigSize)) //nolint:errcheck // a failure shows as a short read
		if int64(len(data)) == c.OrigSize && (!c.HasChecksum() || ^crc32.ChecksumIEEE(data) == c.Checksum) {
			return matchYes
		}
		result = matchNo
	}
	return result
}

// addLostFiles lists the files the chunk table refers to and the file table has
// no usable row for. Their chunks are intact, so everything but the name, the
// directory and the date comes back.
func (a *Archive) addLostFiles() {
	known := make(map[int]bool, len(a.cat.files))
	for i := range a.cat.files {
		known[a.cat.files[i].Serial] = true
	}
	var lost []int
	for i := range a.cat.chunks {
		if s := a.cat.chunks[i].File; !known[s] {
			known[s] = true
			lost = append(lost, s)
		}
	}
	slices.Sort(lost)
	for _, s := range lost {
		name := fmt.Sprintf("file-%08d.bin", s)
		a.cat.files = append(a.cat.files, File{Serial: s, Name: name, Path: name, NameLost: true, sizeLost: true})
	}
	if len(lost) > 0 {
		a.diags.add(DiagTableDamaged,
			"the catalog has no usable row for %d file(s) whose data it describes; they are listed as file-NNNNNNNN.bin", len(lost))
	}
}
