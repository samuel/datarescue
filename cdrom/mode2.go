package cdrom

import (
	"bytes"
	"errors"
)

// Sector modes, from byte 15 of a raw sector.
const (
	Mode1 = 1
	Mode2 = 2
)

var syncPattern = []byte{0x00, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x00}

// SectorMode returns the mode a raw data sector's header gives, or 0 when it
// has no sync pattern and so no header.
func SectorMode(raw []byte) byte {
	if len(raw) != RawSectorSize || !bytes.Equal(raw[:len(syncPattern)], syncPattern) {
		return 0
	}
	return raw[15]
}

var (
	errNotForm1 = errors.New("the sector is Mode 2 but not Form 1, so it does not hold 2048 bytes")
	errNotMode2 = errors.New("the sector is not Mode 2")
	errNotData  = errors.New("the sector has no data header")
)

// userData returns the 2048 bytes of data a raw sector holds.
func userData(raw []byte) ([]byte, error) {
	const mode1Data = 16
	switch SectorMode(raw) {
	case Mode1:
		return raw[mode1Data : mode1Data+DataSectorSize], nil
	case Mode2:
		return form1Data(raw)
	}
	return nil, errNotData
}

// form1Data returns the 2048 bytes a raw Mode 2 Form 1 sector holds. They
// follow the header and the two copies of the 4-byte subheader.
func form1Data(raw []byte) ([]byte, error) {
	const subheader, data, submode, form2 = 16, 24, 2, 0x20
	if SectorMode(raw) != Mode2 {
		return nil, errNotMode2
	}
	if !bytes.Equal(raw[subheader:subheader+4], raw[subheader+4:data]) || raw[subheader+submode]&form2 != 0 {
		return nil, errNotForm1
	}
	return raw[data : data+DataSectorSize], nil
}
