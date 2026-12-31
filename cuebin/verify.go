package cuebin

import (
	"fmt"

	"samuelks.com/datarescue/cdrom"
	"samuelks.com/datarescue/ddrescue"
)

// SectorState records the verification results for a single sector.
type SectorState struct {
	BadSync    bool // sync pattern mismatch, on a sector the map calls recovered
	BadMSF     bool // wrong position for this track, on a sector the map calls recovered
	BadEDC     bool // EDC mismatch
	MapBad     bool // ddrescue map marks this sector bad
	Unreadable bool // the sector itself could not be read from the BIN
}

// VerifyResult holds the outcome of verifying a BIN file.
type VerifyResult struct {
	TotalSectors  int64
	SectorSize    int
	SizeUnaligned bool // file size is not a whole number of sectors
	// BadSync and BadMSF count only sectors the map calls recovered: a sector
	// that was never read has no sync pattern and no address, and reporting
	// that as a structural fault of the BIN would misstate the damage.
	BadSync int64
	BadMSF  int64
	BadEDC  int64
	BadMap  int64
	// Unreadable counts sectors that could not be read from the BIN at all.
	Unreadable int64
	// EDCBadMapGood counts sectors whose EDC fails although the map calls them
	// recovered: corruption the map did not catch. EDCGoodMapBad counts the
	// opposite, a sector the map calls bad whose EDC is intact, which usually
	// means the map is stale. The two say opposite things and are kept apart.
	EDCBadMapGood int64
	EDCGoodMapBad int64
	// GapSectors counts the sectors between two sessions, which hold no data
	// and are not checked.
	GapSectors int64
	Sectors    []SectorState

	hasMap bool
}

// LostSectors returns how many sectors of the BIN do not hold the disc's data:
// the map's count when there is a map, and the EDC's when there is not. With a
// map, a sector the map calls recovered whose EDC still fails (EDCBadMapGood)
// is a loss the map missed, so it is added too. BadMap and EDCBadMapGood are
// disjoint by construction, so no sector is counted twice.
func (r *VerifyResult) LostSectors() int64 {
	if r.BadMap > 0 {
		return r.BadMap + r.EDCBadMapGood
	}
	return r.BadEDC
}

// VerifyBIN checks the sync pattern, MSF sequence and EDC of every sector of
// the BIN, and cross-references the rescue map when there is one.
//
// It reads src.Raw on purpose. Comparing the bytes the map calls bad against
// the EDC is what produces EDCBadMapGood (corruption the map missed) and
// EDCGoodMapBad (a stale map). Through a map-checked reader those sectors
// would never be read and both counters would always be zero.
func VerifyBIN(src *Source, tracks []CueTrack) (*VerifyResult, error) {
	sectorSize, err := BinSectorSize(tracks)
	if err != nil {
		return nil, err
	}
	blocks := src.Blocks
	totalSectors := src.Size / int64(sectorSize)

	// Map every sector to its track. A failure here would leave every sector
	// without one, so EDC checking would silently do nothing while the report
	// still read clean.
	bounds, err := trackBounds(tracks, src.Size)
	if err != nil {
		return nil, fmt.Errorf("cuebin: cannot determine track bounds, EDC checking would be skipped: %w", err)
	}
	if len(bounds) != len(tracks) {
		return nil, fmt.Errorf("cuebin: track bounds count %d does not match track count %d", len(bounds), len(tracks))
	}
	// trackOf maps a sector to its track's index, or -1 for one in no track,
	// which is a sector in the gap between two sessions.
	trackOf := make([]int, totalSectors)
	for i := range trackOf {
		trackOf[i] = -1
	}
	for i, b := range bounds {
		for lba := b[0]; lba < b[1] && lba < totalSectors; lba++ {
			trackOf[lba] = i
		}
	}

	result := &VerifyResult{
		TotalSectors:  totalSectors,
		SectorSize:    sectorSize,
		SizeUnaligned: src.Size%int64(sectorSize) != 0,
		Sectors:       make([]SectorState, totalSectors),
		hasMap:        len(blocks) > 0,
	}

	ra := src.Raw()
	buf := make([]byte, sectorSize)
	var msf msfSequence
	var xa xaTrack
	curTrack := -1
	mapCursor := &mapScanner{blocks: blocks}

	for i := range totalSectors {
		state := &result.Sectors[i]
		if trackOf[i] < 0 {
			result.GapSectors++
			continue
		}
		mode := tracks[trackOf[i]].Mode

		if len(blocks) > 0 {
			state.MapBad = mapCursor.bad(i*int64(sectorSize), int64(sectorSize))
			if state.MapBad {
				result.BadMap++
			}
		}

		if _, err := ra.ReadAt(buf, i*int64(sectorSize)); err != nil {
			// Keep going: a verifier for damaged images must not stop at the
			// first sector it cannot read.
			state.Unreadable = true
			result.Unreadable++
			continue
		}

		if IsAudio(mode) {
			continue
		}
		if trackOf[i] != curTrack {
			msf.judge(result)
			xa.judge(result)
			curTrack = trackOf[i]
		}

		// A sector the map never recovered has no sync pattern and no address,
		// since its bytes were never read off the disc. Counting it would
		// report the same damage again as a (worse) structural fault of the
		// BIN. Its EDC is still compared below, because that is what tells a
		// stale map from a real loss.
		raw := sectorSize == cdrom.RawSectorSize
		if raw && !state.MapBad && [12]byte(buf[:12]) != syncPattern {
			state.BadSync = true
			result.BadSync++
		}

		kind, edc := checkSector(buf, mode)
		xa.add(i, kind, edc)
		switch {
		case edc == edcBad && kind == kindMode1:
			result.failEDC(state)
		case edc == edcGood && state.MapBad:
			result.EDCGoodMapBad++
		}

		// MSF sequence: bytes 12–14 hold this sector's absolute position in
		// BCD. A sector the map calls bad has no address to read.
		if raw && !state.MapBad {
			absLBA := cdrom.MSFToLBA(bcdToDec(buf[12]), bcdToDec(buf[13]), bcdToDec(buf[14]))
			msf.add(i, absLBA, !state.BadSync && !state.BadEDC)
		}
	}
	xa.judge(result)
	msf.judge(result)

	return result, nil
}

// failEDC records a sector whose EDC does not agree with its data.
func (r *VerifyResult) failEDC(state *SectorState) {
	state.BadEDC = true
	r.BadEDC++
	if r.hasMap && !state.MapBad {
		r.EDCBadMapGood++
	}
}

// xaTrack finds the damaged Mode 2 sectors of one track. A sector whose
// subheader or EDC does not check out is damaged on a CD-ROM XA disc and an
// ordinary one on a disc with no subheaders, which only the rest of the track
// can tell apart.
type xaTrack struct {
	doubtful []int64
	proven   bool // an EDC agreed
	noEDC    int  // Form 2 sectors that record no EDC
}

func (x *xaTrack) add(sector int64, kind sectorKind, edc edcResult) {
	switch {
	case kind == kindUnknown || kind == kindMode1:
	case edc == edcGood:
		x.proven = true
	case edc == edcBad || kind == kindFormless:
		x.doubtful = append(x.doubtful, sector)
	default:
		x.noEDC++
	}
}

// judge marks the damaged sectors and starts over.
func (x *xaTrack) judge(result *VerifyResult) {
	if x.proven || x.noEDC > len(x.doubtful) {
		for _, sec := range x.doubtful {
			result.failEDC(&result.Sectors[sec])
		}
	}
	*x = xaTrack{}
}

// msfSequence checks that the sectors of one track carry consecutive addresses.
//
// In a sound track every address differs from the sector's position in the BIN
// by the same amount. The amount most sectors agree on is taken as the track's,
// so a damaged header is reported as one sector however early in the track it
// is, and an audio track, which carries no addresses, cannot affect the next.
type msfSequence struct {
	sectors []int64
	shifts  []int64
	// trusted counts the shifts of sectors whose sync pattern and EDC are good,
	// and all those of every sector, for a track with no such sector.
	trusted, all map[int64]int
}

func (m *msfSequence) add(sector, absLBA int64, trusted bool) {
	if m.all == nil {
		m.trusted, m.all = make(map[int64]int), make(map[int64]int)
	}
	shift := absLBA - sector
	m.sectors = append(m.sectors, sector)
	m.shifts = append(m.shifts, shift)
	m.all[shift]++
	if trusted {
		m.trusted[shift]++
	}
}

// judge marks the track's sectors that are out of sequence and starts over.
func (m *msfSequence) judge(result *VerifyResult) {
	votes := m.trusted
	if len(votes) == 0 {
		votes = m.all
	}
	var want int64
	var most int
	// In sector order, so a tie goes to the earlier sector.
	for _, shift := range m.shifts {
		if votes[shift] > most {
			want, most = shift, votes[shift]
		}
	}
	for i, shift := range m.shifts {
		if shift != want {
			result.Sectors[m.sectors[i]].BadMSF = true
			result.BadMSF++
		}
	}
	*m = msfSequence{}
}

// bcdToDec decodes one packed-BCD byte. The result is at most 165, so it fits
// back into a byte for the MSF helpers.
func bcdToDec(b byte) byte {
	return (b>>4)*10 + b&0x0F
}

// mapScanner answers "is this byte range covered by a non-finished block?" for
// sectors visited in increasing order. The blocks are sorted, so a cursor
// advancing alongside the sectors makes the whole scan O(sectors + blocks)
// instead of rescanning the block list for every sector.
type mapScanner struct {
	blocks []ddrescue.Block
	i      int
}

func (m *mapScanner) bad(start, size int64) bool {
	// No map at all: nothing is known to be missing, and an absent map is not
	// an empty one. This is the same guard as in unrecovered.
	if len(m.blocks) == 0 {
		return false
	}
	end := start + size
	// Drop blocks that end at or before this sector; later sectors start later
	// still, so they will never be needed again.
	for m.i < len(m.blocks) && m.blocks[m.i].Offset+m.blocks[m.i].Size <= start {
		m.i++
	}
	// Coverage has to be contiguous and finished, as in ddrescue.Unrecovered: a
	// hole in the map, or the tail past its last block, is non-tried and not
	// data. Treating it as good would count the sector's missing sync and
	// failed EDC as structural faults of the BIN and as EDCBadMapGood, while
	// ExtractDataTrack treats the same bytes as lost.
	covered := start
	for j := m.i; j < len(m.blocks) && m.blocks[j].Offset < end; j++ {
		b := m.blocks[j]
		if b.Offset > covered || b.Status != ddrescue.BlockStatusFinished {
			return true
		}
		covered = max(covered, b.Offset+b.Size)
	}
	return covered < end
}
