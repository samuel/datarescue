package iso

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"samuelks.com/datarescue/internal/testiso"
)

// withoutHeaders is a raw image with the sync pattern and header of each sector
// left out, as a MODE2/2336 track holds it.
func withoutHeaders(raw []byte) []byte {
	var out []byte
	for ; len(raw) > 0; raw = raw[RawSectorSize:] {
		out = append(out, raw[16:RawSectorSize]...)
	}
	return out
}

func entries(t *testing.T, r *Reader) map[string]DirEntry {
	t.Helper()
	out := make(map[string]DirEntry)
	if err := r.Walk(func(e DirEntry) error { out[e.Path] = e; return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMode2Disc(t *testing.T) {
	t.Parallel()
	for name, img := range map[string][]byte{"raw": testiso.BuildXA(), "2336": withoutHeaders(testiso.BuildXA())} {
		r, err := OpenReader(bytes.NewReader(img))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		files := entries(t, r)
		if issues := r.Issues(); len(issues) != 0 {
			t.Errorf("%s: a sound image reported issues: %v", name, issues)
		}
		for path, want := range map[string][]byte{
			"/" + testiso.FileName:  []byte(testiso.FileData),
			"/" + testiso.BigName:   testiso.BigData(),
			"/" + testiso.VideoName: testiso.VideoData(),
		} {
			e := files[path]
			if e.Size != int64(len(want)) {
				t.Errorf("%s: %s is listed with %d bytes; want %d", name, path, e.Size, len(want))
			}
			if got, err := io.ReadAll(r.OpenFile(e)); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: %s: %d bytes, %v; want its %d bytes", name, path, len(got), err, len(want))
			}
			at := r.OpenFileAt(e)
			if got, err := io.ReadAll(io.NewSectionReader(at, 0, at.Size())); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: %s through ReadAt: %d bytes, %v; want its %d bytes", name, path, len(got), err, len(want))
			}
		}
	}
}

// A file with sectors of the other form ends with an error, since the data
// after them cannot be placed.
func TestMixedFormsAreAnError(t *testing.T) {
	t.Parallel()
	img := testiso.BuildXA()
	sec := img[(testiso.BigLBA+1)*RawSectorSize:]
	sec[18] |= submodeForm2
	sec[22] |= submodeForm2
	r, err := OpenReader(bytes.NewReader(img))
	if err != nil {
		t.Fatal(err)
	}
	e := entries(t, r)["/"+testiso.BigName]
	got, err := io.ReadAll(r.OpenFile(e))
	if !errors.Is(err, ErrSectorForm) || !bytes.Equal(got, testiso.BigData()[:UserDataSize]) {
		t.Errorf("read %d bytes, %v; want the first sector and ErrSectorForm", len(got), err)
	}
	var se *SectorReadError
	_, err = r.OpenFileAt(e).ReadAt(make([]byte, 10), UserDataSize+5)
	if !errors.Is(err, ErrSectorForm) || !errors.As(err, &se) || se.Offset != UserDataSize || se.LBA != testiso.BigLBA+1 {
		t.Errorf("ReadAt = %v; want ErrSectorForm for the file's second sector", err)
	}
}

// A cooked image cannot hold a Form 2 file, which has to be said.
func TestForm2FileInACookedImage(t *testing.T) {
	t.Parallel()
	var cooked []byte
	for raw := testiso.BuildXA(); len(raw) > 0; raw = raw[RawSectorSize:] {
		cooked = append(cooked, raw[24:24+UserDataSize]...)
	}
	r, err := OpenReader(bytes.NewReader(cooked))
	if err != nil {
		t.Fatal(err)
	}
	entries(t, r)
	if issues := r.Issues(); len(issues) != 1 {
		t.Errorf("issues = %v; want one, about %s", issues, testiso.VideoName)
	}
}
