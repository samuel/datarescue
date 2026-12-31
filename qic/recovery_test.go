package qic_test

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testqic"
	"samuelks.com/datarescue/qic"
)

func manyFiles(n int) []testqic.File {
	files := make([]testqic.File, n)
	for i := range files {
		// Contents that do not compress, so the files spread over segments, and
		// that name their file, so another file's bytes are recognizable.
		var data []byte
		x := uint32(i + 1)
		for range 200 {
			x = x*1664525 + 1013904223
			data = fmt.Appendf(data, "%03d:%08x;", i, x)
		}
		files[i] = testqic.File{Dir: "DATA", Name: fmt.Sprintf("F%03d.TXT", i), Data: data}
	}
	return files
}

// A scan over a bad segment loses what the segment held and nothing more, and
// no file takes in the bytes of the ones after it.
func TestScanAcrossABadSegment(t *testing.T) {
	t.Parallel()
	files := manyFiles(150)
	raw := testqic.Build(testqic.Options{Compress: true, Files: files})
	// One sector of the third segment, past its header.
	const hole = testqic.VTBLSize + 2*testqic.SegmentSize + 512
	image, err := ddrescue.NewReader(bytes.NewReader(raw), []ddrescue.Block{
		{Offset: 0, Size: hole, Status: ddrescue.BlockStatusFinished},
		{Offset: hole, Size: 512, Status: ddrescue.BlockStatusFailedBlockBadSectors},
		{Offset: hole + 512, Size: int64(len(raw)) - hole - 512, Status: ddrescue.BlockStatusFinished},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := qic.OpenSource(qic.Source{Path: "test", Reader: image, Size: int64(len(raw))},
		qic.Options{Mode: qic.ModeScan})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close() //nolint:errcheck // read-only

	bad := a.Segments()[2]
	var lost, partial int
	for _, want := range files {
		f, ok := a.Find(want.Path())
		if !ok {
			lost++
			continue
		}
		got, err := io.ReadAll(a.OpenFile(f))
		if !bytes.HasPrefix(want.Data, got[:min(len(got), len(want.Data))]) {
			t.Errorf("%s holds bytes that are not its own", want.Name)
		}
		switch {
		case err != nil:
			partial++
			if f.Recoverable() {
				t.Errorf("%s: %v, but it was listed as recoverable", want.Name, err)
			}
		case !bytes.Equal(got, want.Data):
			t.Errorf("%s: %d bytes came back as whole; it holds %d", want.Name, len(got), len(want.Data))
		}
	}
	if partial != 1 {
		t.Errorf("%d files were cut short; only the one running into the segment should be", partial)
	}
	perFile := int64(len(files[0].Data))
	if most := int(bad.Length/perFile) + 1; lost == 0 || lost > most {
		t.Errorf("%d files lost; the segment held at most %d", lost, most)
	}
}

func TestVolumesAreReadFromTheirOwnSegments(t *testing.T) {
	t.Parallel()
	sets := [][]testqic.File{testqic.DefaultFiles(), manyFiles(40)}
	for _, compress := range []bool{false, true} {
		raw := testqic.BuildVolumes(testqic.Options{Compress: compress}, sets...)
		for i, files := range sets {
			for _, mode := range []qic.Mode{qic.ModeCatalog, qic.ModeScan} {
				a, err := qic.OpenSource(qic.Source{Path: "test", Reader: bytes.NewReader(raw), Size: int64(len(raw))},
					qic.Options{Volume: i + 1, Mode: mode})
				if err != nil {
					t.Fatalf("volume %d, compressed %v: %v", i+1, compress, err)
				}
				if mode == qic.ModeCatalog {
					noDiagnostics(t, a)
				}
				for _, want := range files {
					if want.IsDir {
						continue
					}
					got, err := readAll(t, a, fileNamed(t, a, want.Path()))
					if err != nil || !bytes.Equal(got, want.Data) {
						t.Errorf("volume %d, compressed %v: %s came back wrong (%v)", i+1, compress, want.Name, err)
					}
				}
				if err := a.Close(); err != nil {
					t.Error(err)
				}
			}
		}
	}
}
