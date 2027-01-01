package iso

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"samuelks.com/datarescue/ddrescue"
)

// ErrNotISO9660 is returned when no ISO 9660 Primary Volume Descriptor is found.
var ErrNotISO9660 = errors.New("iso: no ISO 9660 Primary Volume Descriptor found")

// ErrIncompleteFile ends a FileReader for a multi-extent file whose chain of
// records stopped before its final extent. The bytes of the extents that were
// found are delivered first; how many are missing is unknown.
var ErrIncompleteFile = errors.New("iso: the file's later extents are missing")

// Extent is one contiguous run of a file's data.
type Extent struct {
	LBA  int64
	Size int64 // bytes of the file in this extent
	// Form2 is set when the extent's sectors are read as Mode 2 Form 2, which
	// hold Form2DataSize bytes each.
	Form2 bool
}

// SectorData returns how many bytes of the file each of the extent's sectors
// holds.
func (x Extent) SectorData() int64 {
	if x.Form2 {
		return Form2DataSize
	}
	return UserDataSize
}

// Sectors returns how many sectors the extent takes up.
func (x Extent) Sectors() int64 {
	return (x.Size + x.SectorData() - 1) / x.SectorData()
}

// DirEntry describes a file or directory encountered during Walk.
type DirEntry struct {
	Path     string // slash-separated, leading "/"
	IsDir    bool
	Symlink  string // non-empty → Rock Ridge symlink; StartLBA and Size are zero
	StartLBA int64  // the first extent's LBA
	Size     int64  // declared byte length; for a file, the sum of its extents

	// Extents is where a file's data is, in file order. Most files have one;
	// a file stored across several records (ISO 9660 Level 3, used for files
	// over 4 GiB) has one per record. It is nil for a directory or symlink.
	Extents []Extent
	// Incomplete marks a multi-extent file whose chain of records ended before
	// a final extent. Size then counts only the extents found, and reading it
	// ends with ErrIncompleteFile.
	Incomplete bool
	// Associated marks an associated file, which shares its name, and so its
	// Path, with the file it belongs to. Classic Mac discs use them for
	// resource forks.
	Associated bool
	// Interleaved marks a file recorded with gaps between runs of its data,
	// which this package does not read: opening it gives ErrInterleaved.
	Interleaved bool

	// ModTime is the Rock Ridge TF modify time when the record carries one,
	// else the directory record's recording date. It is zero when neither is
	// recorded or the one found is damaged.
	ModTime time.Time

	// Mode carries the entry's type and permissions. With a Rock Ridge PX
	// entry they are the POSIX mode it records, and HasPOSIX is set. Without
	// one, a directory is r-x and anything else r-- for everyone, which is how
	// a read-only medium with no recorded permissions is presented.
	Mode     fs.FileMode
	HasPOSIX bool
	UID, GID uint32 // from PX; zero without it

	// AccessTime, ChangeTime (attribute change) and CreateTime come from a
	// Rock Ridge TF entry and are zero when it does not record them.
	AccessTime time.Time
	ChangeTime time.Time
	CreateTime time.Time
}

// VolumeInfo is the descriptive metadata in the volume descriptors.
//
// The identifiers come from the Joliet descriptor when it is present and the
// field there is not blank, since Joliet can hold characters the primary
// descriptor cannot. The dates come from the primary descriptor and are zero
// when unset or damaged.
type VolumeInfo struct {
	Label        string
	Publisher    string
	DataPreparer string
	Application  string

	Created   time.Time
	Modified  time.Time
	Expires   time.Time
	Effective time.Time
}

// Reader reads ISO 9660 user data from a flat image file. It handles cooked
// (2048 bytes/sector) and raw (2352, or 2336 for Mode 2 without its header)
// images, and applies Joliet and Rock Ridge names when present.
//
// A Reader is safe for concurrent use when its io.ReaderAt is. Everything the
// walk and the name decoding depend on is settled when the image is opened,
// and Walk keeps its state per call. A FileReader is for one goroutine.
type Reader struct {
	ra   io.ReaderAt
	geom Geometry
	// start is the image sector the volume's session begins at.
	start int64
	// first is the disc address of the image's first sector, which is not 0 in
	// an image made from a later session alone.
	first int64

	// PrimaryLost is set when the primary volume descriptor is lost and the
	// Joliet or the enhanced one is used in its place.
	PrimaryLost bool

	// Plain ISO 9660 PVD fields
	volume       VolumeInfo
	totalSectors int64

	joliet VolumeInfo // the Joliet descriptor's identifiers
	trees  [treeCount]tree
	names  NameSource
	// sharedEnhanced is set when the enhanced descriptor points at the primary
	// tree, whose names then follow its rules.
	sharedEnhanced bool

	// issues records damage found while opening the volume. Without it, a
	// supplementary descriptor that could not be read would silently lose
	// Joliet, leaving mangled 8.3 names with no explanation.
	issues []string

	// mu guards walkIssues, the damage the most recently finished Walk found.
	mu         sync.Mutex
	walkIssues []string
}

// treeKind is one of the directory trees a disc can have. Each holds every file,
// under the names its own volume descriptor allows.
type treeKind int

const (
	treePrimary treeKind = iota
	treeJoliet
	// treeEnhanced belongs to the enhanced volume descriptor of ISO 9660:1999,
	// whose names can be 207 characters of any kind. Most writers point it at
	// the primary tree, and it is then not a tree of its own.
	treeEnhanced
	treeCount
)

func (k treeKind) String() string {
	switch k {
	case treeJoliet:
		return "Joliet"
	case treeEnhanced:
		return "enhanced"
	case treePrimary, treeCount:
	}
	return "primary"
}

type tree struct {
	lba, size int64 // of the root directory; lba is 0 when there is no such tree
	time      time.Time
	rr        treeRR // Rock Ridge as the root records it, settled at open
	// lost is set when the root would not read and the primary one did.
	lost bool

	pathTables  pathTableLocation
	pathOnce    sync.Once
	pathRecords []pathRecord
}

// maxVolumeDescriptors bounds the descriptor scan. The set terminator normally
// ends it, but on a damaged image that byte may never appear.
const maxVolumeDescriptors = 64

// Issues returns the damage found so far: what could not be read when the
// image was opened, and what the most recently finished Walk could not read.
// The second half is only complete once Walk has run.
func (r *Reader) Issues() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.issues)+len(r.walkIssues))
	out = append(out, r.issues...)
	return append(out, r.walkIssues...)
}

// ErrPVDUnrecovered reports that the primary volume descriptor lies in a range
// the rescue never recovered. The image cannot be identified, which is not the
// same as it not being an ISO: another rescue pass at LBA 16 would settle it.
// Reporting "no ISO 9660 descriptor found" instead would send an operator
// looking for the wrong problem.
var ErrPVDUnrecovered = errors.New("iso: the primary volume descriptor was never recovered")

// OpenReader probes the sector size of an image the caller already has open,
// such as an image read through its rescue map. The caller keeps ownership of
// ra and closes it; the Reader owns nothing.
//
// When there is no primary volume descriptor at any sector size, the volume is
// opened from its Joliet or enhanced descriptor. PrimaryLost reports that.
func OpenReader(ra io.ReaderAt) (*Reader, error) {
	return open(ra, geometries, 0)
}

// OpenReaderWithSectorSize is OpenReader for an image whose sector size is
// already known.
func OpenReaderWithSectorSize(ra io.ReaderAt, sectorSize int) (*Reader, error) {
	geoms, err := Geometries(sectorSize)
	if err != nil {
		return nil, err
	}
	return open(ra, geoms, 0)
}

// OpenSession opens the volume in a later session of a disc, which begins at
// sector start of the image. Addresses on the volume count from the start of
// the disc, and can lead to files in the sessions before it.
func OpenSession(ra io.ReaderAt, sectorSize int, start int64) (*Reader, error) {
	geoms, err := Geometries(sectorSize)
	if err != nil {
		return nil, err
	}
	return open(ra, geoms, start)
}

func open(ra io.ReaderAt, geoms []Geometry, start int64) (*Reader, error) {
	var unrecovered error
	for _, g := range geoms {
		r := &Reader{ra: ra, geom: g, start: start}
		pvd, err := r.ReadSector(start + 16)
		if err != nil {
			// A range the rescue never recovered means something different
			// from a short image.
			if unrecovered == nil && errors.Is(err, ddrescue.ErrNotRecovered) {
				unrecovered = err
			}
			continue
		}
		if !isPVD(pvd) {
			continue
		}
		if err := r.init(pvd); err != nil {
			return nil, err
		}
		return r, nil
	}
	result := ErrNotISO9660
	if unrecovered != nil {
		result = fmt.Errorf("%w: %w", ErrPVDUnrecovered, unrecovered)
	}
	for _, g := range geoms {
		r := &Reader{ra: ra, geom: g, start: start}
		vd, kind := r.findSupplementary()
		if vd == nil {
			continue
		}
		if err := r.checkBlockSize(vd); err != nil {
			return nil, err
		}
		r.PrimaryLost = true
		r.issues = append(r.issues, fmt.Sprintf("the primary volume descriptor is lost; reading the disc from its %s descriptor", kind))
		r.volumeDates(vd)
		r.totalSectors = int64(binary.LittleEndian.Uint32(vd[80:84]))
		if kind == treeJoliet {
			r.joliet = identifiers(vd, true)
		} else {
			r.volume.setIdentifiers(identifiers(vd, false))
		}
		r.setTree(kind, vd)
		r.findFirst(vd)
		r.detectRockRidge()
		return r, nil
	}
	return nil, result
}

// findSupplementary returns the Joliet descriptor of a volume whose primary one
// is lost, or else its enhanced one, or nil. Descriptors that will not read are
// stepped over, and the first sector that reads as something else ends the
// search.
func (r *Reader) findSupplementary() (found []byte, kind treeKind) {
	for lba := r.start + 17; lba < r.start+17+maxVolumeDescriptors; lba++ {
		vd, err := r.ReadSector(lba)
		if errors.Is(err, ddrescue.ErrNotRecovered) {
			continue
		}
		if err != nil || len(vd) < UserDataSize || string(vd[1:6]) != "CD001" || vd[0] == 0xFF {
			break
		}
		if isJoliet(vd) {
			return vd, treeJoliet
		}
		if isEnhanced(vd) && found == nil {
			found, kind = vd, treeEnhanced
		}
	}
	return found, kind
}

// isEnhanced reports whether a volume descriptor is an ISO 9660:1999 enhanced
// one, which is a supplementary one of version 2.
func isEnhanced(vd []byte) bool {
	return vd[0] == 0x02 && string(vd[1:6]) == "CD001" && vd[6] == 2
}

// isJoliet reports whether a volume descriptor is a supplementary one with a
// Joliet escape sequence.
func isJoliet(vd []byte) bool {
	if vd[0] != 0x02 || string(vd[1:6]) != "CD001" {
		return false
	}
	esc := string(vd[88:120])
	return strings.Contains(esc, "%/@") || strings.Contains(esc, "%/C") || strings.Contains(esc, "%/E")
}

// setTree takes a directory tree from its volume descriptor.
func (r *Reader) setTree(kind treeKind, vd []byte) {
	root := vd[156:190]
	t := &r.trees[kind]
	t.lba = extentLBA(root)
	t.size = int64(binary.LittleEndian.Uint32(root[10:14]))
	t.time = r.rootRecordTime(root, kind.String())
	t.pathTables = parsePathTableLocation(vd)
}

func isPVD(sec []byte) bool {
	return len(sec) >= 6 && sec[0] == 0x01 && string(sec[1:6]) == "CD001"
}

// Volume descriptor field offsets shared by the PVD and a Joliet SVD.
const (
	vdLabel        = 40
	vdPublisher    = 318
	vdDataPreparer = 446
	vdApplication  = 574
	vdIdentEnd     = 702
	vdCreated      = 813
	vdModified     = 830
	vdExpires      = 847
	vdEffective    = 864
)

// identifiers reads the four text fields of a volume descriptor, decoding them
// as UCS-2 for Joliet.
func identifiers(vd []byte, joliet bool) VolumeInfo {
	text := func(b []byte) string {
		if joliet {
			// Some writers pad with spaces a byte out of step, which decode as
			// U+2000.
			return strings.TrimRight(decodeUCS2(b), " \x00\u2000")
		}
		return strings.TrimRight(string(b), " \x00")
	}
	return VolumeInfo{
		Label:        text(vd[vdLabel:72]),
		Publisher:    text(vd[vdPublisher:vdDataPreparer]),
		DataPreparer: text(vd[vdDataPreparer:vdApplication]),
		Application:  text(vd[vdApplication:vdIdentEnd]),
	}
}

// setIdentifiers replaces the text fields and leaves the dates.
func (v *VolumeInfo) setIdentifiers(from VolumeInfo) {
	v.Label, v.Publisher, v.DataPreparer, v.Application = from.Label, from.Publisher, from.DataPreparer, from.Application
}

// volumeDates reads the PVD's four dates, recording a damaged one as an issue.
func (r *Reader) volumeDates(pvd []byte) {
	for _, d := range []struct {
		name string
		off  int
		dst  *time.Time
	}{
		{"creation", vdCreated, &r.volume.Created},
		{"modification", vdModified, &r.volume.Modified},
		{"expiration", vdExpires, &r.volume.Expires},
		{"effective", vdEffective, &r.volume.Effective},
	} {
		t, err := parseVolumeTime(pvd[d.off : d.off+volumeTimeSize])
		if err != nil {
			r.issues = append(r.issues, fmt.Sprintf("volume %s date is damaged: %s", d.name, err))
			continue
		}
		*d.dst = t
	}
}

// ErrInterleaved reports a file recorded in interleaved mode.
var ErrInterleaved = errors.New("iso: interleaved files are not supported")

// ErrBlockSize reports a volume whose logical blocks are not 2048 bytes. Every
// address on it counts in those blocks, so none can be read as a sector.
var ErrBlockSize = errors.New("iso: only volumes with 2048-byte logical blocks are supported")

// checkBlockSize looks at the PVD's logical block size, which is recorded in
// both byte orders. Only a size the format allows and both copies agree on is
// believed; anything else is a damaged field on what is almost certainly an
// ordinary disc.
func (r *Reader) checkBlockSize(pvd []byte) error {
	le, be := binary.LittleEndian.Uint16(pvd[128:]), binary.BigEndian.Uint16(pvd[130:])
	switch {
	case le == UserDataSize:
		return nil
	case le == be && (le == 512 || le == 1024):
		return fmt.Errorf("%w; this one has %d-byte blocks", ErrBlockSize, le)
	}
	r.issues = append(r.issues, fmt.Sprintf(
		"the volume descriptor records a logical block size of %d (%d in its other copy); reading it as %d", le, be, UserDataSize))
	return nil
}

// extentLBA is where a directory record's data starts: past the extended
// attribute record, whose length in blocks is byte 1 and which sits at the
// front of the extent without counting in the data length.
func extentLBA(rec []byte) int64 {
	return int64(binary.LittleEndian.Uint32(rec[2:6])) + int64(rec[1])
}

// init parses the PVD and scans the supplementary VDs for other trees.
func (r *Reader) init(pvd []byte) error {
	r.volume = identifiers(pvd, false)
	if err := r.checkBlockSize(pvd); err != nil {
		return err
	}
	r.volumeDates(pvd)
	r.totalSectors = int64(binary.LittleEndian.Uint32(pvd[80:84]))
	r.setTree(treePrimary, pvd)

	// Scan VDs at LBA 17, 18, … until the Set Terminator (type 0xFF), bounded so
	// a missing terminator cannot run to the end of the image.
	var lost []int64
	var lostErr error
	for lba := r.start + 17; lba < r.start+17+maxVolumeDescriptors; lba++ {
		vd, err := r.ReadSector(lba)
		if err != nil {
			if lostErr == nil {
				lostErr = err
			}
			lost = append(lost, lba)
			if !errors.Is(err, ddrescue.ErrNotRecovered) {
				break // the image ends here, or the file is failing
			}
			continue
		}
		if len(vd) < 190 {
			r.issues = append(r.issues, fmt.Sprintf("volume descriptor at LBA %d is short (%d bytes)", lba, len(vd)))
			break
		}
		if vd[0] == 0xFF { // Set Terminator
			break
		}
		if len(lost) > 0 && string(vd[1:6]) != "CD001" {
			break // the terminator was among the lost ones
		}
		switch {
		case isJoliet(vd):
			r.joliet = identifiers(vd, true)
			r.setTree(treeJoliet, vd)
		case isEnhanced(vd) && extentLBA(vd[156:190]) == r.trees[treePrimary].lba:
			r.sharedEnhanced = true
		case isEnhanced(vd):
			r.setTree(treeEnhanced, vd)
		}
	}
	if len(lost) > 0 {
		var effect string
		if !r.HasJoliet() {
			effect = ", Joliet names may be unavailable"
		}
		r.issues = append(r.issues, fmt.Sprintf("%d volume descriptor sectors from LBA %d on are unreadable%s: %s",
			len(lost), lost[0], effect, lostErr))
	}
	r.findFirst(pvd)
	r.detectRockRidge()
	return nil
}

// maxRootSearch bounds the search for the root directory, which writers put
// close after the volume descriptors.
const maxRootSearch = 4096

// findFirst works out the disc address of the image's first sector. An image of
// a later session starts at its own sector 0 while its addresses still count
// from the start of the disc. The root directory and the path table both record
// the root's address, so either one found at another sector gives the
// difference.
func (r *Reader) findFirst(vd []byte) {
	root := extentLBA(vd[156:190])
	tables := parsePathTableLocation(vd).little
	table := tables[0]
	isRoot := func(sec []byte) bool {
		return len(sec) >= minRecord && sec[0] >= minRecord && sec[25]&flagDirectory != 0 &&
			sec[32] == 1 && sec[33] == 0 && extentLBA(sec) == root
	}
	// A path table begins with the root: a one-byte name, its address, and
	// itself as its parent.
	isTable := func(sec []byte) bool {
		return len(sec) >= 10 && sec[0] == 1 && binary.LittleEndian.Uint16(sec[6:]) == 1 && sec[8] == 0 &&
			int64(binary.LittleEndian.Uint32(sec[2:]))+int64(sec[1]) == root
	}
	if sec, err := r.ReadSector(root); err == nil && isRoot(sec) {
		return
	}
	if sec, err := r.ReadSector(table); err == nil && isTable(sec) {
		return
	}
	from := r.start + 17
	for s := from; s < min(from+maxRootSearch, max(root, table)); s++ {
		sec, err := r.ReadSector(s)
		switch {
		case errors.Is(err, io.EOF):
			return
		case err != nil:
		case s < root && isRoot(sec):
			r.first = root - s
			return
		case s < table && s != tables[1] && isTable(sec):
			r.first = table - s
			return
		}
	}
}

// rootRecordTime decodes the recording date of the root directory record a
// volume descriptor embeds, recording a damaged one as an issue.
func (r *Reader) rootRecordTime(rec []byte, which string) time.Time {
	t, err := parseRecordTime(rec[18:25])
	if err != nil {
		r.issues = append(r.issues, fmt.Sprintf("the %s root directory's recording date is damaged: %s", which, err))
	}
	return t
}

// Root returns the entry for the root directory of the tree Walk reads.
func (r *Reader) Root() DirEntry {
	t := &r.trees[r.walked()]
	e := DirEntry{Path: "/", IsDir: true, StartLBA: t.lba, Size: t.size, ModTime: t.time}
	e.Mode = entryMode(e)
	return e
}

// treeRR is what one directory tree's root says about Rock Ridge.
type treeRR struct {
	present bool // the root's dot entry carries the SP entry
	skip    int  // the System Use skip count SP gives
	// names is set when the root's records carry NM, or when the root holds
	// no records to tell either way. Some writers record Rock Ridge
	// attributes without names: hdiutil writes SP, PX and TF but never NM.
	names bool
}

// detectRockRidge reads each tree's root directory for the SP entry that marks
// Rock Ridge, and for whether it supplies names. It runs at open so that names
// are settled before any walk and the walk never changes state another
// goroutine reads.
func (r *Reader) detectRockRidge() {
	var primaryErr error
	if !r.PrimaryLost {
		p := &r.trees[treePrimary]
		p.rr, primaryErr = r.probeTree(p.lba)
		if primaryErr != nil {
			// Without this the names would silently fall back to 8.3 with no
			// explanation.
			r.issues = append(r.issues, fmt.Sprintf(
				"the root directory sector could not be read, so Rock Ridge names are unavailable: %s", primaryErr))
		}
	}
	for _, kind := range []treeKind{treeJoliet, treeEnhanced} {
		t := &r.trees[kind]
		if t.lba == 0 {
			continue
		}
		var err error
		if t.rr, err = r.probeTree(t.lba); err != nil && !r.PrimaryLost && primaryErr == nil {
			t.lost = true
			r.issues = append(r.issues, fmt.Sprintf(
				"the %s root directory could not be read, so the names are from another tree: %s", kind, err))
		}
	}
}

// probeTree reads one tree's root sector for Rock Ridge.
func (r *Reader) probeTree(lba int64) (treeRR, error) {
	sec, err := r.ReadSector(lba)
	if err != nil {
		return treeRR{}, err
	}
	var t treeRR
	if len(sec) < 1 {
		return t, nil
	}
	dotLen := int(sec[0])
	if dotLen < 34 || dotLen > len(sec) {
		return t, nil
	}
	t.present, t.skip = findSP(sec[:dotLen])
	if t.present {
		t.names = r.recordsCarryNM(sec[dotLen:], t.skip)
	}
	return t, nil
}

// recordsCarryNM reports whether any record in a root directory sector, other
// than dot and dotdot, has an NM entry. A sector with no other records gives
// no evidence either way and counts as carrying names, so Rock Ridge is used
// as its SP entry says.
func (r *Reader) recordsCarryNM(sec []byte, skip int) bool {
	// A walker of its own, so a continuation it follows reports nowhere.
	w := &walker{r: r, rr: true, rrSkip: skip}
	var records bool
	for off := 0; off < len(sec); {
		recLen := int(sec[off])
		if recLen == 0 || off+recLen > len(sec) {
			break
		}
		rec := sec[off : off+recLen]
		off += recLen
		if len(rec) < 34 {
			continue
		}
		nameLen := int(rec[32])
		if nameLen == 0 || 33+nameLen > len(rec) || (nameLen == 1 && rec[33] <= 0x01) {
			continue
		}
		records = true
		if w.parseRockRidge(rec, nameLen).name != "" {
			return true
		}
	}
	return !records
}

// VolumeLabel returns the Joliet volume label if present, else the ISO 9660 one.
func (r *Reader) VolumeLabel() string {
	return r.Volume().Label
}

// Volume returns the volume descriptors' identifiers and dates.
func (r *Reader) Volume() VolumeInfo {
	v := r.volume
	prefer := func(dst *string, joliet string) {
		if joliet != "" {
			*dst = joliet
		}
	}
	prefer(&v.Label, r.joliet.Label)
	prefer(&v.Publisher, r.joliet.Publisher)
	prefer(&v.DataPreparer, r.joliet.DataPreparer)
	prefer(&v.Application, r.joliet.Application)
	return v
}

// TotalSectors returns the volume space size declared in the PVD.
func (r *Reader) TotalSectors() int64 { return r.totalSectors }

// FirstSector returns the disc address of the image's first sector. It is 0
// unless the image was made from a later session alone.
func (r *Reader) FirstSector() int64 { return r.first }

// End returns the image sector the volume ends at. Some writers count the size
// of a later session's volume from the start of the disc and others from the
// start of the session.
func (r *Reader) End() int64 {
	if r.totalSectors > r.start+r.first {
		return r.totalSectors - r.first
	}
	return r.start + r.totalSectors
}

// volumeEnd is an address no part of the volume can lie past, whichever way its
// size is counted, or 0 when the size is not known.
func (r *Reader) volumeEnd() int64 {
	if r.totalSectors == 0 {
		return 0
	}
	return r.start + r.first + r.totalSectors
}

// ErrEarlierSession reports data in a session before the one the image holds.
var ErrEarlierSession = errors.New("iso: the sector is in an earlier session, which is not in the image")

// sectorOffset returns where a sector begins in the image.
func (r *Reader) sectorOffset(lba int64) (int64, error) {
	if lba < r.first {
		return 0, ErrEarlierSession
	}
	return (lba - r.first) * int64(r.geom.SectorSize), nil
}

// SectorSize returns the detected physical sector size.
func (r *Reader) SectorSize() int { return r.geom.SectorSize }

// Geometry returns the detected shape of the image's sectors.
func (r *Reader) Geometry() Geometry { return r.geom }

// HasJoliet reports whether the image has a Joliet SVD.
func (r *Reader) HasJoliet() bool { return r.trees[treeJoliet].lba != 0 }

// HasEnhanced reports whether the image has a directory tree of its own for an
// ISO 9660:1999 enhanced volume descriptor.
func (r *Reader) HasEnhanced() bool { return r.trees[treeEnhanced].lba != 0 }

// HasRockRidge reports whether Walk applies Rock Ridge entries: whether the
// root of the tree it reads carries the SP entry.
func (r *Reader) HasRockRidge() bool { return r.walkedRR().present }

// UsesJoliet reports whether Walk reads the Joliet tree.
func (r *Reader) UsesJoliet() bool { return r.walked() == treeJoliet }

// walked is the tree Walk reads. Unless one was asked for, that is the primary
// one when its Rock Ridge supplies names, since Rock Ridge enriches that tree
// while the others are separate; then Joliet, then the enhanced one, whose names
// are both better than 8.3 ones.
func (r *Reader) walked() treeKind {
	switch r.names {
	case NamesJoliet:
		return treeJoliet
	case NamesEnhanced:
		return treeEnhanced
	case NamesRockRidge, NamesISO:
		return treePrimary
	case NamesAuto:
	}
	if rr := r.trees[treePrimary].rr; rr.present && rr.names {
		return treePrimary
	}
	for _, kind := range []treeKind{treeJoliet, treeEnhanced} {
		if t := &r.trees[kind]; t.lba != 0 && !t.lost {
			return kind
		}
	}
	return treePrimary
}

// NameSource chooses which of a disc's trees and names a Reader returns.
type NameSource string

// The values of NameSource.
const (
	NamesAuto      NameSource = ""
	NamesJoliet    NameSource = "joliet"
	NamesRockRidge NameSource = "rockridge"
	NamesEnhanced  NameSource = "enhanced" // ISO 9660:1999
	NamesISO       NameSource = "iso"      // the 8.3 names, with no Rock Ridge applied
)

// UseNames overrides the choice of names. It fails when the disc does not have
// them. Call it before reading anything.
func (r *Reader) UseNames(n NameSource) error {
	switch n {
	case NamesAuto:
	case NamesJoliet:
		if !r.HasJoliet() {
			return errors.New("iso: the disc has no Joliet names")
		}
	case NamesEnhanced:
		if !r.HasEnhanced() {
			return errors.New("iso: the disc has no enhanced names of their own")
		}
	case NamesRockRidge, NamesISO:
		if r.PrimaryLost {
			return errors.New("iso: the primary volume descriptor is lost, and with it the names it leads to")
		}
		if n == NamesRockRidge && !r.trees[treePrimary].rr.present {
			return errors.New("iso: the disc has no Rock Ridge names")
		}
	default:
		return fmt.Errorf("iso: unknown names %q; want joliet, rockridge, enhanced or iso", n)
	}
	r.names = n
	return nil
}

// Names reports where the names Walk returns come from: "Rock Ridge",
// "Joliet", "ISO 9660:1999" or "ISO 9660".
func (r *Reader) Names() string {
	switch t := r.walkedRR(); {
	case t.present && t.names:
		return "Rock Ridge"
	case r.walked() == treeJoliet:
		return "Joliet"
	case r.walked() == treeEnhanced:
		return "ISO 9660:1999"
	}
	return "ISO 9660"
}

// walkedRR is the Rock Ridge state of the tree Walk reads.
func (r *Reader) walkedRR() treeRR {
	if r.names == NamesISO {
		return treeRR{}
	}
	return r.trees[r.walked()].rr
}

// ReadSector reads the 2048-byte user-data payload from lba.
//
// On a raw image a hole in the sync pattern or the header before the payload
// fails the read, since the sector's identity cannot then be checked. A hole in
// the EDC/ECC after it costs the payload nothing.
func (r *Reader) ReadSector(lba int64) ([]byte, error) {
	buf := make([]byte, r.geom.SectorSize)
	n, err := r.readSectorInto(lba, buf, false)
	if err != nil {
		return nil, err
	}
	return buf[r.geom.DataOffset : r.geom.DataOffset+n], nil
}

// readSectorInto fills buf with one physical sector and reports how many
// **payload** bytes were read before any failure, so a caller can use a partly
// recovered sector.
//
// It counts payload rather than raw bytes because on a raw image the EDC/ECC
// after the payload is not part of the file. Counting it would splice
// error-correction data into the file and make every length derived from the
// count too long. form2 is the form the sector should have.
func (r *Reader) readSectorInto(lba int64, buf []byte, form2 bool) (int, error) {
	payload := int(Extent{Form2: form2}.SectorData())
	off := r.geom.DataOffset
	at, err := r.sectorOffset(lba)
	if err != nil {
		return 0, fmt.Errorf("iso: read sector %d: %w", lba, err)
	}
	n, err := r.ra.ReadAt(buf, at)
	if r.geom.XA && n >= off {
		if err := checkForm(buf[off-subheaderSize:off], form2); err != nil {
			return 0, fmt.Errorf("iso: read sector %d: %w", lba, err)
		}
	}
	if n = min(max(n-off, 0), payload); err != nil && n < payload {
		return n, fmt.Errorf("iso: read sector %d: %w", lba, err)
	}
	return payload, nil
}

// ExtentBytes returns the image byte range holding one extent. On a raw image
// a sector takes up more bytes than it holds of the file, so a caller
// cross-referencing a rescue map must use this rather than multiply by 2048. A
// multi-extent file needs one call per extent. The offset is negative for an
// extent in a session before the one the image holds.
func (r *Reader) ExtentBytes(x Extent) (off, length int64) {
	ss := int64(r.geom.SectorSize)
	return (x.LBA - r.first) * ss, max(x.Sectors(), 1) * ss
}

// OpenFile returns a streaming reader over a file's extents, in order. An
// entry with no Extents, such as one a caller built by hand, is read as the
// single extent StartLBA and Size describe.
func (r *Reader) OpenFile(e DirEntry) *FileReader {
	exts := e.Extents
	if exts == nil {
		exts = []Extent{{LBA: e.StartLBA, Size: e.Size}}
	}
	var total int64
	for _, x := range exts {
		total += x.Size
	}
	fr := &FileReader{r: r, extents: exts, remain: total, total: total,
		incomplete: e.Incomplete, sec: make([]byte, r.geom.SectorSize)}
	if e.Interleaved {
		fr.err = ErrInterleaved
	}
	fr.nextExtent()
	return fr
}

// SectorReadError reports a sector that could not be read in full. Offset is
// where the sector's data starts in the file, and N is the number of its bytes
// recovered before the failure; they are delivered rather than discarded.
type SectorReadError struct {
	LBA    int64
	Offset int64
	N      int
	Err    error
}

func (e *SectorReadError) Error() string {
	return fmt.Sprintf("iso: sector %d (file offset %d): %d bytes recovered before %s", e.LBA, e.Offset, e.N, e.Err)
}

func (e *SectorReadError) Unwrap() error { return e.Err }

// FileReader streams one file's extents.
type FileReader struct {
	r          *Reader
	extents    []Extent // the extents not yet started
	lba        int64    // the sector to read next
	form2      bool     // the form of the current extent's sectors
	extRemain  int64    // bytes of the current extent still to deliver
	off        int64    // bytes delivered, which is the file offset a gap is recorded at
	remain     int64    // bytes of the file still to deliver
	total      int64    // the file's declared length
	incomplete bool     // the file's chain of extents is cut short
	sec        []byte   // one physical sector
	left       []byte   // payload not yet delivered
	// fill, when armed, turns a sector that will not read into zeros and
	// continues. Without it the reader latches, since a caller with nowhere to
	// record a hole must not be given one.
	fill *ddrescue.GapLog
	// err is latched once a sector fails. Without it a caller that keeps
	// reading would reissue the same failing read forever, since the reader
	// does not advance past a sector it could not deliver.
	err error
}

// Fill gives the reader the log to record its holes in. Call it before the
// first Read. Only ddrescue.Fill arms a log, and it writes the map in the same
// call, so a reader cannot deliver zeros that nothing records.
func (fr *FileReader) Fill(l *ddrescue.GapLog) {
	if !l.Filling() {
		return
	}
	l.Limit(fr.total)
	fr.fill = l
}

func (fr *FileReader) Read(p []byte) (int, error) {
	for {
		if len(fr.left) > 0 {
			n := copy(p, fr.left)
			fr.left = fr.left[n:]
			fr.off += int64(n)
			return n, nil
		}
		if fr.err != nil {
			return 0, fr.err
		}
		if fr.remain <= 0 {
			if fr.incomplete {
				fr.err = ErrIncompleteFile
				return 0, fr.err
			}
			return 0, io.EOF
		}
		if fr.extRemain <= 0 {
			fr.nextExtent()
		}

		payload := int(Extent{Form2: fr.form2}.SectorData())
		n, err := fr.r.readSectorInto(fr.lba, fr.sec, fr.form2)
		if err != nil {
			// Past the end of both the image and the volume there is no medium
			// left to have lost anything: the recorded size is wrong, and
			// filling to it could write gigabytes of zeros.
			absurd := errors.Is(err, io.EOF) && fr.lba >= fr.r.volumeEnd()
			if absurd {
				err = fmt.Errorf("the file runs past the end of the volume: %w", err)
			}
			// A sector of the other form reads well enough; it is the file's
			// layout that is not known, so there is no hole to measure.
			if absurd || errors.Is(err, ErrSectorForm) || !fr.fill.Filling() {
				fr.err = &SectorReadError{LBA: fr.lba, Offset: fr.off, N: n, Err: err}
				if n == 0 {
					return 0, fr.err
				}
				// Return the readable start of the sector. The latch, not the
				// position, is what stops a retrying caller from looping.
				fr.left = fr.deliverable(n)
				continue
			}
			// The payload past what was read is a hole in the file. The hole is
			// clipped to what the extent has left, so a short last sector loses
			// only the bytes it would have contributed, and a sector whose
			// payload survived (the damage was in its EDC/ECC) loses nothing.
			off := fr.r.geom.DataOffset
			clear(fr.sec[off+n : off+payload])
			if lost := min(fr.extRemain, int64(payload)) - int64(n); lost > 0 {
				fr.fill.Add(fr.off+int64(n), lost, err)
			}
		}
		fr.lba++
		fr.left = fr.deliverable(payload)
	}
}

// deliverable returns the next run of payload bytes, clipped to what the
// extent has left, since the tail of its last sector is not part of the file.
func (fr *FileReader) deliverable(n int) []byte {
	limit := int(min(int64(n), fr.extRemain))
	fr.extRemain -= int64(limit)
	fr.remain -= int64(limit)
	return fr.sec[fr.r.geom.DataOffset : fr.r.geom.DataOffset+limit]
}

// nextExtent moves to the next extent that holds any bytes. The tail of an
// extent's last sector is not part of the file, so each extent starts on a
// sector of its own.
func (fr *FileReader) nextExtent() {
	for len(fr.extents) > 0 {
		x := fr.extents[0]
		fr.extents = fr.extents[1:]
		if x.Size > 0 {
			fr.lba, fr.extRemain, fr.form2 = x.LBA, x.Size, x.Form2
			return
		}
	}
}

// decodeUCS2 decodes UCS-2 BE to UTF-8, trimming trailing spaces.
func decodeUCS2(b []byte) string {
	if len(b)%2 != 0 {
		b = b[:len(b)-1]
	}
	u16 := make([]uint16, len(b)/2)
	for i := range u16 {
		u16[i] = binary.BigEndian.Uint16(b[i*2:])
	}
	s := string(utf16.Decode(u16))
	return strings.TrimRight(s, " ")
}
