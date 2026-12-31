package udf

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	"samuelks.com/datarescue/iso"
)

// ErrNotUDF reports that nothing at the start of the reader says it is a UDF
// volume. A volume that says so and does not open is a different error.
var ErrNotUDF = errors.New("udf: no UDF volume found")

// Volume is an open UDF volume. It is not safe for concurrent use.
type Volume struct {
	// Label is the logical volume's name.
	Label string
	// Revision is the UDF revision, such as 0x0201, or 0 when it is not
	// recorded.
	Revision uint16
	// Created is when the volume was made.
	Created time.Time
	// BlockSize is the size of a logical block, which is also the sector size.
	BlockSize int

	ra   io.ReaderAt // the image's user data
	geom iso.Geometry
	size int64 // of ra

	parts []partition
	root  address

	issues []Issue
}

// Issue is something wrong with the volume.
type Issue struct {
	// Path is the file or folder it concerns, empty for the volume itself.
	Path string
	Err  error
}

func (i Issue) String() string {
	if i.Path == "" {
		return i.Err.Error()
	}
	return i.Path + ": " + i.Err.Error()
}

func (v *Volume) issue(path string, format string, args ...any) {
	v.issues = append(v.issues, Issue{Path: path, Err: fmt.Errorf(format, args...)})
}

// Issues returns the problems noticed so far and clears the list.
func (v *Volume) Issues() []Issue {
	out := v.issues
	v.issues = nil
	return out
}

// cooked is the user data of an image with raw sectors, end to end.
type cooked struct {
	ra io.ReaderAt
	g  iso.Geometry
}

func (c cooked) offset(off int64) int64 {
	return off/iso.UserDataSize*int64(c.g.SectorSize) + int64(c.g.DataOffset) + off%iso.UserDataSize
}

func (c cooked) ReadAt(p []byte, off int64) (int, error) {
	var total int
	for total < len(p) {
		n := min(len(p)-total, iso.UserDataSize-int(off%iso.UserDataSize))
		got, err := c.ra.ReadAt(p[total:total+n], c.offset(off))
		total += got
		if got < n {
			return total, err
		}
		off += int64(n)
	}
	return total, nil
}

// blockSizes are the sector sizes of the media UDF is written to, the usual one
// first.
var blockSizes = []int{2048, 512, 4096, 1024}

// Open opens the UDF volume that begins at the start of ra. size is how many
// bytes ra has: two of the three anchors are at its end.
func Open(ra io.ReaderAt, size int64) (*Volume, error) {
	recognized := false
	for _, sectorSize := range iso.SectorSizes {
		geoms, err := iso.Geometries(sectorSize)
		if err != nil {
			return nil, err
		}
		for _, g := range geoms {
			data, length, sizes := ra, size, blockSizes
			if g.SectorSize != iso.UserDataSize {
				data, length, sizes = cooked{ra, g}, size/int64(g.SectorSize)*iso.UserDataSize, blockSizes[:1]
			}
			recognized = recognized || hasRecognition(data)
			for _, bs := range sizes {
				v := &Volume{BlockSize: bs, ra: data, geom: g, size: length}
				anchors := v.anchors()
				if len(anchors) == 0 {
					continue
				}
				if err := v.open(anchors); err != nil {
					return nil, err
				}
				return v, nil
			}
		}
	}
	if !recognized {
		return nil, ErrNotUDF
	}
	// Every anchor is lost. The descriptors they lead to are near the front.
	for _, bs := range blockSizes {
		v := &Volume{BlockSize: bs, ra: ra, geom: iso.Geometry{SectorSize: iso.UserDataSize}, size: size}
		if err := v.open(nil); err == nil {
			v.issue("", "udf: every anchor is lost; the volume descriptors were found by searching")
			return v, nil
		}
	}
	return nil, errors.New("udf: the disc says it is UDF, and none of its anchors or volume descriptors can be read")
}

// hasRecognition looks for UDF's mark in the volume recognition sequence, which
// begins 32 KiB in. Its descriptors take up at least 2048 bytes each.
func hasRecognition(ra io.ReaderAt) bool {
	for i := range int64(16) {
		var b [6]byte
		if n, _ := ra.ReadAt(b[:], 32<<10+i*2048); n < len(b) {
			continue
		}
		if id := string(b[1:]); id == "NSR02" || id == "NSR03" {
			return true
		}
	}
	return false
}

// blockAt reads one sector of the image.
func (v *Volume) blockAt(n int64) ([]byte, error) {
	if n < 0 || n >= v.size/int64(v.BlockSize) {
		return nil, fmt.Errorf("udf: sector %d is past the end of the image", n)
	}
	b := make([]byte, v.BlockSize)
	if got, err := v.ra.ReadAt(b, n*int64(v.BlockSize)); got < len(b) {
		return nil, fmt.Errorf("udf: read sector %d: %w", n, cmp.Or(err, io.ErrUnexpectedEOF))
	}
	return b, nil
}

// located reads a descriptor of the volume structure, whose tag records the
// sector it is in.
func (v *Volume) located(n int64) (uint16, []byte, error) {
	b, err := v.blockAt(n)
	if err != nil {
		return 0, nil, err
	}
	id, err := checkTag(b)
	if err != nil {
		return 0, nil, err
	}
	if int64(le.Uint32(b[12:])) != n {
		return 0, nil, fmt.Errorf("%w: the one in sector %d belongs in sector %d", errTag, n, le.Uint32(b[12:]))
	}
	return id, b, nil
}

// anchors returns the anchors that read.
func (v *Volume) anchors() [][]byte {
	last := v.size/int64(v.BlockSize) - 1
	var out [][]byte
	for _, n := range []int64{256, last, last - 256, 512} {
		if id, b, err := v.located(n); err == nil && id == tagAnchor {
			out = append(out, b)
		}
	}
	return out
}

// maxDescriptors bounds a volume descriptor sequence, which needs six or so.
const maxDescriptors = 256

// descriptors holds the volume descriptors in force: of several of one kind,
// the one with the highest sequence number.
type descriptors struct {
	primary, logical []byte
	partitions       map[uint16][]byte
}

func newer(have, b []byte) bool { return have == nil || le.Uint32(b[16:]) > le.Uint32(have[16:]) }

func (d *descriptors) add(id uint16, b []byte) {
	switch id {
	case tagPrimaryVolume:
		if newer(d.primary, b) {
			d.primary = b
		}
	case tagLogicalVolume:
		if newer(d.logical, b) {
			d.logical = b
		}
	case tagPartition:
		if n := le.Uint16(b[22:]); newer(d.partitions[n], b) {
			d.partitions[n] = b
		}
	}
}

// sequence reads the descriptors in length bytes from sector start, returning
// what was wrong with any of them.
func (v *Volume) sequence(d *descriptors, length, start uint32) error {
	var damage error
	read := 0
	for n, end := int64(start), int64(start)+int64(length)/int64(v.BlockSize); n < end && read < maxDescriptors; read++ {
		id, b, err := v.located(n)
		n++
		switch {
		case err != nil:
			damage = cmp.Or(damage, err)
		case id == tagTerminating:
			return damage
		case id == tagVolumePointer:
			n = int64(le.Uint32(b[24:]))
			end = n + int64(le.Uint32(b[20:]))/int64(v.BlockSize)
		default:
			d.add(id, b)
		}
	}
	return damage
}

// open reads the volume the anchors lead to, or, with none, the one whose
// descriptors are found by looking for them.
func (v *Volume) open(anchors [][]byte) error {
	d := descriptors{partitions: make(map[uint16][]byte)}
	if len(anchors) == 0 {
		for n := range int64(maxDescriptors) {
			if id, b, err := v.located(n); err == nil {
				d.add(id, b)
			}
		}
	}
	seen := make(map[uint32]bool)
	for _, a := range anchors {
		// Each names the sequence and its reserve copy.
		for _, at := range []int{16, 24} {
			length, start := le.Uint32(a[at:]), le.Uint32(a[at+4:])
			if seen[start] {
				continue
			}
			seen[start] = true
			if err := v.sequence(&d, length, start); err != nil {
				v.issue("", "udf: a volume descriptor is damaged; there are two copies of each: %w", err)
			}
		}
	}
	if d.logical == nil {
		return errors.New("udf: no copy of the logical volume descriptor can be read")
	}
	if d.primary != nil {
		v.Created = decodeTime(d.primary[376:])
	}
	l := d.logical
	v.Label = decodeDString(l[84:212])
	v.Revision = le.Uint16(l[216+24:])
	if bs := le.Uint32(l[212:]); int64(bs) != int64(v.BlockSize) {
		return fmt.Errorf("udf: the logical block size is %d and the sector size %d, which is not supported", bs, v.BlockSize)
	}
	if err := v.loadPartitions(l, d.partitions); err != nil {
		return err
	}
	return v.loadFileSet(longAD(l[248:]).at)
}

func (v *Volume) loadFileSet(at address) error {
	b, err := v.readBlock(at)
	if err != nil {
		return fmt.Errorf("udf: read file set descriptor: %w", err)
	}
	if id, err := checkTag(b); err != nil || id != tagFileSet {
		return fmt.Errorf("udf: no file set descriptor in %s: %w", at, cmp.Or(err, errTag))
	}
	v.root = longAD(b[400:]).at
	fe, err := v.entry(v.root)
	if err != nil {
		return fmt.Errorf("udf: read root directory: %w", err)
	}
	if fe.fileType != typeDirectory {
		return errors.New("udf: the root is not a directory")
	}
	return nil
}

// partition maps the blocks of one partition of the logical volume to sectors.
type partition struct {
	kind          string
	start, length int64 // of the physical partition, in sectors

	// table lists where each block of a virtual partition is, as a block of
	// the physical one.
	table []uint32
	// packet is how many blocks of a sparable partition are replaced together,
	// and spared where the packets that were are now, by their first block.
	packet int64
	spared map[uint32]uint32
	// runs hold the blocks of a metadata partition in order.
	runs []run
}

const (
	kindPhysical = "physical"
	kindVirtual  = "virtual"
	kindSparable = "sparable"
	kindMetadata = "metadata"
)

var errOutside = errors.New("udf: the address is outside its partition")

// locate returns the sector an address is in and how many blocks from there on
// are consecutive.
func (v *Volume) locate(a address) (sector, count int64, err error) {
	if int(a.part) >= len(v.parts) {
		return 0, 0, fmt.Errorf("%w: there is no partition %d", errOutside, a.part)
	}
	p := &v.parts[a.part]
	block := int64(a.block)
	switch p.kind {
	case kindVirtual:
		if block >= int64(len(p.table)) || p.table[block] == math.MaxUint32 {
			return 0, 0, fmt.Errorf("%w: %s", errOutside, a)
		}
		block, count = int64(p.table[block]), 1
	case kindMetadata:
		for _, r := range p.runs {
			if n := r.length / int64(v.BlockSize); block >= n {
				block -= n
				continue
			} else if r.kind != runData {
				return 0, 0, fmt.Errorf("%w: %s", errOutside, a)
			} else {
				return r.off/int64(v.BlockSize) + block, n - block, nil
			}
		}
		return 0, 0, fmt.Errorf("%w: %s", errOutside, a)
	}
	if block >= p.length {
		return 0, 0, fmt.Errorf("%w: %s", errOutside, a)
	}
	if p.kind == kindSparable {
		in := block % p.packet
		count = min(p.packet-in, p.length-block)
		if to, ok := p.spared[uint32(block-in)]; ok { //nolint:gosec // block came from a uint32
			return int64(to) + in, count, nil
		}
		return p.start + block, count, nil
	}
	if count == 0 {
		count = p.length - block
	}
	return p.start + block, count, nil
}

// readBlock reads one block of a partition.
func (v *Volume) readBlock(a address) ([]byte, error) {
	n, _, err := v.locate(a)
	if err != nil {
		return nil, err
	}
	return v.blockAt(n)
}

// loadPartitions reads the partition maps of the logical volume descriptor.
func (v *Volume) loadPartitions(l []byte, physical map[uint16][]byte) error {
	maps := l[440:]
	maps = maps[:min(int64(len(maps)), int64(le.Uint32(l[264:])))]
	type late struct {
		index    int
		metadata [2]uint32
	}
	var after []late
	for range min(le.Uint32(l[268:]), 64) {
		if len(maps) < 6 || int(maps[1]) < 6 || int(maps[1]) > len(maps) {
			return errors.New("udf: the partition maps are damaged")
		}
		m := maps[:maps[1]]
		maps = maps[maps[1]:]

		p := partition{kind: kindPhysical}
		number := le.Uint16(m[4:])
		if m[0] == 2 && len(m) >= 64 {
			number = le.Uint16(m[38:])
			switch name := identifier(m[4:36]); name {
			case "*UDF Virtual Partition":
				p.kind = kindVirtual
				after = append(after, late{index: len(v.parts)})
			case "*UDF Metadata Partition":
				p.kind = kindMetadata
				after = append(after, late{index: len(v.parts), metadata: [2]uint32{le.Uint32(m[40:]), le.Uint32(m[44:])}})
			case "*UDF Sparable Partition":
				p.kind = kindSparable
				if p.packet = int64(le.Uint16(m[40:])); p.packet == 0 {
					return errors.New("udf: the sparable partition declares packets of no blocks")
				}
				v.loadSparing(&p, m)
			default:
				return fmt.Errorf("udf: partitions of type %q are not supported", name)
			}
		} else if m[0] != 1 {
			return fmt.Errorf("udf: partition map type %d is not supported", m[0])
		}
		d := physical[number]
		if d == nil {
			return fmt.Errorf("udf: no copy of the descriptor of partition %d can be read", number)
		}
		p.start, p.length = int64(le.Uint32(d[188:])), int64(le.Uint32(d[192:]))
		v.parts = append(v.parts, p)
	}
	if len(v.parts) == 0 {
		return errors.New("udf: the volume has no partitions")
	}
	// These are described by files in the physical partitions.
	for _, l := range after {
		p := &v.parts[l.index]
		base := slices.IndexFunc(v.parts, func(q partition) bool {
			return (q.kind == kindPhysical || q.kind == kindSparable) && q.start == p.start
		})
		if base < 0 {
			return fmt.Errorf("udf: the %s partition has no physical one under it", p.kind)
		}
		var err error
		if p.kind == kindVirtual {
			err = v.loadVAT(p, uint16(base)) //nolint:gosec // at most 64 partitions
		} else {
			err = v.loadMetadata(p, uint16(base), l.metadata) //nolint:gosec // see above
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// loadSparing reads the table of packets moved off defective sectors. There are
// up to four copies.
func (v *Volume) loadSparing(p *partition, m []byte) {
	var damage error
	for i := range min(int(m[42]), (len(m)-48)/4, 4) {
		at := int64(le.Uint32(m[48+4*i:]))
		b, err := v.sparingTable(at, int64(le.Uint32(m[44:])))
		if err != nil {
			damage = cmp.Or(damage, err)
			continue
		}
		p.spared = make(map[uint32]uint32)
		for e := b[56:]; len(e) >= 8 && len(p.spared) < int(le.Uint16(b[48:])); e = e[8:] {
			// The values from 0xFFFFFFF0 up mark an entry that is not in use.
			if from := le.Uint32(e); from < 0xFFFFFFF0 {
				p.spared[from] = le.Uint32(e[4:])
			}
		}
		return
	}
	v.issue("", "udf: no copy of the sparing table can be read, so files on replaced sectors read as they were before: %w",
		cmp.Or(damage, errTag))
}

func (v *Volume) sparingTable(at, size int64) ([]byte, error) {
	const maxTable = 1 << 20
	if size < 56 || size > maxTable || at*int64(v.BlockSize)+size > v.size {
		return nil, errors.New("udf: the sparing table has an impossible size or place")
	}
	b := make([]byte, size)
	if n, err := v.ra.ReadAt(b, at*int64(v.BlockSize)); n < len(b) {
		return nil, fmt.Errorf("udf: read sparing table: %w", err)
	}
	if identifier(b[16:48]) != "*UDF Sparing Table" {
		return nil, errors.New("udf: no sparing table where it is recorded")
	}
	return b, nil
}

// maxVATSearch is how far from the end of the image the virtual allocation
// table is looked for. It is in the last sector written, and a drive adds a few
// that hold nothing.
const maxVATSearch = 1024

const vat150 = "*UDF Virtual Alloc Tbl"

// loadVAT finds the newest virtual allocation table. An older one is the volume
// as it was before the last session, so using it is reported.
func (v *Volume) loadVAT(p *partition, base uint16) error {
	last := v.size/int64(v.BlockSize) - 1
	var lost error
	for n := last; n >= max(p.start, last-maxVATSearch); n-- {
		b, err := v.blockAt(n)
		if err != nil {
			lost = cmp.Or(lost, err)
			continue
		}
		//nolint:gosec // a sector number fits, and at is only for messages
		fe, err := v.parseEntry(b, address{block: uint32(n - p.start), part: base}, n)
		if err != nil || fe.fileType != typeVAT && fe.fileType != typeUnspecified {
			continue
		}
		data, err := v.readAll(fe, 1<<26)
		if err != nil {
			lost = cmp.Or(lost, err)
			continue
		}
		switch {
		case fe.fileType == typeVAT && len(data) >= 2 && int(le.Uint16(data)) <= len(data):
			data = data[le.Uint16(data):]
		case fe.fileType == typeUnspecified && len(data) >= 36 && identifier(data[len(data)-36:]) == vat150:
			data = data[:len(data)-36]
		default:
			continue
		}
		p.table = make([]uint32, len(data)/4)
		for i := range p.table {
			p.table[i] = le.Uint32(data[4*i:])
		}
		if lost != nil {
			v.issue("", "udf: a sector after the virtual allocation table did not read, so files written last may be missing: %w", lost)
		}
		return nil
	}
	return fmt.Errorf("udf: the virtual allocation table, at the end of the disc, was not found: %w", cmp.Or(lost, errTag))
}

// loadMetadata finds the blocks of a metadata partition through its file or the
// file's mirror.
func (v *Volume) loadMetadata(p *partition, base uint16, files [2]uint32) error {
	var damage error
	for i, at := range files {
		fe, err := v.entry(address{block: at, part: base})
		if err == nil {
			fe.resolve(v)
			err = fe.tailErr
		}
		if err != nil {
			damage = cmp.Or(damage, err)
			continue
		}
		if i > 0 {
			v.issue("", "udf: the metadata file is lost, so its mirror was used: %w", damage)
		}
		p.runs = fe.runs
		return nil
	}
	return fmt.Errorf("udf: neither copy of the metadata file can be read: %w", damage)
}

// Partitions describes the kinds of partition the volume has.
func (v *Volume) Partitions() []string {
	out := make([]string, len(v.parts))
	for i, p := range v.parts {
		out[i] = p.kind
	}
	return out
}

// Bytes is the space the partitions cover in the image.
func (v *Volume) Bytes() int64 {
	var n int64
	seen := make(map[int64]bool)
	for _, p := range v.parts {
		if !seen[p.start] {
			seen[p.start] = true
			n += p.length * int64(v.imageSector())
		}
	}
	return n
}

// End is where the last partition ends in the image, or 0 when the disc may be
// partly written, since a partition then covers all that could be.
func (v *Volume) End() int64 {
	var end int64
	for _, p := range v.parts {
		if p.kind == kindVirtual {
			return 0
		}
		end = max(end, p.start+p.length)
	}
	return end * int64(v.imageSector())
}

// imageSector is how many bytes of the image a block takes up.
func (v *Volume) imageSector() int {
	if v.geom.SectorSize == iso.UserDataSize {
		return v.BlockSize
	}
	return v.geom.SectorSize
}
