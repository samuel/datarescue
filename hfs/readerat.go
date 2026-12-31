package hfs

import (
	"errors"
	"fmt"
	"io"
	"sort"
)

// ForkReaderAt reads a fork's bytes at any offset. It is safe for concurrent
// use when the image's io.ReaderAt is. Opening one is not, since the Volume
// fills its caches as it goes.
type ForkReaderAt struct {
	v      *Volume
	ref    ForkRef
	ranges []ImageRange
	size   int64
}

// OpenForkAt returns a ForkReaderAt over one fork of one file.
func (v *Volume) OpenForkAt(ref ForkRef) (*ForkReaderAt, error) {
	f, err := v.openFork(ref)
	if err != nil {
		return nil, err
	}
	return &ForkReaderAt{v: v, ref: ref, ranges: f.ranges(), size: max(f.size, 0)}, nil
}

// OpenFileAt returns a ForkReaderAt over a file's data fork. A file whose data
// fork is not its contents fails with the reason.
func (v *Volume) OpenFileAt(e Entry) (*ForkReaderAt, error) {
	if e.Err != nil {
		return nil, e.Err
	}
	return v.OpenForkAt(e.DataFork())
}

// Size is the fork's recorded length.
func (r *ForkReaderAt) Size() int64 { return r.size }

var (
	errNegativeOffset = errors.New("hfs: negative offset")
	errNoExtent       = errors.New("no extent records where these bytes are")
)

// ReadAt reads len(p) bytes at offset off in the fork. What cannot be read ends
// the read with a *ForkReadError giving its file offset, after the bytes before
// it. Reading past the end returns io.EOF.
func (r *ForkReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errNegativeOffset
	}
	var n int
	for n < len(p) {
		pos := off + int64(n)
		if pos >= r.size {
			return n, io.EOF
		}
		i := sort.Search(len(r.ranges), func(i int) bool { return r.ranges[i].FileOffset > pos }) - 1
		fail := func(got int, block uint32, err error) (int, error) {
			n += got
			return n, &ForkReadError{
				CNID: r.ref.CNID, ForkType: r.ref.Type, Extent: i, Block: block,
				FileOffset: pos + int64(got), N: got, Err: err,
			}
		}
		if i < 0 || pos >= r.ranges[i].FileOffset+r.ranges[i].Length {
			return fail(0, 0, errNoExtent)
		}
		rng := r.ranges[i]
		within := pos - rng.FileOffset
		block := r.v.blockOf(rng.ImageOffset + within)
		if rng.Outside {
			return fail(0, block, errExtentOutside)
		}
		want := min(int64(len(p)-n), rng.Length-within)
		got, err := r.v.readAtN(rng.ImageOffset+within, p[n:n+int(want)])
		if int64(got) < want {
			if err == nil || errors.Is(err, io.EOF) {
				// io.EOF would say the fork ends here.
				err = fmt.Errorf("the image ends inside the fork: %w", io.ErrUnexpectedEOF)
			}
			return fail(got, block, err)
		}
		n += got
	}
	return n, nil
}
