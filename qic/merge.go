package qic

import (
	"cmp"
	"slices"
	"sort"
	"time"
)

// recordKey identifies one record in both the catalog and the data region.
type recordKey struct {
	name, short string
	pathLen     int
	modified    time.Time
	attributes  uint8
	dir         bool
}

func (f *File) key() recordKey {
	return recordKey{
		name: f.Name, short: f.ShortName, pathLen: f.pathLen,
		modified: f.Modified, attributes: f.Attributes, dir: f.Dir,
	}
}

// mergeScan completes a scan of the data region with what is left of a damaged
// catalog. The scan has every file whose record could be read, at its own
// position and with its own path. The catalog adds two things: the size of a
// file whose end the scan could not find, and the files whose records in the
// data region were lost, which follow the one listed before them.
func mergeScan(catalog, scan []File, drive string, end int64) []File {
	inScan := map[recordKey][]int{}
	for i := range scan {
		k := scan[i].key()
		inScan[k] = append(inScan[k], i)
	}
	inCatalog := map[recordKey]int{}
	for i := range catalog {
		inCatalog[catalog[i].key()]++
	}
	seen := map[recordKey]int{}

	out := slices.Clone(scan)
	// pos is where the record after the last placed one begins, or -1 when
	// that is unknown, and prev is that record's entry.
	pos := int64(-1)
	var prev *File
	for i := range catalog {
		f := catalog[i]
		k := f.key()
		at := -1
		// Both lists are in the same order, so records that look alike pair up
		// when each list has as many.
		if m := inScan[k]; len(m) > 0 && len(m) == inCatalog[k] {
			at = m[seen[k]]
			seen[k]++
		}
		next := len(scan)
		if pos >= 0 && !f.gap {
			next = sort.Search(len(scan), func(j int) bool { return scan[j].recOff >= pos })
			if at < 0 && next < len(scan) && scan[next].recOff == pos {
				at = next
			}
		}
		if at >= 0 {
			s := &out[at]
			if s.cut && f.Size <= end-s.dataOff && (at+1 == len(scan) || s.dataOff+f.Size <= scan[at+1].recOff) {
				s.Size, s.cut = f.Size, false
			}
			pos, prev = s.recOff+f.span, s
			continue
		}
		if pos < 0 || f.gap || pos+f.span > end || next < len(scan) && pos+f.span > scan[next].recOff {
			pos = -1
			continue
		}
		if !prev.dirLast() {
			// The entry is in the same directory as the one before it.
			f.components = prev.components
			f.Depth = len(f.components) + 1
			f.Path = joinPath(drive, f.components, f.Name)
		}
		if f.dataOff >= 0 {
			f.dataOff += pos - f.recOff
		}
		f.recOff = pos
		pos += f.span
		prev = &f
		out = append(out, f)
	}
	slices.SortStableFunc(out, func(a, b File) int { return cmp.Compare(a.recOff, b.recOff) })
	return out
}
