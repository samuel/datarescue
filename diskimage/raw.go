package diskimage

import (
	"bytes"
	"io"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/iso"
)

// userReader is the user data of an image that holds whole CD sectors.
type userReader struct {
	*io.SectionReader
	geom iso.Geometry
}

// newUserReader returns nil when the image does not hold CD sectors with more
// than their user data.
func newUserReader(ra io.ReaderAt, size int64) *userReader {
	g, ok := rawGeometry(ra, size)
	if !ok {
		return nil
	}
	u := iso.UserData{Image: ra, Geometry: g}
	return &userReader{io.NewSectionReader(u, 0, u.Size(size)), g}
}

// blocks converts a rescue map of the image to one of its user data. What was
// lost of a sector's header or error correction is not in the result.
func (u *userReader) blocks(image []ddrescue.Block) []ddrescue.Block {
	sectorSize := int64(u.geom.SectorSize)
	convert := func(off int64) int64 {
		in := off%sectorSize - int64(u.geom.DataOffset)
		return off/sectorSize*iso.UserDataSize + min(max(in, 0), iso.UserDataSize)
	}
	var out []ddrescue.Block
	for _, b := range image {
		start, end := convert(b.Offset), convert(b.Offset+b.Size)
		if start < end {
			out = append(out, ddrescue.Block{Offset: start, Size: end - start, Status: b.Status})
		}
	}
	return out
}

var syncPattern = []byte{0, 255, 255, 255, 255, 255, 255, 255, 255, 255, 255, 0}

// rawGeometry recognizes an image of 2352- or 2336-byte sectors by what they
// hold besides the user data. Any of them can be lost, so it samples sectors at
// the front and over the whole image.
func rawGeometry(ra io.ReaderAt, size int64) (iso.Geometry, bool) {
	// The mode follows the sync pattern and the address.
	var mode1, mode2 int
	sample(ra, size, iso.RawSectorSize, func(head []byte) {
		if !bytes.Equal(head[:12], syncPattern) {
			return
		}
		switch head[15] {
		case 1:
			mode1++
		case 2:
			mode2++
		}
	})
	if mode1+mode2 > 0 {
		geoms, _ := iso.Geometries(iso.RawSectorSize) //nolint:errcheck // a size it knows
		if mode2 > mode1 {
			return geoms[1], true
		}
		return geoms[0], true
	}

	// Without a sync pattern there is only the subheader, recorded twice. Four
	// equal bytes are more likely to be fill.
	var same, differ int
	sample(ra, size, iso.Mode2SectorSize, func(head []byte) {
		sub := head[:4]
		switch {
		case !bytes.Equal(sub, head[4:8]):
			differ++
		case bytes.Count(sub, sub[:1]) < len(sub):
			same++
		}
	})
	if same > 4*differ {
		geoms, _ := iso.Geometries(iso.Mode2SectorSize) //nolint:errcheck // a size it knows
		return geoms[0], true
	}
	return iso.Geometry{}, false
}

// sample calls fn with the first 16 bytes of some of the image's sectors,
// leaving out the ones that will not read.
func sample(ra io.ReaderAt, size, sectorSize int64, fn func([]byte)) {
	const count = 32
	sectors := size / sectorSize
	var head [16]byte
	read := func(lba int64) {
		if n, _ := ra.ReadAt(head[:], lba*sectorSize); n == len(head) {
			fn(head[:])
		}
	}
	front := min(sectors, count)
	for lba := range front {
		read(lba)
	}
	for i := range min(sectors-front, count) {
		read(front + (sectors-front)/count*i)
	}
}
