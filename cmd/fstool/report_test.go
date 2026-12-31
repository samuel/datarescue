package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"samuelks.com/datarescue/hfs"
	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testapm"
	"samuelks.com/datarescue/internal/testout"
)

// lose overwrites a range of an image with zeros.
func lose(t *testing.T, path string, off, n int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(make([]byte, n), off); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// A volume that opened from a spare copy of its header is damaged, however well
// everything else reads.
func TestOpeningFromASpareHeaderIsAFinding(t *testing.T) {
	path := hfsImage(t)
	// The master directory block is 1024 bytes in.
	lose(t, path, 1024, 512)
	if got := run("verify", "-fs", "hfs", "-offset", "0", path); got != subcmd.ExitDegraded {
		t.Errorf("verify = %d; want %d", got, subcmd.ExitDegraded)
	}
	if got := run("extract", "-fs", "hfs", "-offset", "0", "-o", t.TempDir(), path); got != subcmd.ExitDegraded {
		t.Errorf("extract = %d; want %d", got, subcmd.ExitDegraded)
	}
}

func TestCatOfAnAbsentPathFailsForEveryFormat(t *testing.T) {
	for _, image := range []func(*testing.T) string{fatImage, isoImage, extImage, hfsImage} {
		path := image(t)
		if got := run("cat", path, "NOPE"); got != subcmd.ExitFailure {
			t.Errorf("cat %s NOPE = %d; want %d", filepath.Base(path), got, subcmd.ExitFailure)
		}
	}
}

// A file under a directory that would not read may exist, so asking for it is
// not a mistake.
func TestPathUnderALostFATDirectoryIsDamage(t *testing.T) {
	_, img := mappedImage(t, withSubdir(), 0, 0)
	dir := img.FindDir(subDir)
	path, _ := mappedImage(t, withSubdir(), dir.Offset, 512)
	for _, cmd := range [][]string{{"cat"}, {"extract", "-o", t.TempDir()}} {
		if got := run(cmd[0], append(cmd[1:], path, subDir+"/NOPE.TXT")...); got != subcmd.ExitDegraded {
			t.Errorf("%s = %d; want %d", cmd[0], got, subcmd.ExitDegraded)
		}
	}
}

func TestVerifyReadsResourceForks(t *testing.T) {
	path := hfsImage(t)
	img, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	size := int64(len(img))
	vol, err := hfs.Open(bytes.NewReader(img), 0, size)
	if err != nil {
		t.Fatal(err)
	}
	entries, _, err := vol.List()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(entries, func(e hfs.Entry) bool { return e.RsrcSize > 0 })
	if i < 0 {
		t.Fatal("the fixture has no resource fork")
	}
	ranges, err := vol.ForkRanges(entries[i].ResourceFork())
	if err != nil {
		t.Fatal(err)
	}
	writeHoleMap(t, path, size, ranges[0].ImageOffset, 512)
	out := testout.CaptureStdout(t, func() {
		if got := run("verify", path); got != subcmd.ExitDegraded {
			t.Errorf("verify = %d; want %d", got, subcmd.ExitDegraded)
		}
	})
	if !strings.Contains(out, entries[i].Name+" (resource fork): read stopped") {
		t.Errorf("verify does not name the damaged fork:\n%s", out)
	}
}

func TestBadFlagValuesAreUsageErrors(t *testing.T) {
	path := isoImage(t)
	for _, args := range [][]string{
		{"-fat-policy", "wrong"},
		{"-tz", "Nowhere/Atall"},
		{"-sector-size", "100"},
		{"-offset", "99999999999"},
		{"-fs", "iso", "-offset", "99999999999"},
	} {
		if got := run("ls", append(args, path)...); got != subcmd.ExitUsage {
			t.Errorf("%v = %d; want %d", args, got, subcmd.ExitUsage)
		}
	}
}

// A partition whose map entry was lost is on the disk, so asking for it is not
// a mistake, and what was lost is said and counted.
func TestALostPartitionMapEntry(t *testing.T) {
	vol, err := os.ReadFile(hfsImage(t))
	if err != nil {
		t.Fatal(err)
	}
	img, placed := testapm.Build(testapm.Options{},
		testapm.Partition{Name: "one", Type: "Apple_HFS", Data: vol},
		testapm.Partition{Name: "two", Type: "Apple_HFS", Data: vol})
	path := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(path, img, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run("verify", path); got != subcmd.ExitOK {
		t.Fatalf("verify of the sound disk = %d", got)
	}
	last := placed[len(placed)-1].Index
	writeHoleMap(t, path, int64(len(img)), int64(last)*512, 512)
	if got := run("ls", "-partition", strconv.Itoa(last), path); got != subcmd.ExitFailure {
		t.Errorf("ls of the lost partition = %d; want %d", got, subcmd.ExitFailure)
	}
	if got := run("ls", "-partition", "50", path); got != subcmd.ExitUsage {
		t.Errorf("ls of partition 50 = %d; want %d", got, subcmd.ExitUsage)
	}
	if got := run("verify", path); got != subcmd.ExitDegraded {
		t.Errorf("verify = %d; want %d", got, subcmd.ExitDegraded)
	}
}
