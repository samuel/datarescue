package fat

import (
	"strings"
	"unicode/utf16"
)

// cp437High is the upper half of code page 437, the character set of the
// original IBM PC and the one DOS writes short names in by default.
var cp437High = []rune("ÇüéâäàåçêëèïîìÄÅÉæÆôöòûùÿÖÜ¢£¥₧ƒáíóúñÑªº¿⌐¬½¼¡«»" +
	"░▒▓│┤╡╢╖╕╣║╗╝╜╛┐└┴┬├─┼╞╟╚╔╩╦╠═╬╧╨╤╥╙╘╒╓╫╪┘┌█▄▌▐▀" +
	"αßΓπΣσµτΦΘΩδ∞φε∩≡±≥≤⌠⌡÷≈°∙·√ⁿ²■\u00a0")

func decodeCP437(b []byte) string {
	var sb strings.Builder
	for _, c := range b {
		if c < 0x80 {
			sb.WriteByte(c)
			continue
		}
		sb.WriteRune(cp437High[c-0x80])
	}
	return sb.String()
}

// kanjiLeadMarker stands for a first byte of 0xE5, which on disk would mark the
// entry as deleted.
const kanjiLeadMarker = 0x05

// shortName decodes the entry's 8.3 name. first replaces the first byte, which
// a deleted entry has lost; 0 keeps what is on disk.
func (de *RawDirectoryEntry) shortName(first byte) string {
	name := de.Name
	switch {
	case first != 0:
		name[0] = first
	case name[0] == DeletedDirectoryEntryMarker:
		name[0] = '?'
	}
	if name[0] == kanjiLeadMarker {
		name[0] = 0xE5
	}
	s := strings.TrimRight(decodeCP437(name[:]), " ")
	if ext := strings.TrimRight(decodeCP437(de.Extension[:]), " "); ext != "" {
		s += "." + ext
	}
	return s
}

// firstByteFor returns the first name byte that gives the entry the checksum
// its long name records. Every other byte of the name is known, and each value
// of the first gives a different checksum, so exactly one fits.
func (de *RawDirectoryEntry) firstByteFor(checksum byte) byte {
	e := *de
	for b := range 256 {
		e.Name[0] = byte(b)
		if e.NameChecksum() == checksum {
			return byte(b)
		}
	}
	return 0
}

// validShortNameByte reports whether b can begin an 8.3 name.
func validShortNameByte(b byte) bool {
	if b == kanjiLeadMarker || b >= 0x80 {
		return true
	}
	return b > ' ' && (b < 'a' || b > 'z') && !strings.ContainsRune("\"*+,./:;<=>?[\\]|\x7f", rune(b))
}

// maxLongNameParts is how many entries the longest legal long name takes.
const maxLongNameParts = 20

// longName assembles a long name from the entries preceding the short entry it
// belongs to. They are stored last part first.
type longName struct {
	units    []uint16
	checksum byte
	// seq is the number of the last part added; the name is whole at 1.
	seq byte
	// deleted parts have lost their numbers, so only their order and shared
	// checksum hold them together.
	deleted bool
}

func (l *longName) reset() { *l = longName{} }

func (l *longName) empty() bool { return len(l.units) == 0 && l.seq == 0 }

// whole reports whether every part down to the first was seen.
func (l *longName) whole() bool { return l.deleted || l.seq == 1 }

func (l *longName) String() string { return string(utf16.Decode(l.units)) }

// add prepends one part, reporting whether it fits the parts before it. A part
// that does not leaves the name empty.
func (l *longName) add(e *RawDirectoryEntry) bool {
	if e.Name[0] == DeletedDirectoryEntryMarker {
		if !l.deleted || l.checksum != e.CreatedTime10MS {
			*l = longName{deleted: true, checksum: e.CreatedTime10MS}
		}
		l.units = append(e.longNameUnits(), l.units...)
		return true
	}
	seq := e.Name[0] & 0x3F
	first := e.Name[0]&0x40 != 0
	switch {
	case seq == 0 || seq > maxLongNameParts,
		!first && (l.deleted || l.seq == 0 || seq != l.seq-1 || l.checksum != e.CreatedTime10MS):
		l.reset()
		return false
	case first:
		*l = longName{checksum: e.CreatedTime10MS}
	}
	l.seq = seq
	l.units = append(e.longNameUnits(), l.units...)
	return true
}

// longNameUnits returns the up to 13 UTF-16 units a long name entry holds. The
// name ends at a zero or at the 0xFFFF padding, whichever comes first: a
// damaged chain, or a formatter that leaves its tail alone, can lack the zero.
func (de *RawDirectoryEntry) longNameUnits() []uint16 {
	u := []uint16{
		uint16(de.Name[1]) | uint16(de.Name[2])<<8,
		uint16(de.Name[3]) | uint16(de.Name[4])<<8,
		uint16(de.Name[5]) | uint16(de.Name[6])<<8,
		uint16(de.Name[7]) | uint16(de.Extension[0])<<8,
		uint16(de.Extension[1]) | uint16(de.Extension[2])<<8,
		de.CreatedTime,
		de.CreatedDate,
		de.LastAccessDate,
		de.FirstClusterHigh,
		de.LastModifiedTime,
		de.LastModifiedDate,
		uint16(de.FileSize & 0xffff),
		uint16(de.FileSize >> 16),
	}
	for i, c := range u {
		if c == 0 || c == 0xFFFF {
			return u[:i]
		}
	}
	return u
}
