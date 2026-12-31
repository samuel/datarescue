package fat

import "testing"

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
