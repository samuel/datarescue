package main

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/apm"
	"samuelks.com/datarescue/hfs"
	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testapm"
	"samuelks.com/datarescue/internal/testcd"
	"samuelks.com/datarescue/internal/testiso"
	"samuelks.com/datarescue/internal/testout"
	"samuelks.com/datarescue/iso"
)

// extractAll returns what an extract wrote, by path.
func extractAll(t *testing.T, want int, args ...string) map[string]string {
	t.Helper()
	dir := t.TempDir()
	if code := run("extract", append([]string{"-o", dir}, args...)...); code != want {
		t.Fatalf("extract %v = %d; want %d", args, code, want)
	}
	files := map[string]string{}
	root := os.DirFS(dir)
	err := fs.WalkDir(root, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(root, path)
		files[path] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// The Mac side of a hybrid disc is the same whether its image holds whole
// sectors or only their data.
func TestHFSInRawSectors(t *testing.T) {
	img := testapm.Hybrid(testiso.Build(), hfsVolume(t))
	want := extractAll(t, subcmd.ExitOK, "-fs", "hfs", saveImage(t, img))
	if len(want) == 0 {
		t.Fatal("the cooked image gave no files")
	}
	mode2 := testcd.Mode2Form1(img, 0)
	var short []byte
	for s := range slices.Chunk(mode2, iso.RawSectorSize) {
		short = append(short, s[16:]...)
	}
	for name, raw := range map[string][]byte{"mode 1": testcd.MODE1(img, 0), "mode 2": mode2, "2336": short} {
		path := saveImage(t, raw)
		if got := extractAll(t, subcmd.ExitOK, "-fs", "hfs", path); !maps.Equal(got, want) {
			t.Errorf("%s: %d files differ from the cooked image's %d", name, len(got), len(want))
		}
		expectAt(t, path, "Also holds:  Apple HFS", "ISO 9660", subcmd.ExitOK)
		expectAt(t, path, "Also holds:  ISO 9660", "HFS", subcmd.ExitOK, "-fs", "hfs")
	}
	// Nothing but the HFS volume.
	expectAt(t, saveImage(t, testcd.MODE1(hfsVolume(t), 0)), "offset 0", "HFS", subcmd.ExitOK)
}

func TestHFSInRawSectorsHonorsTheMap(t *testing.T) {
	img := testapm.Hybrid(testiso.Build(), hfsVolume(t))
	m, err := apm.ReadMap(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(m.Entries, func(e apm.Entry) bool { return apm.IsHFS(e.TypeName()) })
	base := m.Entries[i].Offset()
	v, err := hfs.Open(bytes.NewReader(img), base, m.Entries[i].Size())
	if err != nil {
		t.Fatal(err)
	}
	entries, _, err := v.List()
	if err != nil {
		t.Fatal(err)
	}
	i = slices.IndexFunc(entries, func(e hfs.Entry) bool { return e.DataSize >= 1024 })
	if i < 0 {
		t.Fatal("the fixture has no file of two sectors")
	}
	file := entries[i]
	ranges, err := v.ForkRanges(file.DataFork())
	if err != nil {
		t.Fatal(err)
	}
	geoms, err := iso.Geometries(iso.RawSectorSize)
	if err != nil {
		t.Fatal(err)
	}
	hole := iso.UserData{Geometry: geoms[0]}.Offset(ranges[0].ImageOffset)

	// A hole in a sector's error correction costs nothing.
	raw := testcd.MODE1(img, 0)
	trailer := (hole/iso.RawSectorSize+1)*iso.RawSectorSize - 100
	path := saveImage(t, raw)
	writeHoleMap(t, path, int64(len(raw)), trailer, 100)
	want := extractAll(t, subcmd.ExitOK, "-fs", "hfs", path)

	path = saveImage(t, raw)
	writeHoleMap(t, path, int64(len(raw)), hole, 512)
	out := testout.CaptureStdout(t, func() { run("ls", "-fs", "hfs", path) })
	if !strings.Contains(out, "512 bytes") {
		t.Errorf("ls does not say what the file lost:\n%s", out)
	}
	got := extractAll(t, subcmd.ExitDegraded, "-fs", "hfs", path)
	var mapped int
	for name, data := range want {
		if got[name] == data {
			continue
		}
		mapped++
		if got[name+".map"] == "" || got[name] != strings.Repeat("\x00", 512)+data[512:] {
			t.Errorf("%s is not its data with the first 512 bytes zeroed and a map beside it", name)
		}
	}
	if mapped != 1 {
		t.Errorf("%d files were affected; want 1", mapped)
	}
}
