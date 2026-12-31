package udf

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"
)

var le = binary.LittleEndian

// Descriptor tag identifiers.
const (
	tagPrimaryVolume    = 1
	tagAnchor           = 2
	tagVolumePointer    = 3
	tagPartition        = 5
	tagLogicalVolume    = 6
	tagTerminating      = 8
	tagFileSet          = 256
	tagFileIdentifier   = 257
	tagAllocationExtent = 258
	tagFileEntry        = 261
	tagExtendedEntry    = 266
)

const tagSize = 16

// crcTable is for CRC-16/XMODEM, polynomial 0x1021.
var crcTable = func() (t [256]uint16) {
	for i := range t {
		c := uint16(i) << 8 //nolint:gosec // the table has 256 entries
		for range 8 {
			if c&0x8000 != 0 {
				c = c<<1 ^ 0x1021
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return t
}()

func crc16(b []byte) uint16 {
	var c uint16
	for _, x := range b {
		c = c<<8 ^ crcTable[byte(c>>8)^x]
	}
	return c
}

var errTag = errors.New("udf: no valid descriptor")

// checkTag verifies the descriptor at the start of b and returns its
// identifier. The CRC may cover less than the whole descriptor.
func checkTag(b []byte) (uint16, error) {
	if len(b) < tagSize {
		return 0, errTag
	}
	var sum byte
	for i, x := range b[:tagSize] {
		if i != 4 {
			sum += x
		}
	}
	id := le.Uint16(b)
	if id == 0 || sum != b[4] {
		return 0, errTag
	}
	n := int(le.Uint16(b[10:]))
	if tagSize+n > len(b) || crc16(b[tagSize:tagSize+n]) != le.Uint16(b[8:]) {
		return 0, fmt.Errorf("%w: the CRC of descriptor type %d does not match", errTag, id)
	}
	return id, nil
}

// address is a block within a partition of the logical volume.
type address struct {
	block uint32
	part  uint16
}

func (a address) String() string { return fmt.Sprintf("block %d of partition %d", a.block, a.part) }

// The type of an extent, in the top two bits of its length.
const (
	extentRecorded = iota
	extentAllocated
	extentSparse
	extentContinues // the descriptors go on in the block it names
)

// allocation is one allocation descriptor.
type allocation struct {
	kind   int
	length int64
	at     address
}

func makeAllocation(length uint32, at address) allocation {
	return allocation{kind: int(length >> 30), length: int64(length & (1<<30 - 1)), at: at}
}

// longAD decodes the 16-byte allocation descriptor that names its partition.
func longAD(b []byte) allocation {
	return makeAllocation(le.Uint32(b), address{block: le.Uint32(b[4:]), part: le.Uint16(b[8:])})
}

// decodeCS0 decodes OSTA compressed Unicode: a byte giving the size of a
// character, then the characters.
func decodeCS0(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	id, b := b[0], b[1:]
	switch id {
	case 8, 254:
		r := make([]rune, len(b))
		for i, c := range b {
			r[i] = rune(c)
		}
		return string(r)
	case 16, 255:
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = binary.BigEndian.Uint16(b[2*i:])
		}
		return string(utf16.Decode(u))
	}
	return ""
}

// decodeDString decodes a fixed-size field whose last byte is the length used.
func decodeDString(b []byte) string {
	n := min(int(b[len(b)-1]), len(b)-1)
	return strings.TrimRight(decodeCS0(b[:n]), "\x00")
}

// identifier returns the name in a 32-byte entity identifier.
func identifier(b []byte) string { return strings.TrimRight(string(b[1:24]), "\x00") }

// decodeTime decodes a timestamp, returning the zero time for one that names no
// real date. A time with no zone recorded is read as UTC.
func decodeTime(b []byte) time.Time {
	year, month, day := int(int16(le.Uint16(b[2:]))), int(b[4]), int(b[5]) //nolint:gosec // the field is signed on disk
	hour, minute, sec := int(b[6]), int(b[7]), int(b[8])
	if year < 1 || year > 9999 || month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || sec > 59 {
		return time.Time{}
	}
	loc := time.UTC
	// The low 12 bits are a signed count of minutes, -2047 for none.
	if tz := int(int16(le.Uint16(b)<<4) >> 4); tz >= -1440 && tz <= 1440 && tz != 0 { //nolint:gosec // see above
		loc = time.FixedZone("", tz*60)
	}
	nsec := (int(b[9])*10000 + int(b[10])*100 + int(b[11])) * 1000
	if nsec > 999999999 {
		nsec = 0
	}
	t := time.Date(year, time.Month(month), day, hour, minute, sec, nsec, loc)
	if t.Day() != day {
		return time.Time{}
	}
	return t
}
