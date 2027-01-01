// Package diskimage locates a filesystem inside a disk image so the filesystem
// parsers do not each need their own copy of "where does it start".
package diskimage

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"samuelks.com/datarescue/apm"
	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/gpt"
	"samuelks.com/datarescue/img86f"
	"samuelks.com/datarescue/internal/compressed"
	"samuelks.com/datarescue/mbr"
)

// Match is what an Accept predicate found at one offset.
type Match int

const (
	// NoMatch means no filesystem starts there.
	NoMatch Match = iota
	// SpareMatch means one was recognized only by a backup copy of its header,
	// which can outlive the filesystem it belonged to. The first one is used,
	// and only when nothing matches fully anywhere in the image.
	SpareMatch
	// FullMatch means a filesystem starts there. The first one is used.
	FullMatch
)

// Options control how the filesystem is located within an image.
type Options struct {
	// Offset is the byte offset of the filesystem. A negative value means
	// auto-detect: try offset 0, then scan the partition table.
	Offset int64
	// Partition selects a 1-based partition, or 0 to pick automatically.
	Partition int
	// Geometry is an "SPT:HEADS:BPS" override for 86F floppy images, which
	// carry no geometry of their own.
	Geometry string
	// Map is the ddrescue map recording which of the image's ranges were
	// recovered. Empty picks up the sidecar beside the image when there is one;
	// NoMap ignores even that. Both are ddrescue.Options, resolved by
	// ddrescue.Resolve so every tool finds a map the same way.
	Map string
	// NoMap opens the image bytes as they are, even when a map sits beside it.
	NoMap bool
	// Accept reports whether a filesystem starts at the given offset. It is the
	// caller's parser: whatever it accepts is what auto-detection looks for.
	// size is how much of the image a volume there can cover, up to the end of
	// its partition.
	Accept func(r io.ReadSeeker, offset, size int64) Match
	// PartitionMatches optionally narrows which MBR partition types are tried
	// during auto-detection. Nil tries every used partition.
	PartitionMatches func(partitionType byte) bool
	// APMPartitionMatches optionally narrows which Apple partition map entries
	// are tried, by pmParType. Nil tries every entry that could hold a
	// filesystem, which excludes free space, the map itself and the driver
	// partitions.
	//
	// It is a second predicate rather than a generalization of the one above
	// because the two schemes type a partition differently — a one-byte code
	// against a 32-byte string — and collapsing them behind an interface is
	// more machinery than three call sites justify.
	APMPartitionMatches func(partitionType string) bool
	// inspect is told of every candidate, and none is accepted.
	inspect func(*Image)
}

// Survey calls fn with every place in the image at path where a volume can
// start, in the order Open tries them, without choosing one. An image can hold
// several: a hybrid disc has one filesystem for each kind of computer. The
// Image is only good during the call.
func Survey(path string, opts Options, fn func(*Image)) error {
	opts.Offset, opts.Partition = -1, 0
	opts.Accept, opts.PartitionMatches, opts.APMPartitionMatches = nil, nil, nil
	opts.inspect = fn
	im, err := Open(path, opts)
	if err == nil {
		return im.Close()
	}
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Image is a located filesystem: a reader positioned over the whole image and
// the byte offset at which the filesystem starts.
//
// In an image of whole CD sectors, a volume that had to be looked for in their
// user data is described in terms of it: Reader holds nothing else, and Offset,
// Size and Blocks count its bytes and not the image's.
type Image struct {
	Reader io.ReadSeeker
	Offset int64
	// Size is the byte range the located filesystem may draw on: the image's
	// own length for a volume at an offset, the located partition's own end for
	// one found in a partition table. The partition's end bounds lengths read
	// from the partition table and lets a filesystem find its own backup
	// structures: an HFS alternate master directory block sits in the volume's
	// second-to-last sector, and nothing in the volume says where that is.
	Size int64
	// Source describes where the filesystem was found, for diagnostics.
	Source string
	// Partition is the number that selects the volume's partition, or 0 when it
	// is not in one or its partition cannot be selected.
	Partition int
	// MapPath is the ddrescue map the image was opened through, empty when
	// there was none. Blocks holds its contents, which tell whether a range of
	// the image is data or a hole the rescue never filled.
	MapPath string
	Blocks  []ddrescue.Block
	// Issues is what reading the partition table found wrong with it.
	Issues []Issue
	closer io.Closer
}

// Issue is a finding about the partition table.
type Issue struct {
	Text string
	// Damage marks a problem with the medium, as opposed to a remark.
	Damage bool
}

// Unrecovered returns the parts of an image byte range the map does not mark
// finished. Without a map nothing is known to be missing, so it returns
// nothing: a read is then the only way to find damage.
func (im *Image) Unrecovered(off, size int64) []ddrescue.Block {
	if len(im.Blocks) == 0 {
		return nil
	}
	return ddrescue.Unrecovered(im.Blocks, off, size)
}

// ReaderAt is the image as an io.ReaderAt positioned at the filesystem, for a
// parser that reads by offset rather than by seeking. The offset is folded in
// here so no caller has to remember to add it.
//
// An 86F image is decoded track by track and has no ReaderAt. That loses
// nothing: no ISO 9660 or HFS volume lives in an 86Box PC floppy image.
func (im *Image) ReaderAt() (io.ReaderAt, error) {
	ra, ok := im.Reader.(io.ReaderAt)
	if !ok {
		return nil, errors.New("diskimage: this image is decoded track by track and cannot be read at a byte offset")
	}
	size := im.Size - im.Offset
	if size <= 0 {
		size = math.MaxInt64 - im.Offset
	}
	return io.NewSectionReader(ra, im.Offset, size), nil
}

func (im *Image) Close() error {
	if im.closer == nil {
		return nil
	}
	return im.closer.Close()
}

// ErrNotFound reports that no filesystem the caller accepts was located.
var ErrNotFound = errors.New("diskimage: no filesystem found in image")

// ErrNoSuchPartition reports a partition number the table does not hold. That
// is the operator asking for something that is not there, not damage to the
// medium, so a caller turns it into a usage error. It is detected here because
// the table has to be read before anyone can know.
var ErrNoSuchPartition = errors.New("diskimage: partition not present in the partition table")

// ErrOffsetPastEnd reports an offset the image does not reach, which like
// ErrNoSuchPartition is a mistake on the command line.
var ErrOffsetPastEnd = errors.New("diskimage: offset is past the end of the image")

// NotFoundError carries the rescue map alongside the failure to find a
// filesystem. The map often explains the failure: a volume descriptor or boot
// sector that was never recovered is exactly the case where nothing can be
// located. With the map, a caller that reports ErrNotFound can still say what
// the image lost, rather than printing the least output in the case the map
// exists for.
type NotFoundError struct {
	// MapPath is the map the image was opened through, empty when there was
	// none.
	MapPath string
	Blocks  []ddrescue.Block
	// Size is the image's length, so the caller can measure the damage over it.
	Size int64
	// Issues is what reading the partition table found wrong with it.
	Issues []Issue
	Err    error
}

func (e *NotFoundError) Error() string { return e.Err.Error() }
func (e *NotFoundError) Unwrap() error { return e.Err }

// Open locates a filesystem in the image at path. An ".86f" path is decoded as
// an 86Box floppy image and presented as a linear sector stream.
func Open(path string, opts Options) (*Image, error) {
	if strings.HasSuffix(strings.ToLower(path), ".86f") {
		if opts.Map != "" {
			return nil, errors.New("diskimage: a ddrescue map does not apply to an 86F image, whose sectors are decoded from track data rather than read at a byte offset")
		}
		return open86F(path, opts)
	}

	src, err := ddrescue.OpenSource(path, ddrescue.Options{Map: opts.Map, NoMap: opts.NoMap})
	if err != nil {
		return nil, err
	}
	im, err := locate(src.Reader(), src, src.Size, opts)
	if err != nil {
		// The map can explain why no filesystem was located, so it is returned
		// with the failure rather than discarded with the source.
		err = notFound(err, src.Raw(), src.MapPath, src.Blocks, src.Size)
		src.Close() //nolint:errcheck // best-effort cleanup on the error path
		return nil, err
	}
	im.MapPath, im.Blocks = src.MapPath, src.Blocks
	if u, ok := im.Reader.(*userReader); ok {
		im.Blocks = u.blocks(src.Blocks)
	}
	return im, nil
}

// OpenReaderAt locates a filesystem in an image the caller already has, such
// as one stored inside an archive or another filesystem. size is the image's
// length: the partition tables are bounded by it, and a filesystem at offset 0
// is sized by it. The caller keeps ownership of ra, and the Image's Close does
// nothing.
//
// It detects the same layouts as Open. An 86F floppy image is recognized by
// its signature, since there is no file name to go by.
//
// Options.Map names a file beside an image on disk and is refused here, and
// NoMap has nothing to ignore. A caller holding a rescue map reads through it
// by passing ddrescue.NewReader(ra, blocks) as ra; Image.Blocks is then empty,
// so Unrecovered reports nothing and the caller asks the blocks itself.
func OpenReaderAt(ra io.ReaderAt, size int64, opts Options) (*Image, error) {
	if opts.Map != "" {
		return nil, errors.New("diskimage: a map file does not apply to a caller-supplied reader; wrap the reader in ddrescue.NewReader instead")
	}
	if size < 0 {
		return nil, fmt.Errorf("diskimage: negative image size %d", size)
	}
	sr := io.NewSectionReader(ra, 0, size)
	if is86F(ra) {
		disk, err := img86f.OpenReader(sr, size)
		if err != nil {
			return nil, fmt.Errorf("diskimage: open 86F image: %w", err)
		}
		return from86F(disk, opts)
	}
	im, err := locate(sr, nil, size, opts)
	if err != nil {
		return nil, notFound(err, ra, "", nil, size)
	}
	return im, nil
}

// tableError carries the partition table's issues with the failure to find a
// filesystem through it.
type tableError struct {
	issues []Issue
	err    error
}

func (e *tableError) Error() string { return e.err.Error() }
func (e *tableError) Unwrap() error { return e.err }

// is86F reports whether the image starts with the 86F signature.
func is86F(ra io.ReaderAt) bool {
	var magic [4]byte
	n, _ := ra.ReadAt(magic[:], 0) // a short or failed read means it is not one
	return n == len(magic) && string(magic[:]) == img86f.Magic
}

// notFound turns a failure to find a filesystem into a *NotFoundError carrying
// the map, adding a hint when the image is a compressed file. Any other error
// is returned as it is.
func notFound(err error, raw io.ReaderAt, mapPath string, blocks []ddrescue.Block, size int64) error {
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	nf := &NotFoundError{MapPath: mapPath, Blocks: blocks, Size: size, Err: compressedHint(raw, err)}
	if te, ok := errors.AsType[*tableError](err); ok {
		nf.Issues = te.issues
	}
	return nf
}

// compressedHint adds a hint to err when an image that held nothing
// recognizable is a compressed file, the likeliest reason for the failure.
func compressedHint(ra io.ReaderAt, err error) error {
	b := make([]byte, 8)
	n, _ := ra.ReadAt(b, 0) // a short or failed read just means no hint
	if h := compressed.Hint(b[:n]); h != "" {
		return fmt.Errorf("%w%s", err, h)
	}
	return err
}

func locate(r io.ReadSeeker, closer io.Closer, size int64, opts Options) (*Image, error) {
	if opts.Offset >= 0 {
		if opts.Offset >= size {
			return nil, fmt.Errorf("%w: %d of %d bytes", ErrOffsetPastEnd, opts.Offset, size)
		}
		return &Image{Reader: r, Offset: opts.Offset, Size: size, Source: fmt.Sprintf("offset %d", opts.Offset), closer: closer}, nil
	}
	c := &candidates{r: r, closer: closer, accept: opts.Accept, inspect: opts.inspect}
	im, err := c.locate(size, opts)
	if im != nil {
		return im, nil
	}
	// Only a parser that knows CD sectors can find anything in an image of whole
	// ones, so the others, and the partition tables, are given the user data.
	if ra, ok := r.(io.ReaderAt); ok {
		if u := newUserReader(ra, size); u != nil {
			c.r = u
			if im, err = c.locate(u.Size(), opts); im != nil {
				im.Source += fmt.Sprintf(", in %d-byte sectors", u.geom.SectorSize)
				return im, nil
			}
		}
	}
	if c.spare != nil {
		return c.spare, nil
	}
	return nil, err
}

// candidates asks the caller about one possible volume after another.
type candidates struct {
	r      io.ReadSeeker
	closer io.Closer
	accept func(io.ReadSeeker, int64, int64) Match
	// inspect replaces accept in a survey.
	inspect func(*Image)
	// spare is the first SpareMatch.
	spare *Image
}

// try returns im, a possible volume, if it matches fully.
func (c *candidates) try(im *Image) *Image {
	if c.inspect != nil {
		c.inspect(im)
		return nil
	}
	match := FullMatch
	if c.accept != nil {
		match = c.accept(im.Reader, im.Offset, im.Size-im.Offset)
	}
	switch match {
	case FullMatch:
		return im
	case SpareMatch:
		if c.spare == nil {
			c.spare = im
		}
	case NoMatch:
	}
	return nil
}

func (c *candidates) locate(size int64, opts Options) (*Image, error) {
	// An unpartitioned image (a floppy, or a partition dumped on its own) has
	// the filesystem at offset 0.
	if opts.Partition == 0 {
		im := c.try(&Image{Reader: c.r, Offset: 0, Size: size, Source: "offset 0 (no partition table)", closer: c.closer})
		if im != nil {
			return im, nil
		}
	}

	ra, ok := c.r.(io.ReaderAt)
	if !ok {
		return nil, ErrNotFound
	}

	// The Apple partition map is tried first, then the GUID partition table, whose
	// disks have an MBR that covers it. On a disk carrying only one
	// scheme the other's probe costs two 512-byte reads and stops, so the order
	// only decides a hybrid disc that carries both — and there the Apple map is
	// the one describing the Mac volumes.
	//
	// A table that leads to nothing sends the search on to the next, and the
	// first one's failure is what is reported when none does.
	var issues []Issue
	var firstErr error
	for _, scheme := range []func(io.ReaderAt, int64, Options) (*Image, error){c.locateAPM, c.locateGPT, c.locateMBR} {
		im, err := scheme(ra, size, opts)
		if im != nil {
			im.Issues = append(issues, im.Issues...)
			return im, nil
		}
		if err == nil {
			continue
		}
		if opts.Partition > 0 || !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if te, ok := errors.AsType[*tableError](err); ok {
			issues = append(issues, te.issues...)
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// locateGPT looks for the filesystem in a GUID partition table. It returns a nil
// image and a nil error when the disk has none.
func (c *candidates) locateGPT(ra io.ReaderAt, size int64, opts Options) (*Image, error) {
	t, err := gpt.Read(ra, size)
	switch {
	case errors.Is(err, gpt.ErrNotGPT):
		return nil, nil
	case err != nil:
		return nil, &tableError{
			issues: []Issue{{Text: err.Error(), Damage: true}},
			err:    fmt.Errorf("%w: the GUID partition table is lost", ErrNotFound),
		}
	}
	issues := make([]Issue, 0, len(t.Issues))
	for _, is := range t.Issues {
		issues = append(issues, Issue{Text: "GUID partition table: " + is.Text, Damage: true})
	}
	image := func(p *gpt.Partition) *Image {
		source := fmt.Sprintf("GPT partition %d (%s", p.Index, p.Type.TypeName())
		if p.Name != "" {
			source += fmt.Sprintf(", %q", p.Name)
		}
		return &Image{
			Reader:    c.r,
			Offset:    p.Offset,
			Size:      p.Offset + p.Size,
			Source:    source + ")",
			Partition: p.Index,
			Issues:    issues,
			closer:    c.closer,
		}
	}
	if opts.Partition > 0 {
		for i := range t.Partitions {
			if t.Partitions[i].Index == opts.Partition {
				return image(&t.Partitions[i]), nil
			}
		}
		for _, is := range t.Issues {
			if is.Entry == opts.Partition {
				// Asking for it was not a mistake.
				return nil, fmt.Errorf("diskimage: partition %d cannot be located: %s", opts.Partition, is.Text)
			}
		}
		return nil, fmt.Errorf("%w: partition %d in the GUID partition table", ErrNoSuchPartition, opts.Partition)
	}
	// The EFI system partition is usually first and rarely the one wanted.
	for _, system := range []bool{false, true} {
		for i := range t.Partitions {
			p := &t.Partitions[i]
			if (p.Type.String() == gpt.EFISystem) != system {
				continue
			}
			if im := c.try(image(p)); im != nil {
				return im, nil
			}
		}
	}
	return nil, &tableError{
		issues: issues,
		err:    fmt.Errorf("%w: the GUID partition table lists no partition holding one", ErrNotFound),
	}
}

// locateMBR looks for the filesystem in the MBR's partitions.
func (c *candidates) locateMBR(ra io.ReaderAt, _ int64, opts Options) (*Image, error) {
	parts, err := mbr.Partitions(ra)
	var issues []Issue
	if errors.Is(err, mbr.ErrChain) {
		issues = append(issues, Issue{Text: err.Error(), Damage: true})
		err = nil
	}
	if err != nil {
		if errors.Is(err, mbr.ErrNotMBR) {
			if opts.Partition > 0 {
				// Asking for a partition on an image with no partition table
				// is the same mistake as asking for one the table does not
				// hold, and neither can be judged before the table is read.
				return nil, fmt.Errorf("%w: partition %d, and this image has no partition table",
					ErrNoSuchPartition, opts.Partition)
			}
			return nil, fmt.Errorf("%w: nothing at offset 0 and no partition table", ErrNotFound)
		}
		return nil, fmt.Errorf("diskimage: reading partition table: %w", err)
	}
	if len(parts) == 0 {
		return nil, &tableError{issues: issues, err: fmt.Errorf("%w: partition table lists no usable partitions", ErrNotFound)}
	}

	if opts.Partition > 0 {
		for i := range parts {
			if p := &parts[i]; p.Index == opts.Partition && !p.Logical {
				return c.mbrImage(p, issues), nil
			}
		}
		return nil, fmt.Errorf("%w: partition %d", ErrNoSuchPartition, opts.Partition)
	}

	for i := range parts {
		p := &parts[i]
		if opts.PartitionMatches != nil && !opts.PartitionMatches(p.PartitionType) {
			continue
		}
		if im := c.try(c.mbrImage(p, issues)); im != nil {
			return im, nil
		}
	}
	return nil, &tableError{issues: issues, err: ErrNotFound}
}

// mbrImage describes a volume in an MBR partition.
func (c *candidates) mbrImage(p *mbr.Entry, issues []Issue) *Image {
	kind, number := "partition", p.Index
	if p.Logical {
		kind, number = "logical partition", 0
	}
	return &Image{
		Partition: number,
		Reader:    c.r,
		Offset:    p.Offset(),
		Size:      mbrEnd(p),
		Source:    fmt.Sprintf("%s %d (%s)", kind, p.Index, mbr.TypeName(p.PartitionType)),
		Issues:    issues,
		closer:    c.closer,
	}
}

// mbrEnd is the byte range an MBR partition covers: the partition's own end as
// an absolute image offset. Both MBR paths bound the located filesystem by it,
// for the reason apmImage gives: a volume sized as the whole image cannot find
// backup structures that are located relative to its own end.
func mbrEnd(p *mbr.Entry) int64 {
	return p.Offset() + int64(p.NumberOfSectors)*mbr.SectorSize
}

// locateAPM looks for the filesystem in an Apple partition map. It returns a
// nil image and a nil error when the disk carries no such map, which sends the
// caller on to the next kind of table.
func (c *candidates) locateAPM(ra io.ReaderAt, size int64, opts Options) (*Image, error) {
	m, err := apm.ReadMap(ra, size)
	if err != nil {
		if errors.Is(err, apm.ErrNotAPM) {
			return nil, nil
		}
		// A map block that would not read is a finding about the medium and
		// not "this disk has no Apple map", so it is not swallowed.
		return nil, fmt.Errorf("diskimage: reading the Apple partition map: %w", err)
	}

	issues := make([]Issue, 0, len(m.Issues))
	for _, is := range m.Issues {
		issues = append(issues, Issue{Text: "Apple partition map: " + is.String(), Damage: is.Damage})
	}

	// The number is the entry's position in the map, which is its block, so
	// what a listing prints is what an operator types. Numbering only the
	// entries that could hold a filesystem would produce numbers the disk does
	// not record, and would renumber everything after an entry that could not be
	// read.
	if opts.Partition > 0 {
		for i := range m.Entries {
			e := &m.Entries[i]
			if e.Index != opts.Partition {
				continue
			}
			return apmImage(c.r, c.closer, e, issues), nil
		}
		for _, is := range m.Issues {
			if is.Block == opts.Partition {
				// The map has the entry and it is unusable, so asking for it was
				// not a mistake.
				return nil, fmt.Errorf("diskimage: partition %d cannot be located: %s", opts.Partition, is)
			}
		}
		return nil, fmt.Errorf("%w: partition %d of %d in the Apple partition map",
			ErrNoSuchPartition, opts.Partition, len(m.Entries))
	}

	matches := opts.APMPartitionMatches
	if matches == nil {
		matches = apm.IsFilesystem
	}
	for i := range m.Entries {
		e := &m.Entries[i]
		if e.Unused() || !matches(e.TypeName()) {
			continue
		}
		if im := c.try(apmImage(c.r, c.closer, e, issues)); im != nil {
			return im, nil
		}
	}
	return nil, &tableError{
		issues: issues,
		err:    fmt.Errorf("%w: the Apple partition map lists no partition holding one", ErrNotFound),
	}
}

// apmImage describes a filesystem found in an Apple partition.
//
// Size is the partition's own length and not the image's, which HFS depends on:
// its spare master directory block sits two logical blocks from the end of the
// volume, and no field inside the volume says where that is.
func apmImage(r io.ReadSeeker, closer io.Closer, e *apm.Entry, issues []Issue) *Image {
	source := fmt.Sprintf("Apple partition %d (%s", e.Index, apm.TypeDescription(e.TypeName()))
	if name := e.PartName(); name != "" {
		source += fmt.Sprintf(", %q", name)
	}
	return &Image{
		Reader:    r,
		Offset:    e.Offset(),
		Size:      e.Offset() + e.Size(),
		Source:    source + ")",
		Partition: e.Index,
		Issues:    issues,
		closer:    closer,
	}
}

func open86F(path string, opts Options) (*Image, error) {
	disk, err := img86f.Open(path)
	if err != nil {
		return nil, fmt.Errorf("diskimage: open 86F image: %w", err)
	}
	return from86F(disk, opts)
}

// from86F presents a decoded 86F image as a linear sector stream. The Image
// takes over the Disk and closes it.
func from86F(disk *img86f.Disk, opts Options) (*Image, error) {
	var err error
	var spt, heads, bps int
	if opts.Geometry != "" {
		spt, heads, bps, err = ParseGeometry(opts.Geometry)
	} else {
		spt, heads, bps, err = img86f.DetectGeometry(disk)
		if err != nil {
			err = fmt.Errorf("%w\nuse -geometry SPT:HEADS:BPS to specify geometry manually (e.g. -geometry 18:2:512)", err)
		}
	}
	if err != nil {
		disk.Close() //nolint:errcheck // best-effort cleanup on the error path
		return nil, err
	}
	lr, err := img86f.NewLinearReader(disk, spt, heads, bps)
	if err != nil {
		disk.Close() //nolint:errcheck // best-effort cleanup on the error path
		return nil, err
	}
	// The decoded length comes from the reader rather than from the geometry
	// multiplied out again, so the two cannot disagree.
	size, err := lr.Seek(0, io.SeekEnd)
	if err != nil {
		disk.Close() //nolint:errcheck // best-effort cleanup on the error path
		return nil, fmt.Errorf("diskimage: sizing 86F image: %w", err)
	}
	if _, err := lr.Seek(0, io.SeekStart); err != nil {
		disk.Close() //nolint:errcheck // best-effort cleanup on the error path
		return nil, fmt.Errorf("diskimage: rewinding 86F image: %w", err)
	}
	return &Image{
		Reader: lr,
		Offset: 0,
		Size:   size,
		Source: fmt.Sprintf("86F image, geometry %d:%d:%d", spt, heads, bps),
		closer: disk,
	}, nil
}

// ParseGeometry parses an "SPT:HEADS:BPS" geometry string.
func ParseGeometry(s string) (spt, heads, bps int, err error) {
	parts := strings.SplitN(s, ":", 3)
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("geometry %q: expected SPT:HEADS:BPS (e.g. 18:2:512)", s)
	}
	vals := make([]int, 3)
	names := [3]string{"SPT", "HEADS", "BPS"}
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v <= 0 {
			return 0, 0, 0, fmt.Errorf("geometry %s=%q: must be a positive integer", names[i], p)
		}
		vals[i] = v
	}
	return vals[0], vals[1], vals[2], nil
}
