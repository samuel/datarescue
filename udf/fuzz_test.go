package udf

import (
	"bytes"
	"slices"
	"testing"
)

// FuzzOpen reads a whole volume from raw bytes. Checksums keep random changes
// from getting past the first descriptor, so they are made right first.
func FuzzOpen(f *testing.F) {
	img := image(f, "small")
	f.Add(img)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		data = slices.Clone(data)
		for n := 0; (n+1)*fixtureBlock <= len(data); n++ {
			b := data[n*fixtureBlock:][:fixtureBlock]
			if id := le.Uint16(b); id > 0 && id <= tagExtendedEntry {
				retag(b, le.Uint32(b[12:]))
			}
		}
		v, err := Open(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return
		}
		var seen int
		_ = v.Walk(func(e Entry) error {
			if seen++; seen > 10000 {
				t.Skip()
			}
			var at int64
			v.Ranges(e, func(r ImageRange) {
				if r.Length <= 0 || r.FileOffset < at || r.FileOffset+r.Length > e.Size || r.ImageOffset < 0 {
					t.Fatalf("range %+v of a file of %d bytes, after %d", r, e.Size, at)
				}
				at = r.FileOffset + r.Length
			})
			if r, err := v.OpenFile(e); err == nil {
				_, _ = r.Read(make([]byte, 4096))
			}
			return nil
		})
		_ = v.Issues()
	})
}
