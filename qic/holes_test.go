package qic_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testqic"
	"samuelks.com/datarescue/qic"
)

// openLosing opens raw with the given sectors, by file offset, unreadable.
func openLosing(t *testing.T, raw []byte, sectors ...int64) *qic.Archive {
	t.Helper()
	var blocks []ddrescue.Block
	var pos int64
	for _, s := range sectors {
		s = s / 512 * 512
		blocks = append(blocks,
			ddrescue.Block{Offset: pos, Size: s - pos, Status: ddrescue.BlockStatusFinished},
			ddrescue.Block{Offset: s, Size: 512, Status: ddrescue.BlockStatusFailedBlockBadSectors})
		pos = s + 512
	}
	blocks = append(blocks, ddrescue.Block{Offset: pos, Size: int64(len(raw)) - pos, Status: ddrescue.BlockStatusFinished})
	image, err := ddrescue.NewReader(bytes.NewReader(raw), blocks)
	if err != nil {
		t.Fatal(err)
	}
	return openImage(t, image, int64(len(raw)))
}

func openImage(t *testing.T, r io.ReaderAt, size int64) *qic.Archive {
	t.Helper()
	a, err := qic.OpenSource(qic.Source{Path: "test", Reader: r, Size: size}, qic.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() }) //nolint:errcheck // read-only
	return a
}

func openBytes(t *testing.T, raw []byte) *qic.Archive {
	t.Helper()
	return openImage(t, bytes.NewReader(raw), int64(len(raw)))
}

// allWhole fails for every file that does not come back as it was.
func allWhole(t *testing.T, a *qic.Archive, files []testqic.File) {
	t.Helper()
	for _, want := range files {
		if want.IsDir {
			continue
		}
		f, ok := a.Find(want.Path())
		if !ok {
			t.Errorf("%s is not listed", want.Path())
			continue
		}
		if got, err := readAll(t, a, f); err != nil || !bytes.Equal(got, want.Data) {
			t.Errorf("%s: %d of %d bytes came back (%v)", want.Path(), len(got), len(want.Data), err)
		}
	}
}

func fillAll(t *testing.T, a *qic.Archive, f *qic.File) ([]byte, ddrescue.Filled) {
	t.Helper()
	var out, mapped buffer
	res, err := ddrescue.Fill(&out,
		func() (io.WriteCloser, string, error) { return &mapped, "out.map", nil },
		func(l *ddrescue.GapLog) (io.Reader, error) {
			r := a.OpenFile(f)
			r.Fill(l)
			return r, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), res
}

type buffer struct{ bytes.Buffer }

func (*buffer) Close() error { return nil }

func TestTerminatorLosesNothing(t *testing.T) {
	t.Parallel()
	files := testqic.DefaultFiles()
	a := build(t, testqic.Options{Compress: true, Files: files, Terminator: true})
	noDiagnostics(t, a)
	allWhole(t, a, files)
}

func TestAFileThatLostItsEnd(t *testing.T) {
	t.Parallel()
	files := manyFiles(600)
	for _, compress := range []bool{false, true} {
		raw := testqic.Build(testqic.Options{Compress: compress, Files: files})
		for _, cut := range []int{100, testqic.SegmentSize, 2*testqic.SegmentSize + 700} {
			t.Run(name(compress, testqic.Win95), func(t *testing.T) {
				t.Parallel()
				a := openBytes(t, raw[:len(raw)-cut])
				allWhole(t, a, files)
			})
		}
	}
}

func TestALostCatalogSectorLosesNoFile(t *testing.T) {
	t.Parallel()
	files := manyFiles(600)
	for _, compress := range []bool{false, true} {
		raw := testqic.Build(testqic.Options{Compress: compress, Files: files})
		_, catalog := openBytes(t, raw).Layout()
		for _, at := range []int64{0, 700, 5000, testqic.SegmentSize, testqic.SegmentSize + 9000} {
			t.Run(name(compress, testqic.Win95), func(t *testing.T) {
				t.Parallel()
				a := openLosing(t, raw, catalog+at)
				allWhole(t, a, files)
				if len(a.Diagnostics()) == 0 {
					t.Error("the lost sector was not reported")
				}
			})
		}
	}
}

// With a hole in both the catalog and the data region, what is left of the
// catalog supplies the files whose records the scan could not read.
func TestCatalogAndScanCompleteEachOther(t *testing.T) {
	t.Parallel()
	files := manyFiles(300)
	raw := testqic.Build(testqic.Options{Files: files})
	sound := openBytes(t, raw)
	_, catalog := sound.Layout()
	victim := fileNamed(t, sound, files[40].Path())
	const dataStart = testqic.VTBLSize
	a := openLosing(t, raw, dataStart+victim.RecordOffset(), catalog+20000)

	for i, want := range files {
		f, ok := a.Find(want.Path())
		if !ok {
			t.Errorf("%s is not listed", want.Path())
			continue
		}
		got, res := fillAll(t, a, f)
		if len(got) != len(want.Data) {
			t.Errorf("%s: %d bytes, want %d", want.Name, len(got), len(want.Data))
			continue
		}
		var lost int64
		for _, g := range res.Gaps {
			lost += g.Length
			copy(got[g.FileOffset:], want.Data[g.FileOffset:g.FileOffset+g.Length])
		}
		if !bytes.Equal(got, want.Data) {
			t.Errorf("%s holds wrong bytes the map does not record", want.Name)
		}
		if lost > 512 || lost > 0 && (i < 39 || i > 40) {
			t.Errorf("%s lost %d bytes to a sector near file 40", want.Name, lost)
		}
	}
}

func TestABadSectorCostsItsOwnBytes(t *testing.T) {
	t.Parallel()
	files := testqic.DefaultFiles()
	for _, compress := range []bool{false, true} {
		raw := testqic.Build(testqic.Options{Compress: compress, Files: files})
		sound := openBytes(t, raw)
		f := fileNamed(t, sound, `C:\SRC\NOISE.BIN`)
		var seg qic.Segment
		for _, s := range sound.Segments() {
			if s.Start > f.DataOffset() && s.End() < f.DataOffset()+f.Size {
				seg = s
			}
		}
		if seg.Length == 0 {
			t.Fatal("no segment lies inside the file")
		}
		a := openLosing(t, raw, seg.FileOffset+15000)
		got, res := fillAll(t, a, fileNamed(t, a, f.Path))
		want := fileData(files, "NOISE.BIN")
		if len(got) != len(want) || len(res.Gaps) != 1 {
			t.Fatalf("compressed %v: %d bytes with %d holes, want %d with 1", compress, len(got), len(res.Gaps), len(want))
		}
		// A compressed stream cannot be resumed after the hole.
		most := int64(512)
		if compress {
			most = seg.Length * 2 / 3
		}
		if g := res.Gaps[0]; g.Length > most {
			t.Errorf("compressed %v: one sector cost %d bytes, want at most %d", compress, g.Length, most)
		} else if !bytes.Equal(got[:g.FileOffset], want[:g.FileOffset]) ||
			!bytes.Equal(got[g.FileOffset+g.Length:], want[g.FileOffset+g.Length:]) {
			t.Errorf("compressed %v: bytes outside the hole are wrong", compress)
		}
	}
}

func fileData(files []testqic.File, name string) []byte {
	for _, f := range files {
		if f.Name == name {
			return f.Data
		}
	}
	return nil
}

func TestADamagedHeaderIsPlacedByItsContents(t *testing.T) {
	t.Parallel()
	files := testqic.DefaultFiles()
	raw := testqic.Build(testqic.Options{Compress: true, Files: files})
	data := openBytes(t, raw).DataSegments()
	for _, lost := range [][]int{{0}, {1}, {2, 3}, {data - 1}} {
		b := bytes.Clone(raw)
		for _, seg := range lost {
			clear(b[testqic.VTBLSize+seg*testqic.SegmentSize:][:10])
		}
		a := openBytes(t, b)
		if s := a.Segments()[lost[0]]; s.State != qic.SegmentInferred {
			t.Errorf("segments %v: %s", lost, s.State)
		}
		allWhole(t, a, files)
		if len(a.Diagnostics()) == 0 {
			t.Errorf("segments %v: the damage was not reported", lost)
		}
	}
}

func TestADamagedMediumRecordKeepsTheVariant(t *testing.T) {
	t.Parallel()
	files := testqic.DefaultFiles()
	raw := testqic.Build(testqic.Options{Compress: true, Files: files, Variant: testqic.Win98})
	clear(raw[testqic.VTBLSize:][:testqic.VTBLSize])
	a := openBytes(t, raw)
	if v := a.Volume().Variant; v != qic.VariantWin98 {
		t.Errorf("read as %s", v)
	}
	allWhole(t, a, files)
	if kinds(a.Diagnostics())[qic.DiagVariantAssumed] == 0 {
		t.Error("the damaged record was not reported")
	}
}

// Every byte of a damaged compressed stream is in doubt, including those before
// the point where it stops making sense.
func TestADamagedStreamPutsItsBytesInDoubt(t *testing.T) {
	t.Parallel()
	files := testqic.DefaultFiles()
	a, err := open(testqic.Options{Compress: true, Files: files, BadSegment: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close() //nolint:errcheck // read-only
	bad := a.Segments()[2]
	var doubted int
	for i := range a.Files() {
		f := &a.Files()[i]
		if f.Dir || f.Size == 0 {
			continue
		}
		r := a.OpenFile(f)
		got, err := io.ReadAll(r)
		if len(r.Errors()) > 0 {
			doubted++
			if !strings.Contains(r.Errors()[0].Error(), "may be wrong") {
				t.Errorf("%s: %v", f.Path, r.Errors()[0])
			}
			if f.DataOffset() >= bad.End() || f.DataOffset()+f.Size <= bad.Start {
				t.Errorf("%s is not in the damaged segment", f.Path)
			}
			if a.Check(f).OK() {
				t.Errorf("%s passed its check", f.Path)
			}
			continue
		}
		if want := fileData(files, f.Name); err == nil && !bytes.Equal(got, want) {
			t.Errorf("%s holds wrong bytes and nothing says so", f.Path)
		}
	}
	if doubted == 0 {
		t.Error("no file was reported")
	}
}

func TestAnUnknownAlgorithmIsNotGuessedAt(t *testing.T) {
	t.Parallel()
	files := testqic.DefaultFiles()
	raw := testqic.Build(testqic.Options{Compress: true, Files: files, BadSegment: 2})
	raw[124] = 0x80 | 5
	a := openBytes(t, raw)
	var whole int
	for _, want := range files {
		if want.IsDir {
			continue
		}
		got, err := readAll(t, a, fileNamed(t, a, want.Path()))
		if !bytes.HasPrefix(want.Data, got) {
			t.Errorf("%s holds bytes that are not its own", want.Name)
		}
		if err == nil {
			whole++
		}
	}
	if whole == 0 {
		t.Error("no segment was tried as QIC-122")
	}
}

// A file the catalog makes larger than the data region ends with an error that
// io.Copy does not take for a clean end.
func TestAFilePastTheDataIsNotACleanEnd(t *testing.T) {
	t.Parallel()
	files := []testqic.File{{Name: "ONLY.TXT", Data: []byte("some text")}}
	raw := testqic.Build(testqic.Options{Files: files})
	_, catalog := openBytes(t, raw).Layout()
	root := int64(binary.LittleEndian.Uint16(raw[catalog:])) + 2
	binary.LittleEndian.PutUint32(raw[catalog+root+0x11:], 100000)
	a := openBytes(t, raw)
	n, err := io.Copy(io.Discard, a.OpenFile(fileNamed(t, a, `C:\ONLY.TXT`)))
	if err == nil {
		t.Errorf("%d bytes came back as the whole file", n)
	}
}
