// Package testgpt builds small images with a GUID partition table.
package testgpt

import (
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"strings"
	"unicode/utf16"
)

const (
	entryCount = 128
	entrySize  = 128
)

// Partition is one partition to write.
type Partition struct {
	Name string
	// Type is the partition type's GUID in its usual spelling.
	Type string
	Data []byte
}

// Build returns the image and where each partition starts. The sector size is
// 512 or 4096.
func Build(sectorSize int, parts ...Partition) (img []byte, offsets []int64) {
	arraySectors := entryCount * entrySize / sectorSize
	entries := make([]byte, entryCount*entrySize)
	var data []byte
	first := 2 + arraySectors
	next := first
	for i, p := range parts {
		n := (len(p.Data) + sectorSize - 1) / sectorSize
		e := entries[i*entrySize:]
		guid := parseGUID(p.Type)
		copy(e, guid[:])
		e[16] = byte(i + 1)                                     // the partition's own GUID
		binary.LittleEndian.PutUint64(e[32:], uint64(next))     //nolint:gosec // a small image
		binary.LittleEndian.PutUint64(e[40:], uint64(next+n-1)) //nolint:gosec // a small image
		for j, u := range utf16.Encode([]rune(p.Name)) {
			binary.LittleEndian.PutUint16(e[56+2*j:], u)
		}
		offsets = append(offsets, int64(next*sectorSize))
		data = append(data, p.Data...)
		data = append(data, make([]byte, n*sectorSize-len(p.Data))...)
		next += n
	}
	total := next + arraySectors + 1

	img = make([]byte, total*sectorSize)
	img[446+4] = 0xEE
	binary.LittleEndian.PutUint32(img[446+8:], 1)
	binary.LittleEndian.PutUint32(img[446+12:], uint32(total-1)) //nolint:gosec // a small image
	img[510], img[511] = 0x55, 0xAA
	header := func(self, other, entriesAt int) {
		h := img[self*sectorSize:]
		copy(h, "EFI PART\x00\x00\x01\x00")
		binary.LittleEndian.PutUint32(h[12:], 92)
		binary.LittleEndian.PutUint64(h[24:], uint64(self))   //nolint:gosec // a small image
		binary.LittleEndian.PutUint64(h[32:], uint64(other))  //nolint:gosec // a small image
		binary.LittleEndian.PutUint64(h[40:], uint64(first))  //nolint:gosec // a small image
		binary.LittleEndian.PutUint64(h[48:], uint64(next-1)) //nolint:gosec // a small image
		h[56] = 0xD1
		binary.LittleEndian.PutUint64(h[72:], uint64(entriesAt)) //nolint:gosec // a small image
		binary.LittleEndian.PutUint32(h[80:], entryCount)
		binary.LittleEndian.PutUint32(h[84:], entrySize)
		binary.LittleEndian.PutUint32(h[88:], crc32.ChecksumIEEE(entries))
		binary.LittleEndian.PutUint32(h[16:], crc32.ChecksumIEEE(h[:92]))
		copy(img[entriesAt*sectorSize:], entries)
	}
	header(1, total-1, 2)
	header(total-1, 1, next)
	copy(img[first*sectorSize:], data)
	return img, offsets
}

func parseGUID(s string) (g [16]byte) {
	b, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(b) != len(g) {
		panic("testgpt: bad GUID " + s)
	}
	copy(g[:], b)
	g[0], g[1], g[2], g[3] = b[3], b[2], b[1], b[0]
	g[4], g[5], g[6], g[7] = b[5], b[4], b[7], b[6]
	return g
}
