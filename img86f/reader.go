package img86f

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

// Magic is the signature an 86F image starts with.
const Magic = "86BF"

// Disk flag bits (offset 0x06, 16-bit).
const (
	diskFlagSurfaceData  uint16 = 1 << 0  //nolint:unused // surface description data follows track data
	diskFlagHoleMask     uint16 = 3 << 1  // bits 2-1: density
	diskFlagDoubleSided  uint16 = 1 << 3  // two-sided disk
	diskFlagWriteProtect uint16 = 1 << 4  //nolint:unused // write protected
	diskFlagRPMMask      uint16 = 3 << 5  // bits 6-5: RPM adjustment
	diskFlagBitcellCount uint16 = 1 << 7  // per-track bitcell count field present
	diskFlagZoned        uint16 = 1 << 8  //nolint:unused // zoned (variable RPM) disk
	diskFlagZoneTypeMask uint16 = 3 << 9  //nolint:unused // bits 10-9: zone type
	diskFlagRevEndian    uint16 = 1 << 11 // track data bytes are in reversed (big-endian) order
	// With an RPM adjustment, it is a speedup and not a slowdown. With none, the
	// track's bitcell count is the whole length and not a difference from it.
	diskFlagSpeedup uint16 = 1 << 12
)

// Hole type values for bits 2-1 of disk flags.
const (
	holeDD  = uint16(0 << 1) //nolint:unused // double density
	holeHD  = uint16(1 << 1) //nolint:unused // high density
	holeED  = uint16(2 << 1) //nolint:unused // extra density
	holeED2 = uint16(3 << 1) //nolint:unused // extra density + 2000 kbps
)

// RPM adjustment values for bits 6-5 of disk flags.
const (
	rpmAdj0  = uint16(0 << 5) //nolint:unused // nominal
	rpmAdj1  = uint16(1 << 5) //nolint:unused // +1%
	rpmAdj15 = uint16(2 << 5) //nolint:unused // +1.5%
	rpmAdj2  = uint16(3 << 5) //nolint:unused // +2%
)

// Zone type values for bits 10-9 of disk flags (when diskFlagZoned is set).
const (
	zonePreApple1 = uint16(0 << 9) //nolint:unused
	zonePreApple2 = uint16(1 << 9) //nolint:unused
	zoneApple     = uint16(2 << 9) //nolint:unused
	zoneC64       = uint16(3 << 9) //nolint:unused
)

// Track encoding types (bits 4-3 of track flags).
const (
	encodingFM   = 0 //nolint:unused
	encodingMFM  = 1
	encodingM2FM = 2 //nolint:unused
	encodingGCR  = 3 //nolint:unused
)

// Track bit rate values for bits 2-0 of track flags (MFM; FM uses half).
const (
	bitrate500k  = 0 //nolint:unused
	bitrate300k  = 1 //nolint:unused
	bitrate250k  = 2 //nolint:unused
	bitrate1000k = 3 //nolint:unused
	bitrate2000k = 5 //nolint:unused
)

// Track RPM values for bits 7-5 of track flags.
const (
	trackRPM300 = uint16(0 << 5) //nolint:unused
	trackRPM360 = uint16(1 << 5) //nolint:unused
)

// MFM address mark bytes.
const (
	markIDAM   = 0xFE // ID address mark
	markDAM    = 0xFB // data address mark
	markDelDAM = 0xF8 // deleted data address mark
)

// maxTracksPerSide is the fixed number of offset table entries per side; absent
// tracks have a zero offset.
const maxTracksPerSide = 256

// trackWords gives the nominal track length in 16-bit words by hole type (bits
// 2-1 of the disk flags), and within it by RPM adjustment (bits 6-5): none,
// 1%, 1.5% and 2%.
var trackWords = [4][4]int{
	{12500, 12625, 12687, 12750},
	{12500, 12625, 12687, 12750},
	{25000, 25250, 25375, 25500},
	{50000, 50500, 50750, 51000},
}

// trackWordsFast is trackWords for a disk whose adjustment is a speedup.
var trackWordsFast = [4][4]int{
	{12500, 12376, 12315, 12254},
	{12500, 12376, 12315, 12254},
	{25000, 24752, 24630, 24509},
	{50000, 49504, 49261, 49019},
}

// mfmSync is three MFM A1 sync marks. An A1 with one clock bit missing encodes
// as 0x4489, which no data byte does.
const mfmSync = 0x448944894489

// fileHeader is the 8-byte file header at offset 0.
type fileHeader struct {
	Magic        [4]byte
	MinorVersion uint8
	MajorVersion uint8
	DiskFlags    uint16
}

// Sector holds a decoded MFM sector.
type Sector struct {
	Cylinder  uint8
	Head      uint8
	SectorNum uint8
	SizeCode  uint8 // data length = 128 << SizeCode bytes
	Data      []byte
	CRCError  bool
	Deleted   bool
}

// Disk is an open 86F floppy disk image.
type Disk struct {
	r            io.ReadSeeker
	closer       io.Closer // nil when the caller owns the source
	fileSize     int64
	flags        uint16
	sides        int
	trackOffsets []uint32
}

// fileHeaderSize is the 8-byte file header preceding the track offset table.
const fileHeaderSize = 8

// Open opens an 86F disk image file for reading.
func Open(path string) (*Disk, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close() //nolint:errcheck // closing on the error path, returning the stat error
		return nil, fmt.Errorf("stat image: %w", err)
	}
	d, err := OpenReader(f, fi.Size())
	if err != nil {
		f.Close() //nolint:errcheck // closing on error path, return parse error
		return nil, err
	}
	d.closer = f
	return d, nil
}

// OpenReader decodes an image the caller already has open. size is the image's
// length and bounds every offset the track table declares. The caller keeps
// ownership of r, so Close is a no-op. This lets the fuzzer work over bytes
// rather than a temporary file per iteration.
func OpenReader(r io.ReadSeeker, size int64) (*Disk, error) {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	d := &Disk{r: r, fileSize: size}
	if err := d.readHeader(); err != nil {
		return nil, err
	}
	return d, nil
}

// Close releases the image when the Disk opened it, and does nothing when the
// caller supplied one.
func (d *Disk) Close() error {
	if d.closer == nil {
		return nil
	}
	return d.closer.Close()
}

func (d *Disk) readHeader() error {
	var hdr fileHeader
	if err := binary.Read(d.r, binary.LittleEndian, &hdr); err != nil {
		return fmt.Errorf("reading header: %w", err)
	}
	if string(hdr.Magic[:]) != Magic {
		return fmt.Errorf("invalid magic: %q", hdr.Magic)
	}
	d.flags = hdr.DiskFlags
	d.sides = 1
	if d.flags&diskFlagDoubleSided != 0 {
		d.sides = 2
	}
	d.trackOffsets = make([]uint32, maxTracksPerSide*d.sides)
	return binary.Read(d.r, binary.LittleEndian, d.trackOffsets)
}

// trackDataStart returns the first byte after the offset table, the earliest
// offset a track can legally have.
func (d *Disk) trackDataStart() int64 {
	return fileHeaderSize + int64(len(d.trackOffsets))*4
}

// Geometry returns the number of formatted tracks and sides.
func (d *Disk) Geometry() (tracks, sides int) {
	for i, v := range slices.Backward(d.trackOffsets) {
		if v != 0 {
			return i/d.sides + 1, d.sides
		}
	}
	return 0, d.sides
}

// ReadTrack decodes all sectors from the given track and side.
// Returns nil, nil for absent (unformatted) tracks.
func (d *Disk) ReadTrack(track, side int) ([]Sector, error) {
	raw, bits, tflags, err := d.readRawTrack(track, side)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	enc := (tflags >> 3) & 3
	if enc != encodingMFM {
		return nil, fmt.Errorf("track %d/%d: unsupported encoding %d", track, side, enc)
	}
	if d.flags&diskFlagRevEndian != 0 {
		raw = swapPairBytes(raw)
	}
	return decodeMFMTrack(raw, bits), nil
}

// ReadSector reads a specific sector by CHS address.
// Returns an error wrapping ErrCRC if the sector was found but has a CRC error.
func (d *Disk) ReadSector(cyl, head, sectorNum int) ([]byte, error) {
	sectors, err := d.ReadTrack(cyl, head)
	if err != nil {
		return nil, err
	}
	s := findSector(sectors, cyl, head, sectorNum)
	if s == nil {
		return nil, fmt.Errorf("sector not found: cyl=%d head=%d sector=%d", cyl, head, sectorNum)
	}
	if s.CRCError {
		return s.Data, fmt.Errorf("cyl=%d head=%d sector=%d: %w", cyl, head, sectorNum, ErrCRC)
	}
	return s.Data, nil
}

// findSector returns the sector with the given address, or nil. A track can
// hold one more than once, and a copy whose CRC is good is preferred.
func findSector(sectors []Sector, cyl, head, sectorNum int) *Sector {
	var found *Sector
	for i := range sectors {
		s := &sectors[i]
		if int(s.Cylinder) != cyl || int(s.Head) != head || int(s.SectorNum) != sectorNum {
			continue
		}
		if !s.CRCError {
			return s
		}
		if found == nil {
			found = s
		}
	}
	return found
}

// ErrCRC is returned when a sector is found but its CRC does not match.
var ErrCRC = errors.New("CRC error")

// readRawTrack returns a track's encoded data and its length in bitcells.
func (d *Disk) readRawTrack(track, side int) (data []byte, bits int, tflags uint16, err error) {
	idx := track*d.sides + side
	if idx >= len(d.trackOffsets) {
		return nil, 0, 0, fmt.Errorf("track %d side %d out of range", track, side)
	}
	off := int64(d.trackOffsets[idx])
	if off == 0 {
		return nil, 0, 0, nil
	}
	// The offset table comes straight from the image; a track that starts inside
	// the table or past the end of the file cannot be read.
	if off < d.trackDataStart() || off >= d.fileSize {
		return nil, 0, 0, fmt.Errorf("track %d/%d: offset %d outside image of %d bytes", track, side, off, d.fileSize)
	}
	if _, err := d.r.Seek(off, io.SeekStart); err != nil {
		return nil, 0, 0, err
	}
	if err := binary.Read(d.r, binary.LittleEndian, &tflags); err != nil {
		return nil, 0, 0, fmt.Errorf("track %d/%d: reading flags: %w", track, side, err)
	}
	hdrSize := int64(6) // flags(2) + index_hole(4)
	var count int32
	if d.flags&diskFlagBitcellCount != 0 {
		if err := binary.Read(d.r, binary.LittleEndian, &count); err != nil {
			return nil, 0, 0, fmt.Errorf("track %d/%d: reading bitcell count: %w", track, side, err)
		}
		hdrSize += 4
	}
	var indexHole uint32
	if err := binary.Read(d.r, binary.LittleEndian, &indexHole); err != nil {
		return nil, 0, 0, fmt.Errorf("track %d/%d: reading index hole: %w", track, side, err)
	}

	dataStart := off + hdrSize
	bitLen := d.trackBits(count)
	if bitLen <= 0 {
		return nil, 0, 0, fmt.Errorf("track %d/%d: bitcell count %d leaves no track", track, side, count)
	}
	// Never allocate or read past the end of the image.
	dataLen := min((bitLen+15)/16*2, d.fileSize-dataStart)
	if dataLen <= 0 {
		return nil, 0, 0, fmt.Errorf("track %d/%d: no track data at offset %d", track, side, off)
	}
	// A damaged count must not run into the tracks after this one.
	for _, next := range d.trackOffsets[idx+1:] {
		if next := int64(next); next != 0 {
			if next > dataStart {
				dataLen = min(dataLen, next-dataStart)
			}
			break
		}
	}
	buf := make([]byte, dataLen)
	if _, err := io.ReadFull(d.r, buf); err != nil {
		return nil, 0, 0, fmt.Errorf("track %d/%d: reading data: %w", track, side, err)
	}
	return buf, int(min(bitLen, dataLen*8)), tflags, nil
}

// trackBits returns a track's length in bitcells, given the count its header
// carries, which is 0 in an image without one.
func (d *Disk) trackBits(count int32) int64 {
	hole := (d.flags & diskFlagHoleMask) >> 1
	rpm := (d.flags & diskFlagRPMMask) >> 5
	fast := d.flags&diskFlagSpeedup != 0
	if d.flags&diskFlagBitcellCount != 0 && fast && rpm == 0 {
		return int64(uint32(count)) //nolint:gosec // a total is unsigned
	}
	words := trackWords
	if fast {
		words = trackWordsFast
	}
	return int64(words[hole][rpm])*16 + int64(count)
}

// swapPairBytes reverses the byte order within each 16-bit word of the stream.
func swapPairBytes(data []byte) []byte {
	out := make([]byte, len(data))
	for i := 0; i+1 < len(data); i += 2 {
		out[i], out[i+1] = data[i+1], data[i]
	}
	if len(data)%2 == 1 {
		out[len(data)-1] = data[len(data)-1]
	}
	return out
}

// crc16 computes CRC-16/CCITT (polynomial 0x1021, initial value 0xFFFF).
func crc16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// maxSizeCode is the largest sector size code the format defines. The length is
// 128 << code, so 7 is a 16 KiB sector and anything above it is not a valid
// length: 128<<56 overflows int to a negative value, and the IDAM's own CRC
// cannot catch that because it is checked after the shift.
const maxSizeCode = 7

// bitStream is a track as a ring of bitcells: the last one is followed by the
// first, since a track is a circle and a sector can lie across the index hole.
type bitStream struct {
	data []byte
	bits int
}

// bit returns the bitcell at pos, which may be up to one turn past the end.
func (b *bitStream) bit(pos int) byte {
	if pos >= b.bits {
		pos -= b.bits
	}
	return b.data[pos>>3] >> (7 - pos&7) & 1
}

// decode decodes n data bytes starting at bitcell pos. Each data bit is the
// second of its pair of bitcells. It reports false when the track is not that
// long.
func (b *bitStream) decode(pos, n int) ([]byte, bool) {
	// Compared by division: n is derived from a disk-supplied size code, and
	// multiplying it could overflow.
	if n < 0 || n > b.bits/16 {
		return nil, false
	}
	out := make([]byte, n)
	for i := range n {
		var v byte
		for range 8 {
			v = v<<1 | b.bit(pos+1)
			pos += 2
			if pos >= b.bits {
				pos -= b.bits
			}
		}
		out[i] = v
	}
	return out, true
}

// decodeMFMTrack returns all sectors in a track of the given number of
// bitcells. The sync marks are looked for at every bitcell, since nothing
// aligns them to the bytes of the image: a track written in several passes has
// a different alignment after each one.
func decodeMFMTrack(data []byte, bits int) []Sector {
	bits = min(bits, len(data)*8)
	const syncBits = 48
	if bits < syncBits {
		return nil
	}
	stream := &bitStream{data: data, bits: bits}

	var marks []int
	var window uint64
	for pos := range bits + syncBits - 1 {
		window = window<<1 | uint64(stream.bit(pos))
		if start := pos - (syncBits - 1); start >= 0 && window&(1<<syncBits-1) == mfmSync {
			marks = append(marks, start)
		}
	}

	var sectors []Sector
	var lastIDAM *Sector
	var busy int // end of the last sector whose CRC was good
	// The first mark is visited again at the end: a data mark there can belong
	// to a header at the end of the track.
	for i := range len(marks) + 1 {
		again := i == len(marks)
		if again && (lastIDAM == nil || len(marks) == 0) {
			break
		}
		pos := marks[i%len(marks)]
		if pos < busy && !again {
			continue
		}
		// A1 A1 A1 and the mark byte.
		hdr, ok := stream.decode(pos, 4)
		if !ok {
			continue
		}
		switch mark := hdr[3]; mark {
		case markIDAM:
			// A1 A1 A1 FE cyl head sec size_code crc_hi crc_lo
			idam, ok := stream.decode(pos, 10)
			if !ok || idam[7] > maxSizeCode {
				// Without a usable length this is no sector header, and the one
				// before it does not describe the next data mark either.
				lastIDAM = nil
				continue
			}
			lastIDAM = &Sector{
				Cylinder:  idam[4],
				Head:      idam[5],
				SectorNum: idam[6],
				SizeCode:  idam[7],
				CRCError:  crc16(idam[:8]) != binary.BigEndian.Uint16(idam[8:]),
			}

		case markDAM, markDelDAM:
			if lastIDAM == nil {
				continue
			}
			// A1 A1 A1 mark data crc_hi crc_lo
			size := 128 << lastIDAM.SizeCode
			dam, ok := stream.decode(pos, 4+size+2)
			if !ok {
				continue
			}
			s := *lastIDAM
			s.Data = dam[4 : 4+size]
			s.CRCError = s.CRCError || crc16(dam[:4+size]) != binary.BigEndian.Uint16(dam[4+size:])
			s.Deleted = mark == markDelDAM
			sectors = append(sectors, s)
			lastIDAM = nil
			if !s.CRCError {
				busy = pos + len(dam)*16
			}
		}
	}
	return sectors
}
