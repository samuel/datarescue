package cuebin

import (
	"bytes"
	"encoding/binary"
	"strings"

	"samuelks.com/datarescue/cdrom"
	"samuelks.com/datarescue/iso"
)

var syncPattern = [12]byte{0x00, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x00}

// edcTable is the CD-ROM CRC-32/CD lookup table (polynomial 0xD8018001).
var edcTable = func() [256]uint32 {
	var t [256]uint32
	for i := range 256 {
		edc := uint32(i)
		for range 8 {
			if edc&1 != 0 {
				edc = (edc >> 1) ^ 0xD8018001
			} else {
				edc >>= 1
			}
		}
		t[i] = edc
	}
	return t
}()

func computeEDC(b []byte) uint32 {
	var edc uint32
	for _, x := range b {
		edc = (edc >> 8) ^ edcTable[(edc^uint32(x))&0xFF]
	}
	return edc
}

// edcMatches reports whether the EDC stored after the first n bytes of b
// agrees with them.
func edcMatches(b []byte, n int) bool {
	return computeEDC(b[:n]) == binary.LittleEndian.Uint32(b[n:n+4])
}

const (
	// rawHeaderSize is the sync pattern and header of a raw sector.
	rawHeaderSize = 16
	// mode2Size is what a Mode 2 sector holds after its header.
	mode2Size     = 2336
	subheaderSize = 8
)

// sectorKind is what a sector's own header says it is.
type sectorKind int

const (
	// kindUnknown is a sector with no header to go by, such as one that is all
	// zeros.
	kindUnknown sectorKind = iota
	kindMode1
	kindForm1
	kindForm2
	// kindFormless is a Mode 2 sector with no XA subheader: one of a disc that
	// does not use them, or one whose subheader is damaged.
	kindFormless
)

// edcResult is the outcome of checking a sector's EDC.
type edcResult int

const (
	// edcNone is a sector with nothing to check: it records no EDC, or it is
	// all zeros, which agree with an EDC of zero.
	edcNone edcResult = iota
	edcGood
	edcBad
)

func edcOf(good bool) edcResult {
	if good {
		return edcGood
	}
	return edcBad
}

// checkSector identifies a data sector and checks its EDC. mode is the track's,
// which settles what a sector with a damaged header is.
func checkSector(sector []byte, mode string) (sectorKind, edcResult) {
	if allZero(sector) {
		return kindUnknown, edcNone
	}
	mode = strings.ToUpper(mode)
	switch len(sector) {
	case cdrom.RawSectorSize:
		// A sector can be in another mode than its track, but only its EDC
		// proves it: the mode byte alone may be what is damaged.
		mode1 := edcMatches(sector, rawHeaderSize+iso.UserDataSize)
		if strings.HasPrefix(mode, "MODE1") {
			if !mode1 && sector[15] == 2 {
				if kind, edc := checkMode2(sector[rawHeaderSize:]); edc == edcGood {
					return kind, edc
				}
			}
			return kindMode1, edcOf(mode1)
		}
		if mode1 && sector[15] == 1 {
			return kindMode1, edcGood
		}
		if [12]byte(sector[:12]) != syncPattern {
			return kindUnknown, edcNone
		}
		return checkMode2(sector[rawHeaderSize:])
	case mode2Size:
		return checkMode2(sector)
	}
	return kindUnknown, edcNone
}

// checkMode2 is checkSector for what follows a Mode 2 sector's header.
func checkMode2(b []byte) (sectorKind, edcResult) {
	if !bytes.Equal(b[:4], b[4:8]) {
		return kindFormless, edcNone
	}
	const (
		submode   = 2
		form2Flag = 0x20
	)
	if b[submode]&form2Flag != 0 {
		const covered = subheaderSize + iso.Form2DataSize
		// The EDC is optional in Form 2, and zero when it is left out.
		if binary.LittleEndian.Uint32(b[covered:]) == 0 {
			return kindForm2, edcNone
		}
		return kindForm2, edcOf(edcMatches(b, covered))
	}
	good := edcMatches(b, subheaderSize+iso.UserDataSize)
	if !good && allZero(b[:subheaderSize]) {
		// Plain data can begin with zeros too.
		return kindFormless, edcNone
	}
	return kindForm1, edcOf(good)
}

func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}
