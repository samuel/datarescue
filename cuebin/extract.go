package cuebin

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strings"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/iso"
)

// wavHeaderSize is the RIFF/WAV header an exported audio track begins with.
const wavHeaderSize = 44

// payload is where a sector's user data is.
type payload struct{ offset, size int }

// userData returns where the user data of a track's sectors is.
//
// The sectors themselves settle it, since a cue sheet can name the wrong mode;
// the first one whose EDC proves it is Mode 1 is enough. On a CD-ROM XA disc each has a
// subheader and one of two forms. A track that is all Form 1 gives 2048 bytes a
// sector, which is an ordinary ISO image, and one that is all Form 2 gives
// 2324. One that mixes them, or has no subheaders, keeps the whole 2336 bytes
// after the header: any single payload size would drop data from some of its
// sectors.
func userData(ra io.ReaderAt, blocks []ddrescue.Block, startLBA, endLBA int64, mode string, binSectorSize int) (payload, error) {
	var header int
	var isMode1 bool
	switch strings.ToUpper(mode) {
	case "MODE1/2352":
		header, isMode1 = rawHeaderSize, true
	case "MODE1/2048", "MODE2/2048":
		return payload{0, iso.UserDataSize}, nil
	case "MODE2/2324":
		return payload{0, iso.Form2DataSize}, nil
	case "MODE2/2352", "CDI/2352":
		header = rawHeaderSize
	case "MODE2/2336", "CDI/2336":
	default:
		// Guessing (0, 2048) for an unfamiliar mode would silently export the
		// wrong bytes.
		return payload{}, fmt.Errorf("cuebin: cannot export a track in mode %q", mode)
	}

	var form1, form2, form2Data, formless int
	buf := make([]byte, binSectorSize)
	for lba := startLBA; lba < endLBA; lba++ {
		off := lba * int64(binSectorSize)
		if len(unrecovered(blocks, off, int64(binSectorSize))) > 0 {
			continue
		}
		if _, err := ra.ReadAt(buf, off); err != nil {
			return payload{}, fmt.Errorf("cuebin: read sector %d: %w", lba, err)
		}
		kind, edc := checkSector(buf, mode)
		if isMode1 && edc != edcGood {
			continue
		}
		switch kind {
		case kindMode1:
			if isMode1 {
				return payload{header, iso.UserDataSize}, nil
			}
		case kindForm1:
			if edc == edcGood {
				form1++
			}
		case kindForm2:
			form2++
			if !allZero(buf[header+subheaderSize : header+subheaderSize+iso.Form2DataSize]) {
				form2Data++
			}
		case kindFormless:
			formless++
		case kindUnknown:
		}
	}
	switch {
	// Empty Form 2 sectors pad the end of a Form 1 track and hold nothing to
	// lose.
	case form1 > 0 && form2Data == 0:
		return payload{header + subheaderSize, iso.UserDataSize}, nil
	case form1 == 0 && form2 > formless:
		return payload{header + subheaderSize, iso.Form2DataSize}, nil
	case isMode1 && form2 == 0:
		return payload{header, iso.UserDataSize}, nil
	}
	return payload{header, mode2Size}, nil
}

// ExtractDataTrack writes the user data of sectors [startLBA, endLBA) to w,
// stripping what surrounds it in each sector, and returns the map of the
// exported file's own bytes.
//
// The bytes are read unchecked and the holes are taken from blocks rather than
// from failed reads. Export writes finished artifacts: a strict reader would
// produce no ISO at all for a damaged disc, which is worse than an ISO whose
// zeros are recorded in its map. Zeroing also normalizes a BIN filled by GNU
// ddrescue --fill, whose holes hold whatever the fill left, so the exported
// file's bytes agree with its own map.
//
// A read short of a whole sector means the BIN is truncated. That is a
// different fault from a range the rescue never recovered (the export would
// simply be missing bytes), so it is reported rather than filled.
func ExtractDataTrack(ra io.ReaderAt, blocks []ddrescue.Block, startLBA, endLBA int64, mode string, binSectorSize int, w io.Writer) (*TrackMap, error) {
	data, err := userData(ra, blocks, startLBA, endLBA, mode, binSectorSize)
	if err != nil {
		return nil, err
	}
	uOff, uSize := data.offset, data.size
	tm := newTrackMap(blocks, int64(uSize))
	buf := make([]byte, binSectorSize)

	for lba := startLBA; lba < endLBA; lba++ {
		inOff := lba * int64(binSectorSize)
		if _, err := ra.ReadAt(buf, inOff); err != nil {
			return tm, fmt.Errorf("cuebin: read sector %d: %w", lba, err)
		}
		out := buf[uOff : uOff+uSize]
		outOff := (lba - startLBA) * int64(uSize)
		// Only the user-data slice is checked. If a sector's payload was
		// recovered but its ECC was not, the payload is real data and the map
		// should mark it finished: the exported file does not carry the ECC, so
		// its loss says nothing about the bytes that are there.
		for _, b := range unrecovered(blocks, inOff+int64(uOff), int64(uSize)) {
			rel := b.Offset - (inOff + int64(uOff))
			clear(out[rel : rel+b.Size])
			tm.fail(outOff+rel, b.Size)
		}
		tm.done(outOff + int64(uSize))
		if _, err := w.Write(out); err != nil {
			return tm, fmt.Errorf("cuebin: write sector %d: %w", lba, err)
		}
	}
	return tm, nil
}

// ExtractAudioTrack writes sectors [startLBA, endLBA) to w as a WAV file, and
// returns the map of the exported file's own bytes. Set swapBytes for a
// big-endian source.
func ExtractAudioTrack(ra io.ReaderAt, blocks []ddrescue.Block, startLBA, endLBA int64, binSectorSize int, swapBytes bool, w io.Writer) (*TrackMap, error) {
	numSectors := endLBA - startLBA
	dataSize := numSectors * int64(binSectorSize)

	if err := writeWAVHeader(w, dataSize); err != nil {
		return nil, err
	}
	tm := newTrackMap(blocks, int64(binSectorSize))
	// The header is generated by this tool, not read from the disc, so it is
	// always marked recovered.
	tm.done(wavHeaderSize)

	buf := make([]byte, binSectorSize)
	for lba := startLBA; lba < endLBA; lba++ {
		inOff := lba * int64(binSectorSize)
		if _, err := ra.ReadAt(buf, inOff); err != nil {
			return tm, fmt.Errorf("cuebin: read audio sector %d: %w", lba, err)
		}
		outOff := wavHeaderSize + (lba-startLBA)*int64(binSectorSize)
		for _, b := range unrecovered(blocks, inOff, int64(binSectorSize)) {
			rel := b.Offset - inOff
			clear(buf[rel : rel+b.Size])
			start, end := rel, rel+b.Size
			if swapBytes {
				// Swapping moves each byte to the other half of its 2-byte
				// sample, so a hole starting or ending mid-sample would leave a
				// real byte where the map says lost. Round outward, since
				// marking a recovered byte lost is the safe direction.
				start &^= 1
				end = (end + 1) &^ 1
			}
			tm.fail(outOff+start, end-start)
		}
		if swapBytes {
			for i := 0; i+1 < len(buf); i += 2 {
				buf[i], buf[i+1] = buf[i+1], buf[i]
			}
		}
		tm.done(outOff + int64(binSectorSize))
		if _, err := w.Write(buf); err != nil {
			return tm, fmt.Errorf("cuebin: write audio sector %d: %w", lba, err)
		}
	}
	return tm, nil
}

// writeWAVHeader writes a 44-byte RIFF/WAV header for CD audio (44.1 kHz, 16-bit stereo).
func writeWAVHeader(w io.Writer, dataSize int64) error {
	const (
		sampleRate    = 44100
		numChannels   = 2
		bitsPerSample = 16
		blockAlign    = numChannels * bitsPerSample / 8
		byteRate      = sampleRate * blockAlign
	)
	// The RIFF and data size fields are 32-bit, so a track larger than 4 GiB
	// cannot be described; writing a wrapped length would produce a WAV whose
	// header disagrees with its contents.
	if dataSize < 0 || dataSize > math.MaxUint32-36 {
		return fmt.Errorf("cuebin: audio track of %d bytes does not fit a WAV header", dataSize)
	}
	header := make([]byte, wavHeaderSize)
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:8], uint32(36+dataSize))
	copy(header[8:12], "WAVE")
	copy(header[12:16], "fmt ")
	binary.LittleEndian.PutUint32(header[16:20], 16) // PCM chunk size
	binary.LittleEndian.PutUint16(header[20:22], 1)  // PCM format
	binary.LittleEndian.PutUint16(header[22:24], numChannels)
	binary.LittleEndian.PutUint32(header[24:28], sampleRate)
	binary.LittleEndian.PutUint32(header[28:32], byteRate)
	binary.LittleEndian.PutUint16(header[32:34], blockAlign)
	binary.LittleEndian.PutUint16(header[34:36], bitsPerSample)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:44], uint32(dataSize))
	_, err := w.Write(header)
	return err
}

// BinPath resolves the bin filename to an absolute path relative to the cue file.
func BinPath(cuePath, binName string) string {
	if filepath.IsAbs(binName) {
		return binName
	}
	return filepath.Join(filepath.Dir(cuePath), binName)
}
