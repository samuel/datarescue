package cuebin

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"samuelks.com/datarescue/apm"
	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/hfs"
	"samuelks.com/datarescue/iso"
)

// FSType identifies a detected filesystem on the disc.
type FSType int

const (
	FSUnknown FSType = iota
	FSISO9660
	FSApplePartitionMap
	FSHFS
)

func (t FSType) String() string {
	switch t {
	case FSISO9660:
		return "ISO 9660"
	case FSApplePartitionMap:
		return "Apple Partition Map"
	case FSHFS:
		return "HFS"
	default:
		return "Unknown"
	}
}

// FileEntry describes one file's location on the disc.
type FileEntry struct {
	Path string
	// StartLBA and EndLBA are the first sector of the file and the one after
	// its last. A fragmented file does not own everything between them; Sectors
	// lists the runs it does.
	StartLBA   int64
	EndLBA     int64
	Sectors    []SectorRange
	BadSectors []int64
	// MissingSectors counts the file's sectors past the end of the BIN.
	MissingSectors int64
}

// SectorRange is the half-open range of sectors [Start, End).
type SectorRange struct{ Start, End int64 }

// setSectors records the sectors a file occupies. Ranges that touch are
// merged, since two extents, or a file's two forks, can share a sector.
func (fe *FileEntry) setSectors(ranges []SectorRange) {
	slices.SortFunc(ranges, func(a, b SectorRange) int { return cmp.Compare(a.Start, b.Start) })
	fe.Sectors = nil
	for _, r := range ranges {
		if r.End <= r.Start {
			continue
		}
		if n := len(fe.Sectors); n > 0 && r.Start <= fe.Sectors[n-1].End {
			fe.Sectors[n-1].End = max(fe.Sectors[n-1].End, r.End)
			continue
		}
		fe.Sectors = append(fe.Sectors, r)
	}
	if n := len(fe.Sectors); n > 0 {
		fe.StartLBA, fe.EndLBA = fe.Sectors[0].Start, fe.Sectors[n-1].End
	}
}

// FullyLost reports whether every sector of the file is bad or missing.
func (fe *FileEntry) FullyLost() bool {
	var total int64
	for _, r := range fe.Sectors {
		total += r.End - r.Start
	}
	return fe.Affected() && int64(len(fe.BadSectors))+fe.MissingSectors >= total
}

// FSResult holds the outcome of filesystem detection and traversal.
type FSResult struct {
	Type            FSType
	VolumeLabel     string
	DeclaredSectors int64
	Files           []FileEntry
	AffectedFiles   int
	// Issues records damage found while reading the filesystem. Without it a
	// disc whose catalog will not parse reports zero affected files, which reads
	// as a clean result.
	Issues []string
	// Notes is what is worth saying about the filesystem and is not damage.
	Notes []string
	// MissingSectors is how much of the filesystem lies past the end of the BIN.
	MissingSectors int64
}

func (r *FSResult) addNote(format string, args ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, args...))
}

// checkEnd reports a filesystem that ends past the BIN, which a truncated BIN
// does. end is where the filesystem ends, in sectors.
func (r *FSResult) checkEnd(end int64, vr *VerifyResult) {
	if vr == nil || end <= vr.TotalSectors {
		return
	}
	r.MissingSectors = end - vr.TotalSectors
	r.addIssue("the filesystem ends at sector %d and the BIN holds %d, so the last %d are missing",
		end, vr.TotalSectors, r.MissingSectors)
}

// mark records which of the file's sectors are bad.
func (fe *FileEntry) mark(vr *VerifyResult) {
	for _, r := range fe.Sectors {
		for s := r.Start; s < min(r.End, vr.TotalSectors); s++ {
			if vr.Sectors[s].MapBad || vr.Sectors[s].BadEDC || vr.Sectors[s].Unreadable {
				fe.BadSectors = append(fe.BadSectors, s)
			}
		}
		fe.MissingSectors += max(r.End-max(r.Start, vr.TotalSectors), 0)
	}
}

// Affected reports whether any of the file was lost.
func (fe *FileEntry) Affected() bool { return len(fe.BadSectors) > 0 || fe.MissingSectors > 0 }

func (r *FSResult) addIssue(format string, args ...any) {
	r.Issues = append(r.Issues, fmt.Sprintf(format, args...))
}

// CheckFilesystem detects and traverses the filesystem on the disc, marking
// each file's bad sectors from vr when it is non-nil. It reads src.Checked, so
// a range the rescue never recovered is never decoded as structure.
//
// Damage is collected rather than fatal. There is no error return because no
// failure here should cost the operator the rest of the report: a filesystem
// that cannot be reached is reported as an issue on an FSUnknown result.
func CheckFilesystem(src *Source, tracks []CueTrack, vr *VerifyResult) *FSResult {
	sectorSize, err := BinSectorSize(tracks)
	if err != nil {
		// An unusable sector stride is reported like any other finding rather
		// than failing the whole report.
		res := &FSResult{Type: FSUnknown}
		res.addIssue("%s", err)
		return res
	}
	ra := src.Checked()

	// Try ISO 9660 (including Joliet and Rock Ridge extensions).
	r, isoErr := iso.OpenReaderWithSectorSize(ra, sectorSize)
	if isoErr == nil {
		return buildISOFSResult(r, vr)
	}
	// Opening the reader has already accepted the sector size.
	geoms, _ := iso.Geometries(sectorSize)

	res := &FSResult{Type: FSUnknown}
	// "The volume descriptor was never recovered" and "this disc carries no ISO
	// 9660" are different answers, and only the map can tell them apart.
	if errors.Is(isoErr, iso.ErrPVDUnrecovered) {
		res.addIssue("%s", isoErr)
	}

	// Try Apple Partition Map / HFS.
	//
	// A driver descriptor record in sector 0 says this is an Apple-formatted
	// disc. The map is then parsed structurally: one disc in this archive
	// carries the string "Apple_HFS" six times, only one of which is an entry.
	var sec0Err error
	for _, g := range geoms {
		sr := &sectorReader{ra: ra, geom: g}
		var sig [2]byte
		_, err := sr.ReadAt(sig[:], 0)
		if err == nil && sig != apm.DriverSignature {
			continue
		}
		out := parseAPM(sr, vr)
		if err == nil || out.Type == FSHFS {
			out.Issues = append(res.Issues, out.Issues...)
			return out
		}
		// The map does not need sector 0, so it was looked for anyway.
		sec0Err = err
	}
	if sec0Err != nil {
		// Returning FSUnknown silently would claim the disc has no filesystem.
		res.addIssue("sector 0 would not read, and no partition map was found: %s", sec0Err)
	}
	return res
}

// buildISOFSResult builds an FSResult from an open iso.Reader.
func buildISOFSResult(r *iso.Reader, vr *VerifyResult) *FSResult {
	res := &FSResult{
		Type:            FSISO9660,
		VolumeLabel:     r.VolumeLabel(),
		DeclaredSectors: r.TotalSectors(),
	}
	_ = r.Walk(func(e iso.DirEntry) error {
		if e.IsDir || e.Symlink != "" {
			return nil
		}
		entry := FileEntry{Path: e.Path}
		ranges := make([]SectorRange, 0, len(e.Extents))
		for _, x := range e.Extents {
			ranges = append(ranges, SectorRange{x.LBA, x.LBA + x.Sectors()})
		}
		entry.setSectors(ranges)
		if vr != nil {
			entry.mark(vr)
		}
		res.Files = append(res.Files, entry)
		return nil
	})
	// The reader's issues are only complete once Walk has run, so they are
	// collected after it rather than at open time. Walk fails only when the
	// callback asks it to stop, and this one never does.
	res.Issues = append(res.Issues, r.Issues()...)
	res.checkEnd(r.TotalSectors(), vr)
	for i := range res.Files {
		if res.Files[i].Affected() {
			res.AffectedFiles++
		}
	}
	return res
}

// sectorReader presents the user data of raw or cooked CD sectors as a flat
// byte stream, so a parser that reads by byte offset can read a filesystem
// inside a BIN.
//
// It carries no base offset: apm.ReadMap and hfs.Open both take one, so they
// handle a partition that begins part way into a 2048-byte sector.
type sectorReader struct {
	ra   io.ReaderAt
	geom iso.Geometry
}

func (sr *sectorReader) ReadAt(p []byte, off int64) (int, error) {
	var totalRead int
	for totalRead < len(p) {
		currentOff := off + int64(totalRead)
		sector := currentOff / iso.UserDataSize
		inSector := currentOff % iso.UserDataSize
		binOffset := sector*int64(sr.geom.SectorSize) + int64(sr.geom.DataOffset) + inSector

		toRead := min(int64(len(p)-totalRead), iso.UserDataSize-inSector)

		n, err := sr.ra.ReadAt(p[totalRead:totalRead+int(toRead)], binOffset)
		totalRead += n
		if err != nil {
			return totalRead, err
		}
	}
	return totalRead, nil
}

// parseAPM walks an Apple partition map and looks inside the HFS volumes it
// lists.
func parseAPM(sr *sectorReader, vr *VerifyResult) *FSResult {
	res := &FSResult{Type: FSApplePartitionMap}

	m, err := apm.ReadMap(sr, 0)
	if err != nil {
		res.addIssue("the Apple partition map would not read: %s", err)
		return res
	}
	for _, is := range m.Issues {
		if is.Damage {
			res.addIssue("Apple partition map: %s", is)
		} else {
			res.addNote("Apple partition map: %s", is)
		}
	}
	// Report every entry, not only the one examined: on a hybrid disc, a
	// partition this tool did not open is worth knowing about.
	for i := range m.Entries {
		e := &m.Entries[i]
		if apm.IsHFS(e.TypeName()) || e.Unused() {
			continue
		}
		res.addNote("Apple partition %d is %s and was not examined", e.Index, apm.TypeDescription(e.TypeName()))
	}

	// Try every HFS partition in map order and take the first that opens: a
	// disc may have more than the two entries the simplest ones carry.
	for i := range m.Entries {
		e := &m.Entries[i]
		if !apm.IsHFS(e.TypeName()) {
			continue
		}
		vol, err := hfs.Open(sr, e.Offset(), e.Size())
		if err != nil {
			// The map says HFS but the volume would not open. Report it rather
			// than quietly downgrading to a bare partition-map result.
			res.addIssue("HFS volume at byte %d would not open: %s", e.Offset(), err)
			continue
		}
		mdb := &vol.MDB
		end := e.Offset() + int64(mdb.AllocationStartBlock)*512 + int64(mdb.AllocationBlocks)*int64(mdb.AllocationBlockSize)
		res.checkEnd((end+iso.UserDataSize-1)/iso.UserDataSize, vr)
		fillHFS(res, vol, vr)
		return res
	}
	return res
}

// fillHFS describes an open HFS volume and maps each file's forks to the disc
// sectors holding them.
func fillHFS(res *FSResult, vol *hfs.Volume, vr *VerifyResult) {
	res.Type = FSHFS
	res.VolumeLabel = vol.MDB.Label()
	res.DeclaredSectors = int64(vol.MDB.AllocationBlocks) * int64(vol.MDB.AllocationBlockSize) / iso.UserDataSize

	diagnostics := func(prefix string) {
		for _, d := range vol.Diagnostics() {
			if d.Damage() {
				res.addIssue("%s: %s", prefix, d)
			} else {
				res.addNote("%s: %s", prefix, d)
			}
		}
	}

	entries, catIssues, err := vol.List()
	diagnostics("HFS volume")
	for _, ci := range catIssues {
		res.addIssue("HFS catalog: %s", ci)
	}
	if err != nil {
		res.addIssue("HFS catalog could not be listed: %s", err)
		return
	}

	for _, e := range entries {
		if e.IsDir {
			continue
		}
		entry := FileEntry{Path: strings.Join(e.Path, "/")}
		// Check both forks: a file whose resource fork sits on a bad sector is
		// affected, and checking only the data fork would report it clean.
		var sectors []SectorRange
		for _, ref := range []hfs.ForkRef{e.DataFork(), e.ResourceFork()} {
			if ref.Size == 0 {
				continue
			}
			ranges, err := vol.ForkRanges(ref)
			if err != nil {
				res.addIssue("HFS %s: %s", entry.Path, err)
				continue
			}
			for _, rg := range ranges {
				if rg.Outside {
					continue // reported through the volume's diagnostics
				}
				// The volume's own base is already in ImageOffset, so an extent
				// inside a partition that does not begin on a sector boundary
				// lands in the sector that really holds it.
				sectors = append(sectors, SectorRange{
					Start: rg.ImageOffset / iso.UserDataSize,
					End:   (rg.ImageOffset + rg.Length + iso.UserDataSize - 1) / iso.UserDataSize,
				})
			}
		}
		diagnostics("HFS " + entry.Path)

		entry.setSectors(sectors)
		if vr != nil {
			entry.mark(vr)
		}
		if entry.Affected() {
			res.AffectedFiles++
		}
		res.Files = append(res.Files, entry)
	}
}

// DeepVerifyFiles rebuilds each FileEntry's BadSectors by actually re-reading
// every file sector through src.Checked, rather than cross-referencing the
// verify result.
func DeepVerifyFiles(src *Source, tracks []CueTrack, fsr *FSResult) {
	sectorSize, err := BinSectorSize(tracks)
	if err != nil {
		fsr.addIssue("%s", err)
		return
	}
	bounds, err := trackBounds(tracks, src.Size)
	if err != nil {
		fsr.addIssue("%s", err)
		return
	}
	ra := src.Checked()
	buf := make([]byte, sectorSize)

	// A sector the map does not mark recovered is expected damage and is only
	// counted. Any other read failure means the BIN itself is failing (a
	// truncated file, a disk error), which is reported once rather than once
	// per sector.
	var ioErrs int64
	var firstIOErr error

	fsr.AffectedFiles = 0
	for i := range fsr.Files {
		fe := &fsr.Files[i]
		fe.BadSectors = fe.BadSectors[:0]
		// What lies past the end of the BIN is in MissingSectors already.
		for _, r := range fe.Sectors {
			for lba := r.Start; lba < min(r.End, src.Size/int64(sectorSize)); lba++ {
				if _, err := ra.ReadAt(buf, lba*int64(sectorSize)); err != nil {
					fe.BadSectors = append(fe.BadSectors, lba)
					if !errors.Is(err, ddrescue.ErrNotRecovered) {
						ioErrs++
						if firstIOErr == nil {
							firstIOErr = err
						}
					}
					continue
				}
				if _, edc := checkSector(buf, modeAt(tracks, bounds, lba)); edc == edcBad {
					fe.BadSectors = append(fe.BadSectors, lba)
				}
			}
		}
		if fe.Affected() {
			fsr.AffectedFiles++
		}
	}
	if ioErrs > 0 {
		fsr.addIssue("%d file sector(s) failed to read for reasons the rescue map does not account for, first: %s",
			ioErrs, firstIOErr)
	}
}

// modeAt returns the mode of the track holding a sector, or "" when none does.
func modeAt(tracks []CueTrack, bounds [][2]int64, lba int64) string {
	for i, b := range bounds {
		if lba >= b[0] && lba < b[1] {
			return tracks[i].Mode
		}
	}
	return ""
}
