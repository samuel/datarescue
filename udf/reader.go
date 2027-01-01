package udf

import (
	"cmp"
	"errors"
	"fmt"
	"io"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/iso"
)

type runKind int

const (
	runData runKind = iota
	runHole         // never written, and so zeros
	runLost         // at an address the volume does not have
)

// run is consecutive bytes of a file. off is in the image's user data.
type run struct {
	kind   runKind
	off    int64
	length int64
}

func (fe *fileEntry) covered() int64 {
	var n int64
	for _, r := range fe.runs {
		n += r.length
	}
	return n
}

// addRun appends a run, clipped to the file's size and joined to the previous
// one when the two meet.
func (fe *fileEntry) addRun(covered *int64, r run) {
	r.length = min(r.length, fe.size-*covered)
	if r.length <= 0 {
		return
	}
	*covered += r.length
	if n := len(fe.runs); n > 0 {
		last := &fe.runs[n-1]
		if last.kind == r.kind && (r.kind != runData || last.off+last.length == r.off) {
			last.length += r.length
			return
		}
	}
	fe.runs = append(fe.runs, r)
}

// resolve turns the allocation descriptors into runs.
func (fe *fileEntry) resolve(v *Volume) {
	if fe.resolved {
		return
	}
	fe.resolved = true
	var covered int64
	if fe.form == formEmbedded {
		fe.addRun(&covered, run{off: fe.adsAt, length: int64(len(fe.ads))})
	} else {
		fe.tailErr = fe.descriptors(v, &covered)
	}
	if covered >= fe.size {
		fe.tailErr = nil
		return
	}
	fe.tailErr = cmp.Or(fe.tailErr, fmt.Errorf("udf: the file is %d bytes and its extents hold %d", fe.size, covered))
	// Nothing follows the missing part, so its length is known, unless the
	// size itself cannot be right.
	fe.tailLost = fe.size-covered <= v.size
}

func (fe *fileEntry) descriptors(v *Volume, covered *int64) error {
	ads := fe.ads
	seen := make(map[address]bool)
	for *covered < fe.size {
		a, rest, ok := fe.next(ads)
		if !ok {
			return nil
		}
		ads = rest
		switch a.kind {
		case extentContinues:
			if seen[a.at] {
				return errors.New("udf: the allocation descriptors loop")
			}
			seen[a.at] = true
			b, err := v.readBlock(a.at)
			if err != nil {
				return fmt.Errorf("udf: read allocation descriptors: %w", err)
			}
			id, err := checkTag(b)
			if err != nil || id != tagAllocationExtent {
				return fmt.Errorf("udf: no allocation descriptors in %s: %w", a.at, cmp.Or(err, errTag))
			}
			ads = b[24:]
			ads = ads[:min(int64(len(ads)), int64(le.Uint32(b[20:])))]
		case extentRecorded:
			fe.recorded(v, a, covered)
		default:
			fe.addRun(covered, run{kind: runHole, length: a.length})
		}
	}
	return nil
}

// recorded adds an extent that holds data, which a partition may scatter.
func (fe *fileEntry) recorded(v *Volume, a allocation, covered *int64) {
	bs := int64(v.BlockSize)
	for a.length > 0 && *covered < fe.size {
		sector, count, err := v.locate(a.at)
		if err != nil {
			fe.addRun(covered, run{kind: runLost, length: a.length})
			return
		}
		n := min(count*bs, a.length)
		fe.addRun(covered, run{off: sector * bs, length: n})
		a.length -= n
		a.at.block += uint32(n / bs) //nolint:gosec // an extent is under 1 GiB
	}
}

// next decodes one allocation descriptor. An empty one ends the list.
func (fe *fileEntry) next(b []byte) (allocation, []byte, bool) {
	var a allocation
	size := 0
	switch fe.form {
	case formShort:
		if size = 8; len(b) < size {
			return a, nil, false
		}
		a = makeAllocation(le.Uint32(b), address{block: le.Uint32(b[4:]), part: fe.at.part})
	case formLong:
		if size = 16; len(b) < size {
			return a, nil, false
		}
		a = longAD(b)
	case formExtended:
		if size = 20; len(b) < size {
			return a, nil, false
		}
		a = makeAllocation(le.Uint32(b), address{block: le.Uint32(b[12:]), part: le.Uint16(b[16:])})
	default:
		return a, nil, false
	}
	return a, b[size:], a.length > 0
}

// ImageRange is a run of a file's bytes and where the image has them.
type ImageRange struct {
	FileOffset, ImageOffset, Length int64
}

// Ranges calls fn with the parts of the image that hold a file's data, without
// reading them. On an image with raw sectors each sector is a part of its own.
func (v *Volume) Ranges(e Entry, fn func(ImageRange)) {
	if e.fe == nil {
		return
	}
	e.fe.resolve(v)
	raw, isRaw := v.ra.(iso.UserData)
	var at int64
	for _, r := range e.fe.runs {
		switch {
		case r.kind != runData:
		case !isRaw:
			fn(ImageRange{at, r.off, r.length})
		default:
			for off := int64(0); off < r.length; {
				n := min(iso.UserDataSize-(r.off+off)%iso.UserDataSize, r.length-off)
				fn(ImageRange{at + off, raw.Offset(r.off + off), n})
				off += n
			}
		}
		at += r.length
	}
}

// ReadError reports a part of a file that would not read.
type ReadError struct {
	Path   string
	Offset int64 // in the file
	Err    error
}

func (e *ReadError) Error() string {
	return fmt.Sprintf("udf: %s: at byte %d: %s", e.Path, e.Offset, e.Err)
}

func (e *ReadError) Unwrap() error { return e.Err }

// Reader streams one file.
//
// It stops for good at the first failure, after delivering what came before it,
// so a caller that retries cannot join later data on at the wrong offset. Fill
// makes it put zeros in the place of what is lost.
type Reader struct {
	v    *Volume
	path string
	fe   *fileEntry
	fill *ddrescue.GapLog

	idx       int
	within    int64
	off       int64
	buf       []byte
	pos, held int
	err       error
}

// readChunk is how much is read at once: whole blocks of every block size.
const readChunk = 32 << 10

// OpenFile returns a reader over a file's data.
func (v *Volume) OpenFile(e Entry) (*Reader, error) {
	if e.Err != nil {
		return nil, e.Err
	}
	if e.fe == nil {
		return nil, errors.New("udf: the entry did not come from a volume")
	}
	e.fe.resolve(v)
	return &Reader{v: v, path: e.Path, fe: e.fe, buf: make([]byte, readChunk)}, nil
}

// Fill gives the reader a log to record its holes in. Only one from
// ddrescue.Fill, which writes the map, has an effect.
func (r *Reader) Fill(l *ddrescue.GapLog) {
	if l.Filling() {
		l.Limit(r.fe.size)
		r.fill = l
	}
}

func (r *Reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.held == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if r.off >= r.fe.size {
			return 0, io.EOF
		}
		r.load()
		if r.held == 0 {
			return 0, r.err
		}
	}
	n := copy(p, r.buf[r.pos:r.pos+r.held])
	r.pos += n
	r.held -= n
	r.off += int64(n)
	return n, nil
}

// load reads the next part of the file into the buffer.
func (r *Reader) load() {
	if r.idx >= len(r.fe.runs) {
		want := min(int64(len(r.buf)), r.fe.size-r.off)
		r.lose(want, r.fe.tailErr, r.fe.tailLost)
		return
	}
	cur := r.fe.runs[r.idx]
	want := min(int64(len(r.buf)), cur.length-r.within)
	buf := r.buf[:want]
	got := int(want)
	switch cur.kind {
	case runHole:
		clear(buf)
	case runLost:
		if r.lose(want, errOutside, true); r.err != nil {
			return
		}
	case runData:
		n, err := r.v.ra.ReadAt(buf, cur.off+r.within)
		if n == len(buf) {
			break
		}
		fe := &ReadError{Path: r.path, Offset: r.off + int64(n), Err: cmp.Or(err, io.ErrUnexpectedEOF)}
		if !r.fill.Filling() {
			r.err = fe
			got = n
			break
		}
		r.fill.Recover(ddrescue.Chunk{
			FileOffset: r.off, ImageOffset: cur.off + r.within, Buf: buf, Unit: 512,
			Read: func(off int64, b []byte) (int, error) { return r.v.ra.ReadAt(b, off) },
		}, n, fe)
	}
	r.pos, r.held = 0, got
	r.within += int64(got)
	if r.within >= cur.length {
		r.idx++
		r.within = 0
	}
}

// lose delivers n zeros for bytes the volume gives no way to reach, or latches.
func (r *Reader) lose(n int64, why error, measured bool) {
	err := &ReadError{Path: r.path, Offset: r.off, Err: why}
	if !measured || !r.fill.Filling() {
		r.err = err
		return
	}
	clear(r.buf[:n])
	r.fill.Add(r.off, n, err)
	r.pos, r.held = 0, int(n)
}
