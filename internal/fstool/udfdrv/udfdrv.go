// Package udfdrv reads UDF volumes for the filesystem tool.
package udfdrv

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strings"
	"time"

	"samuelks.com/datarescue/diskimage"
	"samuelks.com/datarescue/internal/fstool"
	"samuelks.com/datarescue/internal/humanize"
	"samuelks.com/datarescue/udf"
)

// Driver reads UDF.
type Driver struct{}

// New returns the UDF driver.
func New() *Driver { return &Driver{} }

func (*Driver) Name() string          { return "udf" }
func (*Driver) Summary() string       { return "UDF" }
func (*Driver) Flags(*fstool.FlagSet) {}

// Probe reports whether a UDF volume starts at off.
func (*Driver) Probe(r io.ReadSeeker, off, size int64) fstool.Verdict {
	ra, ok := r.(io.ReaderAt)
	if !ok {
		return fstool.Rejected() // an 86F floppy image
	}
	v, err := udf.Open(io.NewSectionReader(ra, off, math.MaxInt64-off), size)
	switch {
	case err == nil:
		return fstool.Recognized(v)
	case errors.Is(err, udf.ErrNotUDF):
		return fstool.Rejected()
	}
	return fstool.Unrecovered(err)
}

// PartitionMatches narrows nothing: UDF shares its type byte with NTFS and
// exFAT.
func (*Driver) PartitionMatches(byte) bool { return true }

// Open opens the volume, which is the one the probe opened where there was one.
func (*Driver) Open(im *diskimage.Image, hint any) (fstool.Volume, error) {
	v, ok := hint.(*udf.Volume)
	if !ok || v == nil {
		ra, err := im.ReaderAt()
		if err != nil {
			return nil, err
		}
		if v, err = udf.Open(ra, im.Size-im.Offset); err != nil {
			return nil, err
		}
	}
	return &volume{v: v, im: im}, nil
}

type volume struct {
	v  *udf.Volume
	im *diskimage.Image
}

type key struct{ e udf.Entry }

func (vo *volume) Bytes() int64 { return vo.v.Bytes() }
func (vo *volume) Close() error { return nil }

func (vo *volume) Walk(fn func(fstool.Entry) error) ([]fstool.Diagnostic, error) {
	err := vo.v.Walk(func(e udf.Entry) error { return fn(entryFor(e)) })
	return vo.Diagnostics(), err
}

func entryFor(e udf.Entry) fstool.Entry {
	size := e.Size
	if e.IsDir() {
		size = 0
	}
	return fstool.Entry{
		Path:    e.Path,
		Dir:     e.IsDir(),
		Size:    size,
		ModTime: e.ModTime,
		Mode:    fstool.ModeString(e.Mode),
		Symlink: e.Symlink,
		Special: e.Mode&(fs.ModeDevice|fs.ModeNamedPipe|fs.ModeSocket|fs.ModeIrregular) != 0,
		Key:     key{e: e},
	}
}

// Lookup has no index to use: a path is found by the walk.
func (vo *volume) Lookup(string) (fstool.Entry, error) {
	return fstool.Entry{}, fstool.ErrNoLookup
}

func (vo *volume) Open(e fstool.Entry) (fstool.Reader, error) {
	k, ok := e.Key.(key)
	if !ok {
		return nil, fmt.Errorf("udfdrv: %s has no file entry", e.Path)
	}
	return vo.v.OpenFile(k.e)
}

// Damage is how much of an entry's data lies in ranges the rescue never
// recovered.
func (vo *volume) Damage(e fstool.Entry) (int64, int) {
	k, ok := e.Key.(key)
	if !ok || vo.im.MapPath == "" || e.Symlink != "" {
		return 0, 0
	}
	var lost int64
	var ranges int
	vo.v.Ranges(k.e, func(rg udf.ImageRange) {
		for _, b := range vo.im.Unrecovered(vo.im.Offset+rg.ImageOffset, rg.Length) {
			lost += b.Size
			ranges++
		}
	})
	return lost, ranges
}

func (vo *volume) Diagnostics() []fstool.Diagnostic {
	issues := vo.v.Issues()
	out := make([]fstool.Diagnostic, 0, len(issues))
	for _, is := range issues {
		out = append(out, fstool.Diagnostic{Path: is.Path, Kind: "udf", Damage: true, Text: is.Err.Error()})
	}
	return out
}

func (vo *volume) Info(w io.Writer) error {
	p := func(format string, args ...any) {
		fmt.Fprintf(w, format+"\n", args...) //nolint:errcheck // report output
	}
	p("Volume name:  %s", humanize.Printable(vo.v.Label))
	if r := vo.v.Revision; r != 0 {
		p("Revision:     %x.%02x", r>>8, r&0xFF)
	}
	if !vo.v.Created.IsZero() {
		p("Created:      %s", vo.v.Created.Format(time.DateTime+" -07:00"))
	}
	p("Block size:   %d bytes", vo.v.BlockSize)
	p("Partitions:   %s", strings.Join(vo.v.Partitions(), ", "))
	p("Size:         %s", humanize.Bytes(vo.Bytes()))
	return nil
}
