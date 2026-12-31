package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testfat"
	"samuelks.com/datarescue/internal/testfixture"
)

// A volume can hold a file with the image's own name, and -o defaults to the
// current directory, which is often where the image is.
func TestExtractNeverOverwritesTheImage(t *testing.T) {
	o := testfat.Options{Files: []testfat.File{{Name: "DISK.IMG", Size: 50}, {Name: "OTHER", Size: 100}}}
	built := testfat.Build(o).Data
	img := filepath.Join(t.TempDir(), "DISK.IMG")
	if err := os.WriteFile(img, built, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(img)
	if code := run("extract", "-f", "-o", dir, img); code != subcmd.ExitFailure {
		t.Errorf("extract over the image = %d; want ExitFailure", code)
	}
	if code := run("extract", "-f", "-format", "zip", "-o", img, img); code != subcmd.ExitUsage {
		t.Errorf("an archive over the image = %d; want ExitUsage", code)
	}
	if got, _ := os.ReadFile(img); !bytes.Equal(got, built) {
		t.Fatalf("the image was overwritten; it is now %d bytes", len(got))
	}
	if _, err := os.Stat(filepath.Join(dir, "OTHER")); err != nil {
		t.Errorf("the rest of the volume was not extracted: %v", err)
	}
}

// Extracting again from a better rescue must not leave the old map beside a
// file that is now whole.
func TestReextractRemovesTheStaleMap(t *testing.T) {
	o := testfat.Options{Files: []testfat.File{{Name: "FOO", Size: 5000}}}
	img, _ := mappedImage(t, o, testfat.Build(o).Find("FOO").Offset, 512)
	out := t.TempDir()
	if code := run("extract", "-o", out, img); code != subcmd.ExitDegraded {
		t.Fatalf("extract = %d; want ExitDegraded", code)
	}
	if code := run("extract", "-no-map", "-f", "-o", out, img); code != subcmd.ExitOK {
		t.Fatalf("second extract = %d; want ExitOK", code)
	}
	if _, err := os.Stat(filepath.Join(out, "FOO.map")); err == nil {
		t.Error("the first run's map is still beside the whole file")
	}
}

// Whatever order the two come in, a volume's own FOO.MAP and the map made for
// FOO must not replace each other.
func TestMapAndRecoveredFileWithOneName(t *testing.T) {
	for _, files := range [][]testfat.File{
		{{Name: "FOO", Size: 5000}, {Name: "FOO.MAP", Size: 100}},
		{{Name: "FOO.MAP", Size: 100}, {Name: "FOO", Size: 5000}},
	} {
		o := testfat.Options{Files: files}
		img, _ := mappedImage(t, o, testfat.Build(o).Find("FOO").Offset, 512)
		out := t.TempDir()
		run("extract", "-f", "-o", out, img)

		var maps int
		entries, err := os.ReadDir(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			b, err := os.ReadFile(filepath.Join(out, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(string(b), "# Mapfile.") {
				maps++
			}
		}
		if maps != 1 {
			t.Errorf("order %v: %d maps for FOO; its zeros need exactly one", files, maps)
		}
	}
}

// A file read by assuming its clusters are contiguous may hold another file's
// data, so it is never reported as recovered.
func TestContiguousReadIsNotReportedAsSound(t *testing.T) {
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: "FOO", Size: 5000}}})
	foo := im.Find("FOO")
	// Free the second cluster of the chain in both copies of the FAT.
	reserved := int(binary.LittleEndian.Uint16(im.Data[14:]))
	perFAT := int(binary.LittleEndian.Uint16(im.Data[22:]))
	for c := range 2 {
		at := (reserved+c*perFAT)*testfat.SectorSize + int(foo.Cluster+1)*2
		binary.LittleEndian.PutUint16(im.Data[at:], 0)
	}
	img := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(img, im.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if code := run("extract", "-contiguous", "-o", out, img); code != subcmd.ExitDegraded {
		t.Errorf("extract -contiguous = %d; want ExitDegraded", code)
	}
	got, err := os.ReadFile(filepath.Join(out, "FOO"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, testfat.Content("FOO", 5000)) {
		t.Error("the guess did not deliver the file's clusters")
	}
}

// A floppy sector that fails its CRC becomes a recorded hole, never data that
// passes for good, whichever sector of a read it is.
func TestFloppyCRCErrorIsRecorded(t *testing.T) {
	const name = "TEST2.PCX"
	sound := testfixture.Bytes(t, "../../img86f/testdata/floppyout.86f.gz")
	extract := func(data []byte) (got []byte, mapped bool) {
		t.Helper()
		img := filepath.Join(t.TempDir(), "disk.86f")
		if err := os.WriteFile(img, data, 0o600); err != nil {
			t.Fatal(err)
		}
		out := t.TempDir()
		run("extract", "-o", out, img, name)
		got, _ = os.ReadFile(filepath.Join(out, name)) //nolint:errcheck // a file that was not recovered is not wrong data
		_, err := os.Stat(filepath.Join(out, name+".map"))
		return got, err == nil
	}
	want, _ := extract(sound)
	if len(want) == 0 {
		t.Fatalf("%s did not extract from the sound image", name)
	}
	var damaged int
	const start, step, tries = 76_000, 1009, 30 // the tracks holding the file
	for i := range tries {
		data := bytes.Clone(sound)
		data[start+i*step] ^= 0x10
		got, mapped := extract(data)
		if mapped {
			damaged++
		} else if len(got) == len(want) && !bytes.Equal(got, want) {
			t.Fatalf("a flipped bit at %d gave wrong data with nothing recorded", start+i*step)
		}
	}
	if damaged == 0 {
		t.Error("no flipped bit landed in the file, so nothing was tested")
	}
}
