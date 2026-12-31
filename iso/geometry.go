package iso

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
)

// Sector geometry. A CD sector occupies 2352 bytes on the medium: a 12-byte
// sync pattern, a 4-byte header, the user data, and an EDC/ECC trailer that
// belongs to the medium and not to the file. A Mode 2 sector on a CD-ROM XA
// disc has an 8-byte subheader before the user data, and says there which of
// two forms it has: Form 1 holds 2048 bytes and Form 2, which has no error
// correction, holds 2324. A cooked image holds only the user data.
const (
	// UserDataSize is the payload of a Mode 1 or Mode 2 Form 1 sector, and so
	// also the sector size of a cooked image.
	UserDataSize = 2048
	// Form2DataSize is the payload of a Mode 2 Form 2 sector.
	Form2DataSize = 2324
	// RawSectorSize is a sector as the medium carries it.
	RawSectorSize = 2352
	// Mode2SectorSize is a Mode 2 sector without its sync pattern and header.
	Mode2SectorSize = 2336

	subheaderSize = 8
)

// Geometry is the shape of an image's sectors.
type Geometry struct {
	SectorSize int // as the image stores a sector
	DataOffset int // where that sector's user data starts
	XA         bool
}

// geometries are the image shapes this package reads, in the order a probe
// tries them.
var geometries = []Geometry{
	{SectorSize: UserDataSize},
	{SectorSize: RawSectorSize, DataOffset: 16},
	{SectorSize: RawSectorSize, DataOffset: 16 + subheaderSize, XA: true},
	{SectorSize: Mode2SectorSize, DataOffset: subheaderSize, XA: true},
}

// SectorSizes are the sector sizes this package reads.
var SectorSizes = []int{UserDataSize, RawSectorSize, Mode2SectorSize}

// Geometries returns the shapes an image with sectors of sectorSize bytes can
// have. A raw sector's data starts at one of two places depending on its mode,
// and a wrong choice shifts every byte of every file, so a caller has to find
// a known structure at one of them.
func Geometries(sectorSize int) ([]Geometry, error) {
	var out []Geometry
	for _, g := range geometries {
		if g.SectorSize == sectorSize {
			out = append(out, g)
		}
	}
	if out == nil {
		return nil, fmt.Errorf("iso: unsupported sector size %d", sectorSize)
	}
	return out, nil
}

// ErrSectorForm reports a sector whose form is not the one its file is
// recorded in. The two forms hold different amounts of data, so the file's
// bytes from there on cannot be placed.
var ErrSectorForm = errors.New("iso: the sector is in a different Mode 2 form than its file, " +
	"so the file mixes data and audio or video sectors")

// checkForm compares a sector's subheader with the form expected of it. The
// subheader is recorded twice, and copies that disagree say nothing. Neither
// does one of zeros, which is what a zero-filled sector has.
func checkForm(subheader []byte, form2 bool) error {
	if !bytes.Equal(subheader[:4], subheader[4:8]) || [4]byte(subheader[:4]) == [4]byte{} {
		return nil
	}
	if (subheader[2]&submodeForm2 != 0) != form2 {
		return ErrSectorForm
	}
	return nil
}

// submodeForm2 is the bit of the subheader's submode byte set in Form 2.
const submodeForm2 = 0x20

// CD-ROM XA attributes in a directory record's System Use area.
const (
	xaRecordSize  = 14
	xaForm2       = 0x1000
	xaInterleaved = 0x2000
)

// xaAttributes returns the CD-ROM XA attributes of a directory record, or 0
// when it carries none.
func xaAttributes(rec []byte, nameLen int) uint16 {
	start := 33 + nameLen
	start += start % 2
	if len(rec) < start+xaRecordSize {
		return 0
	}
	xa := rec[start : start+xaRecordSize]
	// The five reserved bytes are zero, which tells the record from text that
	// happens to hold the signature.
	if string(xa[6:8]) != "XA" || slices.ContainsFunc(xa[9:14], func(b byte) bool { return b != 0 }) {
		return 0
	}
	return uint16(xa[4])<<8 | uint16(xa[5])
}
