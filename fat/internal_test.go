package fat

import (
	"testing"
	"time"
)

// A FAT12 entry takes a byte and a half, so an entry belongs to a lost range
// when either of the bytes it touches is in it.
func TestEntryRangesFAT12(t *testing.T) {
	t.Parallel()
	f := &FAT{Type: TypeFAT12}
	const entries = 40
	for start := range 30 {
		for end := start + 1; end <= 30; end++ {
			lost := Table{Unreadable: f.entryRanges([]ByteRange{{Start: start, End: end}}, entries)}
			for n := range entries {
				first := n * 3 / 2
				want := first+1 < start || first >= end
				if got := lost.Readable(uint32(n)); got != want {
					t.Fatalf("bytes [%d,%d): entry %d readable = %t; want %t", start, end, n, got, want)
				}
			}
		}
	}
}

func TestImpossibleDates(t *testing.T) {
	t.Parallel()
	date := func(y, m, d int) uint16 { return uint16((y-1980)<<9 | m<<5 | d) }
	clock := func(h, m, s int) uint16 { return uint16(h<<11 | m<<5 | s/2) }
	for _, tc := range []struct {
		name       string
		date, time uint16
		want       time.Time
	}{
		{"valid", date(1996, 2, 29), clock(23, 59, 58), time.Date(1996, 2, 29, 23, 59, 58, 0, time.Local)},
		{"no date", 0, clock(1, 2, 4), time.Time{}},
		{"month 13", date(1996, 13, 1), 0, time.Time{}},
		{"day 0", date(1996, 5, 0), 0, time.Time{}},
		{"February 30", date(1996, 2, 30), 0, time.Time{}},
		{"February 29 in a common year", date(1997, 2, 29), 0, time.Time{}},
		// The day is still good when the time of day is not.
		{"hour 25", date(1997, 3, 4), clock(25, 0, 0), time.Date(1997, 3, 4, 0, 0, 0, 0, time.Local)},
		{"minute 61", date(1997, 3, 4), clock(5, 61, 0), time.Date(1997, 3, 4, 0, 0, 0, 0, time.Local)},
		{"second 62", date(1997, 3, 4), clock(5, 6, 62), time.Date(1997, 3, 4, 0, 0, 0, 0, time.Local)},
	} {
		if got := decodeFATDateTime(tc.date, tc.time, 0, 0); !got.Equal(tc.want) {
			t.Errorf("%s: %v; want %v", tc.name, got, tc.want)
		}
	}
}
