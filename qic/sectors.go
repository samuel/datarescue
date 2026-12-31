package qic

import (
	"errors"
	"io"
)

// sectorSize is the unit a failed read is retried in.
const sectorSize = 512

// hole is a range of a buffer whose bytes were not recovered. They are zeros.
type hole struct {
	off, length int64
	err         error
}

func (h hole) end() int64 { return h.off + h.length }

// readSectors fills p from off, reading on past a sector that fails, and
// returns the ranges that did not come back. The retry is aligned to the file,
// which is how a rescue map's ranges are aligned.
func readSectors(r io.ReaderAt, p []byte, off int64) []hole {
	var holes []hole
	add := func(from, to int64, err error) {
		clear(p[from:to])
		if n := len(holes); n > 0 && holes[n-1].end() == from {
			holes[n-1].length += to - from
			return
		}
		holes = append(holes, hole{off: from, length: to - from, err: err})
	}
	size := int64(len(p))
	for pos := int64(0); pos < size; {
		n, err := readFull(r, p[pos:], off+pos)
		pos += int64(n)
		if pos >= size {
			break
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			// The file ends here, so there is nothing further to retry.
			add(pos, size, io.ErrUnexpectedEOF)
			break
		}
		next := min(((off+pos)/sectorSize+1)*sectorSize-off, size)
		add(pos, next, err)
		pos = next
	}
	return holes
}
