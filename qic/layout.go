package qic

import (
	"encoding/binary"
	"errors"
	"io"
)

// layout is where the two regions of a volume start and how much of the file
// they cover: where the data begins and where the catalog begins. The format
// states this three different ways, which have to be reconciled.
type layout struct {
	headerBytes  int64 // volume table records, plus an MDID when present
	dataStart    int64
	catalogStart int64
	end          int64 // where the volume's last segment ends
	segments     int   // segments of the volume, from dataStart
	dataSegments int
	catalogSegs  int
	compressed   bool
	variant      Variant
}

// resolveLayout places the regions. For a single volume, and that is every
// archive Windows 95 wrote, the catalog is found by backing whole segments off
// the end of the file: the directory needs ceil(dirSz/payload) of them, where
// the payload is what one segment holds once a compressed archive's segment
// header is deducted.
//
// The reference implementation divides dirSz by the whole segment size even
// for a compressed archive, which asks for one segment too few whenever dirSz
// lands near a multiple of it, and its documentation then backs off the file
// by a multiple of the payload instead of the grid, which does not land on a
// segment boundary at all. The segment count has to use the payload size, and
// the backing off has to use the grid.
//
// The file may have lost its end, so the count is checked against where the
// catalog says it is; see findCatalog.
//
// Windows 98 and ME with several volumes state the regions outright, in QFA
// block numbers counted from 3.
func resolveLayout(r io.ReaderAt, v Volume, volumes int, variant Variant, size int64, diag diagFunc) (layout, error) {
	lay := layout{
		headerBytes: int64(volumes) * VTBLSize,
		compressed:  v.Compressed,
		variant:     variant,
	}
	if variant == VariantWin98 {
		lay.headerBytes += VTBLSize
	}
	if size <= lay.headerBytes {
		return lay, errors.New("qic: the file holds a header region and nothing else")
	}

	grid := size - lay.headerBytes
	lay.segments = int((grid + SegmentSize - 1) / SegmentSize)
	if grid%SegmentSize != 0 {
		diag(DiagVTBLInconsistent,
			"the file is %d bytes past its header region, %d short of a whole %d-byte segment, so its last segment is truncated",
			grid, SegmentSize-grid%SegmentSize, SegmentSize)
	}
	if want := int(v.Segments[1]) - int(v.Segments[0]) + 1; volumes == 1 && want != lay.segments {
		diag(DiagVTBLInconsistent,
			"the volume table names QFA blocks %d to %d, which is %d segments, but the file holds %d",
			v.Segments[0], v.Segments[1], want, lay.segments)
	}

	// The grid's end, which is past the file's when the last segment is cut.
	gridEnd := lay.headerBytes + int64(lay.segments)*SegmentSize
	lay.dataStart, lay.end = lay.headerBytes, gridEnd
	payload := int64(SegmentSize)
	if v.Compressed {
		payload = segPayload
	}

	switch {
	case volumes > 1 && variant == VariantWin98:
		// QFA block numbers count from 3, so block 3 is the first segment past
		// the header region.
		lay.catalogStart = lay.headerBytes + (int64(v.QFAEnd)-3)*SegmentSize
		lay.dataStart = lay.headerBytes + (int64(v.QFAStart)-3)*SegmentSize
		// Other volumes can follow this one, so its catalog ends where the
		// directory's own size says.
		if segs := (v.DirSize + payload - 1) / payload; segs > 0 {
			lay.end = min(lay.catalogStart+segs*SegmentSize, gridEnd)
		}
	default:
		segs := (v.DirSize + payload - 1) / payload
		lay.catalogStart = gridEnd - segs*SegmentSize
		if volumes == 1 {
			findCatalog(r, v, &lay, diag)
		}
	}

	if lay.catalogStart <= lay.dataStart || lay.catalogStart >= size ||
		(lay.catalogStart-lay.headerBytes)%SegmentSize != 0 {
		diag(DiagVTBLInconsistent,
			"a directory of %d bytes puts the catalog at 0x%x, which is not a segment boundary inside the data, so it is taken as the last segment instead",
			v.DirSize, lay.catalogStart)
		lay.catalogStart = lay.headerBytes + int64(lay.segments-1)*SegmentSize
		lay.end = gridEnd
	}
	if lay.dataStart < lay.headerBytes || lay.dataStart >= lay.catalogStart ||
		(lay.dataStart-lay.headerBytes)%SegmentSize != 0 {
		diag(DiagVTBLInconsistent,
			"the volume table puts the data at 0x%x, which is not a segment boundary before the catalog, so it is taken to start at 0x%x",
			lay.dataStart, lay.headerBytes)
		lay.dataStart = lay.headerBytes
	}

	lay.dataSegments = int((lay.catalogStart - lay.dataStart) / SegmentSize)
	lay.catalogSegs = int((lay.end - lay.catalogStart) / SegmentSize)
	lay.segments = lay.dataSegments + lay.catalogSegs
	return lay, nil
}

// findCatalog checks the catalog's position against what the file holds there,
// and moves it when the catalog begins somewhere else. The position counted
// back from the end is wrong once the file has lost whole segments.
//
// A compressed archive's first catalog segment is stored and records the size
// of the data as its offset. An uncompressed one has no segment headers, but
// its data fills whole segments, so its size says where the catalog begins.
func findCatalog(r io.ReaderAt, v Volume, lay *layout, diag diagFunc) {
	if v.DataSize <= 0 {
		return
	}
	var isCatalog func(off int64) bool
	first := lay.dataStart
	last := lay.dataStart + int64(lay.segments-1)*SegmentSize
	if v.Compressed {
		head := make([]byte, segHeadSize)
		isCatalog = func(off int64) bool {
			if _, err := readFull(r, head, off); err != nil {
				return false
			}
			size := binary.LittleEndian.Uint16(head[8:])
			return int64(binary.LittleEndian.Uint32(head)) == v.DataSize &&
				size&rawSegFlag != 0 && size != rawSegFlag
		}
	} else {
		first += (v.DataSize + SegmentSize - 1) / SegmentSize * SegmentSize
		last = min(first, last)
		head := make([]byte, fix1Size)
		isCatalog = func(off int64) bool {
			if _, err := readFull(r, head, off); err != nil {
				return false
			}
			_, ok := plausibleRecord(head)
			return ok
		}
	}
	if lay.catalogStart > lay.dataStart && isCatalog(lay.catalogStart) {
		return
	}
	for off := first; off <= last; off += SegmentSize {
		if off <= lay.dataStart || !isCatalog(off) {
			continue
		}
		diag(DiagVTBLInconsistent,
			"counting back from the end of the file puts the catalog at 0x%x, but it begins at 0x%x, so the file has lost its end",
			lay.catalogStart, off)
		lay.catalogStart = off
		return
	}
}
