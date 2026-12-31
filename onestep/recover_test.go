package onestep_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/test1step"
	"samuelks.com/datarescue/onestep"
)

// source supplies a disk from memory with the given sectors, by file offset,
// unreadable.
func source(t *testing.T, name string, raw []byte, sectors ...int64) onestep.Source {
	t.Helper()
	var blocks []ddrescue.Block
	var pos int64
	add := func(off, size int64, st ddrescue.BlockStatus) {
		if size > 0 {
			blocks = append(blocks, ddrescue.Block{Offset: off, Size: size, Status: st})
		}
	}
	for _, s := range sectors {
		s = s / 512 * 512
		add(pos, s-pos, ddrescue.BlockStatusFinished)
		add(s, 512, ddrescue.BlockStatusFailedBlockBadSectors)
		pos = s + 512
	}
	add(pos, int64(len(raw))-pos, ddrescue.BlockStatusFinished)
	r, err := ddrescue.NewReader(bytes.NewReader(raw), blocks)
	if err != nil {
		t.Fatal(err)
	}
	return onestep.Source{Path: name, Reader: r, Size: int64(len(raw))}
}

func openSources(t *testing.T, srcs ...onestep.Source) *onestep.Archive {
	t.Helper()
	a, err := onestep.OpenSources(srcs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() }) //nolint:errcheck // read-only
	return a
}

func allWhole(t *testing.T, a *onestep.Archive, files []test1step.File) {
	t.Helper()
	for _, want := range files {
		f, ok := a.Find(want.Path())
		if !ok {
			t.Errorf("%s is not listed", want.Path())
			continue
		}
		got, problems, err := readAll(t, a, f)
		if err != nil || len(problems) > 0 || !bytes.Equal(got, want.Data) {
			t.Errorf("%s: %d of %d bytes came back (%v, %v)", want.Path(), len(got), len(want.Data), err, problems)
		}
	}
}

func catalogOffset(raw []byte) int64 { return int64(binary.LittleEndian.Uint32(raw[0x1c:])) }

func TestALostCatalogDirectorySector(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	raw := test1step.Build(test1step.Options{Compress: true, Files: files})[0]
	a := openSources(t, source(t, "disk1", raw, catalogOffset(raw)))
	// The last file's data ends in the sector the catalog begins in.
	allWhole(t, a, files[:len(files)-1])
	if kinds(a.Diagnostics())[onestep.DiagDirectoryUnreadable] == 0 {
		t.Error("the lost directory was not reported")
	}
}

func TestALostHeader(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	for _, compress := range []bool{false, true} {
		disks := test1step.Build(test1step.Options{Compress: compress, Files: files, Disks: 3})
		for _, lost := range [][]int{{0}, {1}, {2}, {0, 2}, {0, 1, 2}} {
			if !compress && len(lost) == 3 {
				continue // nothing then tells the disks apart
			}
			var srcs []onestep.Source
			for i, raw := range disks {
				if slices.Contains(lost, i) {
					srcs = append(srcs, source(t, "disk", raw, 0))
				} else {
					srcs = append(srcs, source(t, "disk", raw))
				}
			}
			slices.Reverse(srcs)
			a := openSources(t, srcs...)
			allWhole(t, a, files)
			for i, d := range a.Disks() {
				if d.Header.Disk != i+1 || d.HeaderLost != slices.Contains(lost, i) {
					t.Errorf("lost %v: place %d holds disk %d, header lost %v", lost, i+1, d.Header.Disk, d.HeaderLost)
				}
			}
			if kinds(a.Diagnostics())[onestep.DiagHeaderLost] != len(lost) {
				t.Errorf("lost %v: the damaged headers were not all reported", lost)
			}
		}
	}
}

// A disk that cannot be the missing one is not used in its place.
func TestALostHeaderOfAnotherBackup(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	set := test1step.Build(test1step.Options{Compress: true, Files: files, Disks: 2})
	other := test1step.Build(test1step.Options{Compress: true, Disks: 2, Files: []test1step.File{
		{Name: "OTHER.TXT", Data: bytes.Repeat([]byte("other data "), 30000)},
	}})
	a := openSources(t, source(t, "other", other[0], 0), source(t, "disk2", set[1]))
	for _, f := range a.Files() {
		for _, c := range f.Chunks {
			if c.Disk == 1 && !c.Empty() && f.Recoverable() {
				t.Errorf("%s is said to be recoverable from another backup's disk", f.Path)
			}
		}
	}
	if kinds(a.Diagnostics())[onestep.DiagDiskMissing] == 0 {
		t.Error("disk 1 was not reported missing")
	}
}

func TestAWrongCatalogOffset(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	raw := test1step.Build(test1step.Options{Compress: true, Files: files})[0]
	for _, off := range []uint32{math.MaxUint32, uint32(catalogOffset(raw)) + 4096, 600} { //nolint:gosec // a small image
		b := bytes.Clone(raw)
		binary.LittleEndian.PutUint32(b[0x1c:], off)
		allWhole(t, openSources(t, source(t, "disk1", b)), files)
	}
}

func TestAFileWithNoRowIsRestoredUnderAMadeUpName(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	var serial string
	raw := test1step.Build(test1step.Options{Compress: true, Files: files, EditFiles: func(rows [][]string) [][]string {
		i := slices.IndexFunc(rows, func(r []string) bool { return strings.TrimSpace(r[len(r)-1]) == "BIG.BIN" })
		serial = strings.TrimSpace(rows[i][0])
		return slices.Delete(rows, i, i+1)
	}})[0]
	a := openSources(t, source(t, "disk1", raw))
	i := slices.IndexFunc(a.Files(), func(f onestep.File) bool { return f.NameLost })
	if i < 0 {
		t.Fatal("the file is not listed")
	}
	f := &a.Files()[i]
	if !strings.HasPrefix(f.Path, "file-") || !strings.Contains(f.Path, serial) {
		t.Errorf("it is named %q", f.Path)
	}
	got, problems, err := readAll(t, a, f)
	if err != nil || len(problems) > 0 || !bytes.Equal(got, fileData(files, "BIG.BIN")) {
		t.Errorf("%d bytes came back (%v, %v)", len(got), err, problems)
	}
	if kinds(a.Diagnostics())[onestep.DiagTableDamaged] == 0 {
		t.Error("the missing row was not reported")
	}
}

func TestABadSectorInAStoredChunk(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	raw := test1step.Build(test1step.Options{Files: files})[0]
	f := fileNamed(t, openSources(t, source(t, "disk1", raw)), "BIG.BIN")
	at := f.Chunks[1].Offset + 20000
	a := openSources(t, source(t, "disk1", raw, at, at+4096))
	got, res := fillFile(t, a, fileNamed(t, a, "BIG.BIN"))
	want := bytes.Clone(fileData(files, "BIG.BIN"))
	if len(res.Gaps) != 2 || res.Gaps[0].Length != 512 || res.Gaps[1].Length != 512 {
		t.Fatalf("two bad sectors cost %v", res.Gaps)
	}
	for _, g := range res.Gaps {
		clear(want[g.FileOffset : g.FileOffset+g.Length])
	}
	if !bytes.Equal(got, want) {
		t.Error("bytes outside the holes are wrong")
	}
}

func TestAChunkDoesNotReadTheCatalog(t *testing.T) {
	t.Parallel()
	files := []test1step.File{{Name: "ONLY.TXT", Data: bytes.Repeat([]byte("x"), 1000)}}
	raw := test1step.Build(test1step.Options{
		Files: files,
		EditChunks: func(rows [][]string) [][]string {
			rows[0][3], rows[0][4] = "3000", "3000" // ORGSIZE and COMPSIZE
			return rows
		},
		EditFiles: func(rows [][]string) [][]string {
			rows[0][6] = "3000" // SIZE_LO
			return rows
		},
	})[0]
	a := openSources(t, source(t, "disk1", raw))
	got, err := io.ReadAll(a.OpenFile(fileNamed(t, a, "ONLY.TXT")))
	if !bytes.Equal(got, files[0].Data) || err == nil {
		t.Errorf("%d bytes came back with error %v; want the 1000 before the catalog and an error", len(got), err)
	}
}

func TestAFileWithNoChunksIsNotEmpty(t *testing.T) {
	t.Parallel()
	raw := test1step.Build(test1step.Options{EditChunks: func(rows [][]string) [][]string {
		return slices.Delete(rows, attribChunk-1, attribChunk)
	}})[0]
	a := openSources(t, source(t, "disk1", raw))
	if n, err := io.Copy(io.Discard, a.OpenFile(fileNamed(t, a, "ATTRIB.EXE"))); err == nil {
		t.Errorf("%d bytes came back as the whole file", n)
	}
}

func TestSurplusChunkIsReportedOnce(t *testing.T) {
	t.Parallel()
	raw := test1step.Build(test1step.Options{EditFiles: func(rows [][]string) [][]string {
		for _, r := range rows {
			if strings.TrimSpace(r[len(r)-1]) == "BIG.BIN" {
				r[6] = "70000"
			}
		}
		return rows
	}})[0]
	a := openSources(t, source(t, "disk1", raw))
	r := a.OpenFile(fileNamed(t, a, "BIG.BIN"))
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := r.Read(make([]byte, 10)); !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	}
	if len(r.Errors()) != 1 {
		t.Errorf("reported %d times: %v", len(r.Errors()), r.Errors())
	}
}

func TestADateOutOfRangeIsUnset(t *testing.T) {
	t.Parallel()
	raw := test1step.Build(test1step.Options{})[0]
	binary.LittleEndian.PutUint64(raw[0x0c:], math.Float64bits(200000))
	path := t.TempDir() + "/disk"
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := onestep.ReadHeader(path)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Created.Equal(time.Time{}) {
		t.Errorf("read as %s", h.Created)
	}
}

func TestASerialFarOutOfRangeDoesNotStall(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	raw := test1step.Build(test1step.Options{Files: files, EditChunks: func(rows [][]string) [][]string {
		extra := slices.Clone(rows[0])
		extra[0], extra[1] = "999999999999", "77"
		return append(rows, extra)
	}, EditSessions: func(rows [][]string) [][]string {
		rows[0][2] = "999999999999" // SESSTO
		return rows
	}})[0]
	start := time.Now()
	allWhole(t, openSources(t, source(t, "disk1", raw)), files)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}
