package img86f

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
)

// encodeMFMByte is the inverse of bitStream.decode for one byte: each data bit
// sits in the low bit of its two-bitcell pair. The clock bits between them are left zero, which the
// decoder ignores — it reads only the data positions.
func encodeMFMByte(b byte) (hi, lo byte) {
	for i := range 4 {
		if b&(1<<(7-i)) != 0 {
			hi |= 1 << (6 - 2*i)
		}
		if b&(1<<(3-i)) != 0 {
			lo |= 1 << (6 - 2*i)
		}
	}
	return hi, lo
}

// mfmAddressMark renders one A1 A1 A1 sync sequence followed by the given
// decoded bytes: a mark, its fields, and its two CRC bytes.
//
// The sync bytes are the encoded marks verbatim rather than encoded, because a real A1
// sync mark carries a deliberate clock violation — that is what makes it
// findable in a bitstream — and the decoder locates a mark by that pattern.
func mfmAddressMark(fields ...byte) []byte {
	out := []byte{0x44, 0x89, 0x44, 0x89, 0x44, 0x89}
	for _, b := range fields {
		hi, lo := encodeMFMByte(b)
		out = append(out, hi, lo)
	}
	return out
}

// mfmSector renders an IDAM and its DAM: a whole readable sector, or one with a
// deliberately wrong data CRC when badCRC is set.
func mfmSector(cyl, head, sec, sizeCode byte, data []byte, badCRC bool) []byte {
	idam := []byte{markIDAM, cyl, head, sec, sizeCode}
	crc := crc16(append([]byte{0xA1, 0xA1, 0xA1}, idam...))
	out := mfmAddressMark(append(idam, byte(crc>>8), byte(crc))...)

	body := append([]byte{markDAM}, data...)
	dcrc := crc16(append([]byte{0xA1, 0xA1, 0xA1}, body...))
	if badCRC {
		dcrc ^= 0xFFFF
	}
	return append(out, mfmAddressMark(append(body, byte(dcrc>>8), byte(dcrc))...)...)
}

// decodeWhole decodes a track that is exactly the bytes given.
func decodeWhole(stream []byte) []Sector { return decodeMFMTrack(stream, len(stream)*8) }

// The size code is the exponent of the sector length, and the format defines
// 0-7. A code of 56 makes 128<<56 overflow int to a negative length, the bounds
// check on the track length wrap, and make panic — and the IDAM's own CRC is
// checked after the shift, so it cannot be what catches it.
func TestDecodeMFMRejectsAnImpossibleSizeCode(t *testing.T) {
	t.Parallel()
	for _, code := range []byte{8, 25, 32, 56, 255} {
		stream := mfmSector(0, 0, 1, code, make([]byte, 512), false)
		if got := decodeWhole(stream); len(got) != 0 {
			t.Errorf("size code %d yielded %d sector(s); a length that impossible is not a sector", code, len(got))
		}
	}
	// Every code the format does define still decodes.
	for code := byte(0); code <= maxSizeCode; code++ {
		stream := mfmSector(0, 0, 1, code, make([]byte, 128<<code), false)
		got := decodeWhole(stream)
		if len(got) != 1 {
			t.Fatalf("size code %d yielded %d sector(s); want 1", code, len(got))
		}
		if len(got[0].Data) != 128<<code {
			t.Errorf("size code %d gave %d bytes of data; want %d", code, len(got[0].Data), 128<<code)
		}
	}
}

// The decoder must not carry a rejected IDAM's size into the data mark that
// follows it, or the DAM decodes at the wrong length.
func TestDecodeMFMDataMarkWithoutAnIDAM(t *testing.T) {
	t.Parallel()
	body := append([]byte{markDAM}, make([]byte, 512)...)
	crc := crc16(append([]byte{0xA1, 0xA1, 0xA1}, body...))
	stream := mfmAddressMark(append(body, byte(crc>>8), byte(crc))...)
	if got := decodeWhole(stream); len(got) != 0 {
		t.Errorf("a data mark with no preceding IDAM yielded %d sector(s)", len(got))
	}
}

// A sector whose own IDAM declares a length the geometry does not is a read
// error for that sector. Assuming they agree would copy past the end of the
// decoded data.
func TestLinearReaderSectorSizeMismatch(t *testing.T) {
	t.Parallel()
	// One 128-byte sector where the reader is told sectors are 512.
	sectors := decodeWhole(mfmSector(0, 0, 1, 0, make([]byte, 128), false))
	if len(sectors) != 1 {
		t.Fatalf("built %d sectors; want 1", len(sectors))
	}
	r := &linearReader{
		sectorsPerTrack: 18,
		heads:           2,
		sectorSize:      512,
		size:            512,
		cache:           map[trackKey][]Sector{{0, 0}: sectors},
	}
	n, err := r.Read(make([]byte, 512))
	if err == nil {
		t.Fatalf("read of a short sector succeeded with %d bytes; want an error for that sector", n)
	}
	if n != 0 {
		t.Errorf("read returned %d bytes from a sector it could not use", n)
	}
}

// ErrCRC is the sentinel a caller matches to tell a sector that was found but
// failed its CRC from one that did not read at all, so it has to survive the
// reader's error wrapping.
func TestErrCRCReachesTheCaller(t *testing.T) {
	t.Parallel()
	sectors := decodeWhole(mfmSector(0, 0, 1, 2, make([]byte, 512), true))
	if len(sectors) != 1 {
		t.Fatalf("built %d sectors; want 1", len(sectors))
	}
	if !sectors[0].CRCError {
		t.Fatal("the sector with a deliberately wrong data CRC decoded as sound")
	}
	r := &linearReader{
		sectorsPerTrack: 18,
		heads:           2,
		sectorSize:      512,
		size:            512,
		cache:           map[trackKey][]Sector{{0, 0}: sectors},
	}
	buf := make([]byte, 512)
	n, err := r.Read(buf)
	if !errors.Is(err, ErrCRC) {
		t.Fatalf("Read = %v; want an error matching ErrCRC", err)
	}
	if n != 0 {
		t.Errorf("read counted %d bytes of a sector that failed its CRC", n)
	}
	if _, err := io.ReadFull(r, buf); !errors.Is(err, ErrCRC) {
		t.Errorf("io.ReadFull = %v; want an error matching ErrCRC", err)
	}
}

// gap is filler between sectors, encoded 0x4E bytes.
func gap(n int) []byte { return bytes.Repeat([]byte{0x92, 0x54}, n) }

// rotate returns the ring of bitcells in data starting at bitcell by.
func rotate(data []byte, by int) []byte {
	bits := len(data) * 8
	out := make([]byte, len(data))
	for i := range bits {
		from := (i + by) % bits
		if data[from>>3]>>(7-from&7)&1 != 0 {
			out[i>>3] |= 1 << (7 - i&7)
		}
	}
	return out
}

func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i)*3 + seed
	}
	return b
}

// Neither the alignment of the sectors to the image's bytes nor where the index
// hole falls may cost a sector.
func TestDecodeMFMAtEveryAlignmentAndAcrossTheIndex(t *testing.T) {
	t.Parallel()
	track := slices.Concat(gap(20), mfmSector(0, 0, 1, 0, pattern(128, 1), false),
		gap(20), mfmSector(0, 0, 2, 0, pattern(128, 2), false), gap(20))
	for by := range len(track) * 8 {
		sectors := decodeWhole(rotate(track, by))
		if len(sectors) != 2 {
			t.Fatalf("starting at bitcell %d: %d sectors; want 2", by, len(sectors))
		}
		for num := 1; num <= 2; num++ {
			s := findSector(sectors, 0, 0, num)
			if s == nil || s.CRCError || !bytes.Equal(s.Data, pattern(128, byte(num))) {
				t.Fatalf("starting at bitcell %d: sector %d did not decode", by, num)
			}
		}
	}
}

func TestGoodCopyOfASectorIsPreferred(t *testing.T) {
	t.Parallel()
	good, bad := mfmSector(0, 0, 1, 0, pattern(128, 1), false), mfmSector(0, 0, 1, 0, pattern(128, 9), true)
	for _, track := range [][]byte{slices.Concat(bad, gap(8), good), slices.Concat(good, gap(8), bad)} {
		s := findSector(decodeWhole(track), 0, 0, 1)
		if s == nil || s.CRCError || !bytes.Equal(s.Data, pattern(128, 1)) {
			t.Errorf("got %+v; want the copy whose CRC is good", s)
		}
	}
	if s := findSector(decodeWhole(bad), 0, 0, 1); s == nil || !s.CRCError {
		t.Errorf("got %+v; want the bad copy when it is the only one", s)
	}
}

func TestTrackBits(t *testing.T) {
	t.Parallel()
	const count, fast = diskFlagBitcellCount, diskFlagSpeedup
	tests := []struct {
		name  string
		flags uint16
		count int32
		want  int64
	}{
		{"nominal", 0, 0, 200000},
		{"longer", count, 100, 200100},
		{"shorter", count, -100, 199900},
		{"total", count | fast, 199000, 199000},
		{"slowdown", holeHD | rpmAdj2, 0, 204000},
		{"speedup", holeHD | rpmAdj2 | fast, 0, 196064},
		{"speedup with a difference", holeHD | rpmAdj2 | fast | count, -64, 196000},
		{"ED", holeED, 0, 400000},
	}
	for _, tt := range tests {
		d := &Disk{flags: tt.flags}
		if got := d.trackBits(tt.count); got != tt.want {
			t.Errorf("%s: %d bitcells; want %d", tt.name, got, tt.want)
		}
	}
}

// A track shorter than the nominal length has a negative count.
func TestNegativeBitcellCount(t *testing.T) {
	t.Parallel()
	const bits = 200000 - 800
	sector := mfmSector(0, 0, 1, 2, pattern(512, 7), false)
	track := slices.Concat(sector, gap((bits/8-len(sector))/2))
	// The sector lies across the index hole, so its place depends on the
	// length being right.
	track = rotate(track, 2001)

	header := make([]byte, fileHeaderSize+maxTracksPerSide*4)
	copy(header, Magic)
	binary.LittleEndian.PutUint16(header[6:], diskFlagBitcellCount)
	binary.LittleEndian.PutUint32(header[8:], uint32(len(header))) //nolint:gosec // about 1 KiB
	img := slices.Clip(header)
	img = binary.LittleEndian.AppendUint16(img, encodingMFM<<3)
	img = binary.LittleEndian.AppendUint32(img, ^uint32(800)+1)
	img = binary.LittleEndian.AppendUint32(img, 0)
	img = append(img, track...)

	d, err := OpenReader(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.ReadSector(0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, pattern(512, 7)) {
		t.Error("the sector's data is wrong")
	}
}
