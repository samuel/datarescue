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
	"samuelks.com/datarescue/udf"
)

// FSType identifies a detected filesystem on the disc.
type FSType int

const (
	FSUnknown FSType = iota
	FSISO9660
	FSApplePartitionMap
	FSHFS
	FSHFSPlus
	FSUDF
)

func (t FSType) String() string {
	switch t {
	case FSISO9660:
		return "ISO 9660"
	case FSApplePartitionMap:
		return "Apple Partition Map"
	case FSHFS:
		return "HFS"
	case FSHFSPlus:
		return "HFS+"
	case FSUDF:
		return "UDF"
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
	// MissingSectors counts the file's sectors past the end of the BIN, or in a
	// session before those it holds.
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
		for s := max(r.Start, 0); s < min(r.End, vr.TotalSectors); s++ {
			if vr.Sectors[s].MapBad || vr.Sectors[s].BadEDC || vr.Sectors[s].Unreadable {
				fe.BadSectors = append(fe.BadSectors, s)
			}
		}
		fe.MissingSectors += max(r.End-max(r.Start, vr.TotalSectors), 0) + max(min(r.End, 0)-r.Start, 0)
	}
}

// Affected reports whether any of the file was lost.
func (fe *FileEntry) Affected() bool { return len(fe.BadSectors) > 0 || fe.MissingSectors > 0 }

func (r *FSResult) addIssue(format string, args ...any) {
	r.Issues = append(r.Issues, fmt.Sprintf(format, args...))
}

// CheckFilesystems detects and traverses every filesystem on the disc, marking
// each file's bad sectors from vr when it is non-nil. A hybrid disc has one for
// each kind of computer. It reads src.Checked, so a range the rescue never
// recovered is never decoded as structure.
//
// Damage is collected rather than fatal. There is no error return because no
// failure here should cost the operator the rest of the report. There is always
// a result: a disc on which nothing can be reached yields an FSUnknown one that
// says why.
//
// A filesystem can begin at any data track, as the one in the second session of
// an enhanced music CD does. UDF is looked for only at the start of the BIN.
func CheckFilesystems(src *Source, tracks []CueTrack, vr *VerifyResult) []*FSResult {
	// What goes wrong before a filesystem is found is reported with the first.
	var pending FSResult
	sectorSize, err := BinSectorSize(tracks)
	if err != nil {
		pending.addIssue("%s", err)
		return []*FSResult{&pending}
	}
	ra := src.Checked()
	var found []*FSResult

	switch v, err := udf.Open(ra, src.Size); {
	case err == nil:
		found = append(found, buildUDFResult(v, sectorSize, vr))
	case !errors.Is(err, udf.ErrNotUDF):
		pending.addIssue("%s", err)
	}

	var sectorErrs []string
	for _, start := range dataStarts(tracks) {
		if total := src.Size / int64(sectorSize); start > 0 && start >= total {
			pending.addIssue("the data track at sector %d is past the end of the BIN, which holds %d", start, total)
			continue
		}
		switch r, err := iso.OpenSession(ra, sectorSize, start); {
		case err == nil:
			found = append(found, buildISOFSResult(r, vr))
		case errors.Is(err, iso.ErrPVDUnrecovered):
			// "The volume descriptor was never recovered" and "this disc carries no
			// ISO 9660" are different answers, and only the map tells them apart.
			pending.addIssue("%s", err)
		}

		apple, err := appleVolumes(ra, src.Size, sectorSize, start, vr)
		for _, res := range apple {
			// A map with no volume that opened matters only for what is wrong with
			// it, unless it is all there is.
			if len(found) == 0 || res.Type != FSApplePartitionMap || len(res.Issues) > 0 {
				found = append(found, res)
			}
		}
		if err != nil {
			sectorErrs = append(sectorErrs, fmt.Sprintf("sector %d would not read, and no partition map was found: %s", start, err))
		}
	}
	if len(found) == 0 {
		// Returning FSUnknown silently would claim the disc has no filesystem.
		pending.Issues = append(pending.Issues, sectorErrs...)
		return []*FSResult{&pending}
	}
	found[0].Issues = append(pending.Issues, found[0].Issues...)
	return found
}

// dataStarts returns the sectors a filesystem can begin at: the start of each
// data track.
func dataStarts(tracks []CueTrack) []int64 {
	var out []int64
	for i := range tracks {
		if tracks[i].Mode == "AUDIO" {
			continue
		}
		var start int64 // the first track's filesystem begins with the file
		if i > 0 {
			var err error
			if start, err = tracks[i].StartLBA(); err != nil {
				continue // reported when the track's bounds are worked out
			}
		}
		out = append(out, start)
	}
	return out
}

// appleVolumes looks for an Apple partition map and for an HFS volume with no
// map, at the data track beginning at sector start. The error is why the track's
// first sector did not read when neither was found.
//
// The map is parsed structurally: one disc in this archive carries the string
// "Apple_HFS" six times, only one of which is an entry.
func appleVolumes(ra io.ReaderAt, size int64, sectorSize int, start int64, vr *VerifyResult) ([]*FSResult, error) {
	// BinSectorSize has already accepted the sector size.
	geoms, _ := iso.Geometries(sectorSize)
	var sec0Err error
	for _, g := range geoms {
		sr := &sectorReader{ra: ra, geom: g, start: start}
		var sig [2]byte
		_, err := sr.ReadAt(sig[:], 0)
		if err != nil || sig == apm.DriverSignature {
			out := parseAPM(sr, vr)
			// The map does not need sector 0, so it was looked for anyway.
			if err == nil || out[0].Type != FSApplePartitionMap {
				return out, nil
			}
			sec0Err = err
		}
		cooked := (size/int64(sectorSize) - start) * iso.UserDataSize
		if vol, err := hfs.Open(sr, 0, cooked); err == nil {
			res := &FSResult{}
			fillHFS(res, vol, start, vr)
			return []*FSResult{res}, nil
		}
	}
	return nil, sec0Err
}

// buildUDFResult describes an open UDF volume and maps each file to the disc
// sectors holding it.
func buildUDFResult(v *udf.Volume, sectorSize int, vr *VerifyResult) *FSResult {
	res := &FSResult{Type: FSUDF, VolumeLabel: v.Label, DeclaredSectors: v.Bytes() / int64(sectorSize)}
	res.checkEnd((v.End()+int64(sectorSize)-1)/int64(sectorSize), vr)
	// Walk fails only when the callback does, or for a root that Open read.
	if err := v.Walk(func(e udf.Entry) error {
		if e.IsDir() || e.Symlink != "" {
			return nil
		}
		entry := FileEntry{Path: e.Path}
		var ranges []SectorRange
		v.Ranges(e, func(rg udf.ImageRange) {
			start := rg.ImageOffset / int64(sectorSize)
			end := (rg.ImageOffset + rg.Length + int64(sectorSize) - 1) / int64(sectorSize)
			if n := len(ranges); n > 0 && ranges[n-1].End == start {
				ranges[n-1].End = end
				return
			}
			ranges = append(ranges, SectorRange{Start: start, End: end})
		})
		entry.setSectors(ranges)
		if vr != nil {
			entry.mark(vr)
		}
		if entry.Affected() {
			res.AffectedFiles++
		}
		res.Files = append(res.Files, entry)
		return nil
	}); err != nil {
		res.addIssue("%s", err)
	}
	for _, is := range v.Issues() {
		res.addIssue("%s", is)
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
			ranges = append(ranges, SectorRange{x.LBA - r.FirstSector(), x.LBA - r.FirstSector() + x.Sectors()})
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
	res.checkEnd(r.End(), vr)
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
// It begins at a track, and a partition's offset within that is left to
// apm.ReadMap and hfs.Open, since it can be part way into a 2048-byte sector.
type sectorReader struct {
	ra    io.ReaderAt
	geom  iso.Geometry
	start int64 // the sector the stream begins at
}

func (sr *sectorReader) ReadAt(p []byte, off int64) (int, error) {
	var totalRead int
	for totalRead < len(p) {
		currentOff := off + int64(totalRead)
		sector := sr.start + currentOff/iso.UserDataSize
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
//
// The first result carries what the map itself has to say. It is of type
// FSApplePartitionMap when no volume opened.
func parseAPM(sr *sectorReader, vr *VerifyResult) []*FSResult {
	res := &FSResult{Type: FSApplePartitionMap}

	m, err := apm.ReadMap(sr, 0)
	if err != nil {
		res.addIssue("the Apple partition map would not read: %s", err)
		return []*FSResult{res}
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

	out := []*FSResult{res}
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
		volume := res
		if res.Type != FSApplePartitionMap {
			volume = &FSResult{}
			out = append(out, volume)
		}
		fillHFS(volume, vol, sr.start, vr)
	}
	return out
}

// fillHFS describes an open HFS volume and maps each file's forks to the disc
// sectors holding them. start is the sector the volume's offsets count from.
func fillHFS(res *FSResult, vol *hfs.Volume, start int64, vr *VerifyResult) {
	res.Type = FSHFS
	if vol.Header != nil {
		res.Type = FSHFSPlus
	}
	end := vol.AllocBlockOffset(vol.Blocks())
	res.checkEnd(start+(end+iso.UserDataSize-1)/iso.UserDataSize, vr)
	res.VolumeLabel = vol.Label()
	res.DeclaredSectors = vol.Bytes() / iso.UserDataSize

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
					Start: start + rg.ImageOffset/iso.UserDataSize,
					End:   start + (rg.ImageOffset+rg.Length+iso.UserDataSize-1)/iso.UserDataSize,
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
			for lba := max(r.Start, 0); lba < min(r.End, src.Size/int64(sectorSize)); lba++ {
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
