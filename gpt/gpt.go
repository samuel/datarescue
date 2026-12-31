// Package gpt reads GUID partition tables.
//
// A disk has two copies of the table, at its start and at its end. Each is a
// header and an array of entries, both with a CRC-32. The copies are read
// separately and complete each other, a sector at a time.
//
// Format reference: the UEFI specification, chapter 5.
package gpt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"
	"unicode/utf16"

	"samuelks.com/datarescue/mbr"
)

// ErrNotGPT reports that the disk has no GUID partition table, as opposed to
// one that is damaged.
var ErrNotGPT = errors.New("gpt: no GUID partition table")

const (
	signature = "EFI PART"
	// headerSize is how much of a header is defined.
	headerSize = 92
	// minEntrySize is the size of an entry on every disk so far. The format
	// allows larger ones.
	minEntrySize = 128
	maxEntrySize = 4096
	// maxEntries is far more than any disk has. 128 is what is written.
	maxEntries     = 4096
	defaultEntries = 128
)

// GUID is an identifier as it is stored, with its first three fields
// little-endian.
type GUID [16]byte

func (g GUID) String() string {
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		binary.LittleEndian.Uint32(g[0:]), binary.LittleEndian.Uint16(g[4:]), binary.LittleEndian.Uint16(g[6:]), g[8:10], g[10:])
}

// EFISystem is the type of the partition holding the boot loaders.
const EFISystem = "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"

var typeNames = map[string]string{
	EFISystem:                              "EFI system",
	"EBD0A0A2-B9E5-4433-87C0-68B6B72699C7": "Microsoft basic data",
	"E3C9E316-0B5C-4DB8-817D-F92DF00215AE": "Microsoft reserved",
	"DE94BBA4-06D1-4D40-A16A-BFD50179D6AC": "Windows recovery",
	"0FC63DAF-8483-4772-8E79-3D69D8477DE4": "Linux filesystem",
	"0657FD6D-A4AB-43C4-84E5-0933C84B4F4F": "Linux swap",
	"E6D6D379-F507-44C2-A23C-238F2A3DF928": "Linux LVM",
	"A19D880F-05FC-4D3B-A006-743F0F84911E": "Linux RAID",
	"4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709": "Linux root (x86-64)",
	"933AC7E1-2EB4-4F13-B844-0E14E2AEF915": "Linux home",
	"BC13C2FF-59E6-4262-A352-B275FD6F7172": "Linux extended boot",
	"21686148-6449-6E6F-744E-656564454649": "BIOS boot",
	"48465300-0000-11AA-AA11-00306543ECAC": "Apple HFS+",
	"7C3457EF-0000-11AA-AA11-00306543ECAC": "Apple APFS",
	"426F6F74-0000-11AA-AA11-00306543ECAC": "Apple boot",
}

// TypeName describes a partition type, or gives its GUID when it is not known.
func (g GUID) TypeName() string {
	if n, ok := typeNames[g.String()]; ok {
		return n
	}
	return "type " + g.String()
}

// Partition is one entry in use.
type Partition struct {
	// Index is the entry's position in the array, from 1, which is the number
	// operating systems give the partition.
	Index    int
	Type, ID GUID
	Name     string
	// Offset and Size are in bytes.
	Offset, Size int64
}

// Issue is something wrong with the table.
type Issue struct {
	Text string
	// Entry is the number of the entry it is about, or 0.
	Entry int
}

// Table is a disk's GUID partition table.
type Table struct {
	SectorSize int
	Disk       GUID
	Partitions []Partition
	// Issues is the damage found. The partitions are what the rest of the table
	// says.
	Issues []Issue
}

func (t *Table) issue(entry int, format string, args ...any) {
	t.Issues = append(t.Issues, Issue{Entry: entry, Text: fmt.Sprintf(format, args...)})
}

type header struct {
	self, alternate uint64
	disk            GUID
	entriesLBA      uint64
	count, size     uint32
	entriesSum      uint32
	// noSum says there was no header and the rest is what is usually written.
	noSum bool
}

// parseHeader decodes the header read from sector lba.
func parseHeader(b []byte, lba int64) (*header, error) {
	if string(b[:len(signature)]) != signature {
		return nil, ErrNotGPT
	}
	size := binary.LittleEndian.Uint32(b[12:])
	if size < headerSize || int64(size) > int64(len(b)) {
		return nil, fmt.Errorf("gpt: the header declares a size of %d bytes", size)
	}
	sum := bytes.Clone(b[:size])
	clear(sum[16:20])
	if crc32.ChecksumIEEE(sum) != binary.LittleEndian.Uint32(b[16:]) {
		return nil, errors.New("gpt: the header does not match its checksum")
	}
	h := &header{
		self:       binary.LittleEndian.Uint64(b[24:]),
		alternate:  binary.LittleEndian.Uint64(b[32:]),
		disk:       GUID(b[56:72]),
		entriesLBA: binary.LittleEndian.Uint64(b[72:]),
		count:      binary.LittleEndian.Uint32(b[80:]),
		size:       binary.LittleEndian.Uint32(b[84:]),
		entriesSum: binary.LittleEndian.Uint32(b[88:]),
	}
	if h.self != uint64(lba) { //nolint:gosec // a position in the image is not negative
		return nil, fmt.Errorf("gpt: the header in sector %d says it belongs in sector %d", lba, h.self)
	}
	if h.size < minEntrySize || h.size > maxEntrySize || h.size&(h.size-1) != 0 || h.count == 0 || h.count > maxEntries {
		return nil, fmt.Errorf("gpt: the header declares %d entries of %d bytes", h.count, h.size)
	}
	return h, nil
}

// Read reads the table of the disk image ra, which is size bytes long. When
// neither header can be used, the entries are looked for where they usually are.
func Read(ra io.ReaderAt, size int64) (*Table, error) {
	var protective bool
	if m, err := mbr.Read(io.NewSectionReader(ra, 0, mbr.SectorSize)); err == nil {
		protective = m.IsGPTProtective()
		if !protective && slices.ContainsFunc(m.Partitions[:], func(p mbr.Partition) bool { return !p.Unused() }) {
			// The disk was partitioned again since, and this table is left over.
			return nil, ErrNotGPT
		}
	}
	var firstErr error
	for _, ss := range []int64{512, 4096} {
		t, err := readWith(ra, size, ss, false)
		if err == nil {
			return t, nil
		}
		if !errors.Is(err, ErrNotGPT) {
			protective = true
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if !protective {
		return nil, ErrNotGPT
	}
	for _, ss := range []int64{512, 4096} {
		if t, err := readWith(ra, size, ss, true); err == nil {
			return t, nil
		}
	}
	if firstErr == nil {
		firstErr = errors.New("gpt: the disk has a GUID partition table and both copies of it are lost")
	}
	return nil, firstErr
}

// readWith reads the table of a disk with the given sector size. With guess set
// it does without the headers. ErrNotGPT means no header has the signature.
func readWith(ra io.ReaderAt, size, ss int64, guess bool) (*Table, error) {
	last := size/ss - 1
	if last < 2 {
		return nil, ErrNotGPT
	}
	t := &Table{SectorSize: int(ss)}
	primary, primaryErr := readHeader(ra, 1, ss, size)
	backupLBA := last
	if primary != nil && primary.alternate > 1 && primary.alternate <= uint64(size) { //nolint:gosec // not negative
		backupLBA = int64(primary.alternate) //nolint:gosec // just bounded
	}
	backup, backupErr := readHeader(ra, backupLBA, ss, size)
	if backup == nil && backupLBA != last {
		// The copy at the end of the image may be a newer one's, or the
		// primary's idea of where the disk ends may be old.
		if h, err := readHeader(ra, last, ss, size); h != nil && h.disk == primary.disk {
			backup, backupErr = h, err
		}
	}
	switch {
	case primary == nil && backup == nil && !guess:
		if errors.Is(primaryErr, ErrNotGPT) {
			return nil, backupErr
		}
		return nil, primaryErr
	case primary == nil && backup == nil:
		entrySectors := (defaultEntries*minEntrySize + ss - 1) / ss
		primary = &header{entriesLBA: 2, count: defaultEntries, size: minEntrySize, noSum: true}
		backup = &header{entriesLBA: uint64(max(last-entrySectors, 0)), count: defaultEntries, size: minEntrySize, noSum: true} //nolint:gosec // not negative
		t.issue(0, "both headers of the table are unusable, so its entries were looked for where they usually are (%s)", primaryErr)
	case primary == nil:
		t.issue(0, "the table at the start of the disk is unusable (%s); using the one at the end", primaryErr)
	case backup == nil:
		t.issue(0, "the copy of the table at the end of the disk is unusable (%s)", backupErr)
	}

	var copies []*entries
	for _, h := range []*header{primary, backup} {
		if h != nil {
			t.Disk = h.disk
			copies = append(copies, readEntries(ra, h, ss, size))
		}
	}
	// A copy that matches its sum settles it.
	for i, c := range copies {
		if !c.sound {
			continue
		}
		if i > 0 {
			t.issue(0, "the entries at the start of the disk are damaged; using the copy at the end")
		} else if len(copies) > 1 && !copies[1].sound {
			t.issue(0, "the copy of the entries at the end of the disk is damaged")
		}
		t.take([]*entries{c}, ss)
		return t, nil
	}
	if !guess {
		t.issue(0, "no copy of the entries matches its checksum, so any of them can be wrong")
	}
	t.take(copies, ss)
	if guess && len(t.Partitions) == 0 {
		return nil, ErrNotGPT
	}
	return t, nil
}

func readHeader(ra io.ReaderAt, lba, ss, size int64) (*header, error) {
	if lba > size/ss-1 {
		return nil, fmt.Errorf("gpt: sector %d is past the end of the image", lba)
	}
	b := make([]byte, 512) // the rest of a larger sector is not used
	if n, err := ra.ReadAt(b, lba*ss); n < len(b) {
		return nil, fmt.Errorf("gpt: reading the header in sector %d: %w", lba, err)
	}
	return parseHeader(b, lba)
}

// entries is one copy of the entry array.
type entries struct {
	data []byte
	size int
	// bad marks the 512-byte pieces that did not read.
	bad   []bool
	sound bool
}

func readEntries(ra io.ReaderAt, h *header, ss, size int64) *entries {
	const piece = 512
	total := int64(h.count) * int64(h.size)
	e := &entries{data: make([]byte, total), size: int(h.size), bad: make([]bool, (total+piece-1)/piece)}
	readable := h.entriesLBA < uint64(size/ss) //nolint:gosec // both are positive
	whole := readable
	for i := range e.bad {
		b := e.data[i*piece : min((i+1)*piece, len(e.data))]
		if readable {
			if n, _ := ra.ReadAt(b, int64(h.entriesLBA)*ss+int64(i)*piece); n == len(b) { //nolint:gosec // inside the image
				continue
			}
		}
		clear(b)
		e.bad[i], whole = true, false
	}
	e.sound = whole && !h.noSum && crc32.ChecksumIEEE(e.data) == h.entriesSum
	return e
}

// take adds the partitions, using for each the first copy whose entry read and
// makes sense.
func (t *Table) take(copies []*entries, ss int64) {
	var count int
	for _, c := range copies {
		count = max(count, len(c.data)/c.size)
	}
	for i := range count {
		var read bool
		var why error
		for _, c := range copies {
			from := i * c.size
			if from+c.size > len(c.data) || c.lost(from, from+minEntrySize) {
				continue
			}
			p, err := parseEntry(c.data[from:], ss)
			if err != nil {
				why = err
				continue
			}
			read = true
			if p != nil {
				p.Index = i + 1
				t.Partitions = append(t.Partitions, *p)
				break
			}
			// An empty entry is only as good as the copy it is in, so the other
			// is asked as well.
		}
		switch {
		case read:
		case why != nil:
			t.issue(i+1, "entry %d is damaged: %s", i+1, why)
		default:
			t.issue(i+1, "entry %d did not read", i+1)
		}
	}
}

func (e *entries) lost(from, to int) bool {
	for i := from / 512; i <= (to-1)/512; i++ {
		if e.bad[i] {
			return true
		}
	}
	return false
}

// parseEntry decodes one entry, returning nil for an unused one.
func parseEntry(b []byte, ss int64) (*Partition, error) {
	p := &Partition{Type: GUID(b[:16]), ID: GUID(b[16:32])}
	if p.Type == (GUID{}) {
		return nil, nil //nolint:nilnil // an unused entry is neither a partition nor a failure
	}
	first, last := binary.LittleEndian.Uint64(b[32:]), binary.LittleEndian.Uint64(b[40:])
	if first == 0 || last < first || last >= uint64(math.MaxInt64/ss) { //nolint:gosec // positive
		return nil, fmt.Errorf("it covers sectors %d to %d", first, last)
	}
	p.Offset = int64(first) * ss      //nolint:gosec // bounded with last
	p.Size = int64(last-first+1) * ss //nolint:gosec // just bounded
	units := make([]uint16, 0, 36)
	for i := 56; i < minEntrySize; i += 2 {
		u := binary.LittleEndian.Uint16(b[i:])
		if u == 0 {
			break
		}
		units = append(units, u)
	}
	p.Name = string(utf16.Decode(units))
	return p, nil
}
