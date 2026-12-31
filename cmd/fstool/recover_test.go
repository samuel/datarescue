package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/datarescue/extfs"
	"samuelks.com/datarescue/fat"
	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testfat"
	"samuelks.com/datarescue/internal/testfixture"
	"samuelks.com/datarescue/internal/testout"
)

// A file whose chain breaks is written at its full length, with a map saying
// which part is missing.
func TestExtractFillsPastABrokenChain(t *testing.T) {
	const size = 3 * testfat.ClusterSize
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: "FOO", Size: size}}})
	fs, err := fat.Open(bytes.NewReader(im.Data), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range fs.FATTableOffsets {
		binary.LittleEndian.PutUint16(im.Data[off+int64(im.Find("FOO").Cluster)*2:], 0)
	}
	out := t.TempDir()
	if code := run("extract", "-o", out, saveImage(t, im.Data)); code != subcmd.ExitDegraded {
		t.Errorf("extract = %d; want ExitDegraded", code)
	}
	want := testfat.Content("FOO", size)
	clear(want[testfat.ClusterSize:])
	if got, err := os.ReadFile(filepath.Join(out, "FOO")); err != nil || !bytes.Equal(got, want) {
		t.Errorf("wrote %d bytes, %v; want the first cluster and zeros to %d", len(got), err, size)
	}
	if _, err := os.Stat(filepath.Join(out, "FOO.map")); err != nil {
		t.Errorf("no map records the zeros: %v", err)
	}
}

// With the root directory gone, extract -orphans recovers a whole subdirectory
// with its names, and each other file by its first cluster.
func TestExtractOrphansFAT(t *testing.T) {
	o := withSubdir()
	im := testfat.Build(o)
	fs, err := fat.Open(bytes.NewReader(im.Data), 0)
	if err != nil {
		t.Fatal(err)
	}
	clear(im.Data[fs.RootDirectoryOffset:][:testfat.SectorSize])
	img := saveImage(t, im.Data)

	out := t.TempDir()
	if code := run("extract", "-orphans", "-o", out, img); code != subcmd.ExitOK {
		t.Errorf("extract -orphans = %d; want ExitOK", code)
	}
	inner, err := filepath.Glob(filepath.Join(out, "cluster-*", "INNER.BIN"))
	if err != nil || len(inner) != 1 {
		t.Fatalf("INNER.BIN was written to %v, %v; want one place", inner, err)
	}
	if got, _ := os.ReadFile(inner[0]); !bytes.Equal(got, testfat.Content("INNER.BIN", 100)) {
		t.Error("INNER.BIN has the wrong contents")
	}
	files, err := filepath.Glob(filepath.Join(out, "cluster-*.bin"))
	if err != nil || len(files) != 1 {
		t.Fatalf("unnamed chains = %v, %v; want one", files, err)
	}
	if got, _ := os.ReadFile(files[0]); !bytes.HasPrefix(got, testfat.Content("TOP.TXT", 40)) {
		t.Error("the unnamed chain does not hold TOP.TXT's contents")
	}
}

func TestExtractOrphansExt(t *testing.T) {
	data := testfixture.Bytes(t, filepath.Join("..", "..", "extfs", "testdata", "disk.img.gz"))
	fs, err := extfs.Open(bytes.NewReader(data), 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := fs.ReadInode(extfs.RootInodeNum)
	if err != nil {
		t.Fatal(err)
	}
	clear(data[int(root.Block[0])*fs.BlockSize():][:fs.BlockSize()])
	img := saveImage(t, data)

	var code int
	listing := testout.CaptureStdout(t, func() { code = run("orphans", img) })
	if code != subcmd.ExitDegraded || strings.Count(listing, ".bin") != 2 {
		t.Errorf("orphans = %d and listed:\n%s\nwant ExitDegraded and two files", code, listing)
	}
	out := t.TempDir()
	run("extract", "-orphans", "-o", out, img)
	files, err := filepath.Glob(filepath.Join(out, "inode-*.bin"))
	if err != nil || len(files) != 2 {
		t.Errorf("wrote %v, %v; want the two files", files, err)
	}
}

func TestLsDeleted(t *testing.T) {
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: "GONE.TXT", Size: 12}, {Name: "HERE.TXT", Size: 12}}})
	fs, err := fat.Open(bytes.NewReader(im.Data), 0)
	if err != nil {
		t.Fatal(err)
	}
	im.Data[fs.RootDirectoryOffset] = fat.DeletedDirectoryEntryMarker
	img := saveImage(t, im.Data)
	for _, tc := range []struct {
		args []string
		want bool
	}{{[]string{"ls", img}, false}, {[]string{"ls", "-deleted", img}, true}} {
		got := testout.CaptureStdout(t, func() { run(tc.args[0], tc.args[1:]...) })
		if strings.Contains(got, "?ONE.TXT") != tc.want {
			t.Errorf("%v printed:\n%s\nwant the deleted file = %t", tc.args[:len(tc.args)-1], got, tc.want)
		}
	}
	// Its clusters are not known to be its own any more.
	out := t.TempDir()
	run("extract", "-deleted", "-o", out, img)
	if files, _ := os.ReadDir(out); len(files) != 1 {
		t.Errorf("extract -deleted wrote %v; want only the live file", files)
	}
}

func TestIsoNamesFlag(t *testing.T) {
	img := isoImage(t)
	var code int
	testout.CaptureStdout(t, func() { code = run("ls", "-names", "iso", img) })
	if code != subcmd.ExitOK {
		t.Errorf("-names iso = %d; want ExitOK", code)
	}
	for _, v := range []string{"joliet", "nonsense"} { // the disc has no Joliet names
		if code := run("ls", "-names", v, img); code != subcmd.ExitUsage {
			t.Errorf("-names %s = %d; want ExitUsage", v, code)
		}
	}
}
