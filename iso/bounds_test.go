package iso

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"samuelks.com/datarescue/ddrescue"
)

// oneFile builds an image holding FILE.TXT at the returned LBA, and lets edit
// change its directory record.
func oneFile(t *testing.T, size uint32, edit func(rec []byte)) (*isoBuilder, int) {
	t.Helper()
	b := newISOBuilder()
	b.buildSetTerminator(b.alloc())
	root := b.alloc()
	attrs, data := b.alloc(), b.alloc()
	copy(b.sector(attrs), "EXTENDED ATTRIBUTES")
	copy(b.sector(data), "file contents")
	putDirRecord(b.sector(root), 0, uint32(attrs), size, false, []byte("FILE.TXT;1"))
	edit(b.sector(root))
	b.buildPVD(uint32(root), 2048, "BOUNDS")
	return b, data
}

func onlyEntry(t *testing.T, r *Reader) DirEntry {
	t.Helper()
	var out []DirEntry
	if err := r.Walk(func(e DirEntry) error { out = append(out, e); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("walked %d entries; want 1", len(out))
	}
	return out[0]
}

func TestExtendedAttributesAreNotFileData(t *testing.T) {
	t.Parallel()
	b, data := oneFile(t, 13, func(rec []byte) { rec[1] = 1 })
	r := openBuilt(t, b)
	e := onlyEntry(t, r)
	if e.StartLBA != int64(data) {
		t.Errorf("StartLBA = %d; want %d, past the attribute record", e.StartLBA, data)
	}
	if got, err := io.ReadAll(r.OpenFile(e)); err != nil || string(got) != "file contents" {
		t.Errorf("read %q, %v", got, err)
	}
}

func TestInterleavedFileIsRefused(t *testing.T) {
	t.Parallel()
	b, _ := oneFile(t, 13, func(rec []byte) { rec[26], rec[27] = 1, 1 })
	r := openBuilt(t, b)
	e := onlyEntry(t, r)
	if !hasIssue(r, "interleaved") {
		t.Errorf("issues = %q; want the interleaved file reported", r.Issues())
	}
	if _, err := io.ReadAll(r.OpenFile(e)); !errors.Is(err, ErrInterleaved) {
		t.Errorf("OpenFile read = %v; want ErrInterleaved", err)
	}
	if _, err := r.OpenFileAt(e).ReadAt(make([]byte, 1), 0); !errors.Is(err, ErrInterleaved) {
		t.Errorf("OpenFileAt read = %v; want ErrInterleaved", err)
	}
}

// A size no disc could hold must not be filled out to with zeros.
func TestCorruptSizeStopsAtTheImageEnd(t *testing.T) {
	t.Parallel()
	b, _ := oneFile(t, 0xFFFFF000, func([]byte) {})
	r := openBuilt(t, b)
	e := onlyEntry(t, r)
	if !hasIssue(r, "past the end of") {
		t.Errorf("issues = %q; want the size reported", r.Issues())
	}
	var out, mapped closableBuffer
	f, err := ddrescue.Fill(&out,
		func() (io.WriteCloser, string, error) { return &mapped, "map", nil },
		func(l *ddrescue.GapLog) (io.Reader, error) {
			fr := r.OpenFile(e)
			fr.Fill(l)
			return fr, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if f.Err == nil {
		t.Error("the read ended cleanly")
	}
	if want := 2 * UserDataSize; out.Len() != want {
		t.Errorf("wrote %d bytes; want the %d the image holds", out.Len(), want)
	}
}

type closableBuffer struct{ bytes.Buffer }

func (*closableBuffer) Close() error { return nil }

func TestLogicalBlockSize(t *testing.T) {
	t.Parallel()
	set := func(le, be uint16) *isoBuilder {
		b, _ := oneFile(t, 13, func([]byte) {})
		binary.LittleEndian.PutUint16(b.sector(16)[128:], le)
		binary.BigEndian.PutUint16(b.sector(16)[130:], be)
		return b
	}
	if _, err := OpenReader(bytes.NewReader(bytes.Join(set(512, 512).sectors, nil))); !errors.Is(err, ErrBlockSize) {
		t.Errorf("512-byte blocks = %v; want ErrBlockSize", err)
	}
	r := openBuilt(t, set(0, 0))
	if !hasIssue(r, "logical block size") {
		t.Errorf("issues = %q; want the damaged field reported", r.Issues())
	}
	if got := onlyEntry(t, r); got.Size != 13 {
		t.Errorf("the volume did not read past a damaged block size: %+v", got)
	}
}
