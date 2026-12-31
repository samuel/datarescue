package cuebin

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"samuelks.com/datarescue/cdrom"
	"samuelks.com/datarescue/internal/testapm"
	"samuelks.com/datarescue/internal/testfixture"
	"samuelks.com/datarescue/internal/testiso"
)

// One damaged header is one bad address, wherever in the track it is.
func TestOneBadHeaderIsOneBadAddress(t *testing.T) {
	t.Parallel()
	path, tracks := buildDisc(t, []string{"MODE1/2352", "MODE2/2352"}, 6)
	sound, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, lba := range []int{0, 1, 5, 6, 7, 11} {
		bin := bytes.Clone(sound)
		bin[lba*cdrom.RawSectorSize+13] ^= 0x11
		vr, err := VerifyBIN(openSource(t, writeBin(t, bin), ""), tracks)
		if err != nil {
			t.Fatal(err)
		}
		if vr.BadMSF != 1 || !vr.Sectors[lba].BadMSF {
			t.Errorf("sector %d damaged: BadMSF = %d, on that sector %v; want just it", lba, vr.BadMSF, vr.Sectors[lba].BadMSF)
		}
	}
}

// A BIN cut short on a sector boundary has nothing wrong with the sectors it
// holds, so only the filesystem can say that files are missing.
func TestFilesPastTheEndOfTheBINAreMissing(t *testing.T) {
	t.Parallel()
	img := testiso.Build()
	const cut = 2
	src := openSource(t, writeBin(t, img[:len(img)-cut*testiso.SectorSize]), "")
	vr, err := VerifyBIN(src, isoTracks)
	if err != nil {
		t.Fatal(err)
	}
	for _, deep := range []bool{false, true} {
		fsr := checkFilesystem(t, src, isoTracks, vr)
		if deep {
			DeepVerifyFiles(src, isoTracks, fsr)
		}
		if fsr.MissingSectors != cut || fsr.AffectedFiles == 0 || len(fsr.Issues) == 0 {
			t.Errorf("deep %v: missing %d, affected %d, issues %v", deep, fsr.MissingSectors, fsr.AffectedFiles, fsr.Issues)
		}
	}
}

// The driver and map partitions every Apple disc carries are not damage.
func TestSoundAppleDiscHasNoIssues(t *testing.T) {
	t.Parallel()
	vol := testfixture.Bytes(t, filepath.Join("..", "hfs", "testdata", "disk.img.gz"))
	img, _ := testapm.Build(testapm.Options{},
		testapm.Partition{Name: "driver", Type: "Apple_Driver43", Data: make([]byte, 4096)},
		testapm.Partition{Name: "disc", Type: "Apple_HFS", Data: vol})
	if n := len(img) % testiso.SectorSize; n != 0 {
		img = append(img, make([]byte, testiso.SectorSize-n)...)
	}
	src := openSource(t, writeBin(t, img), "")
	vr, err := VerifyBIN(src, isoTracks)
	if err != nil {
		t.Fatal(err)
	}
	fsr := checkFilesystem(t, src, isoTracks, vr)
	if fsr.Type != FSHFS || len(fsr.Files) == 0 {
		t.Fatalf("found %s with %d files", fsr.Type, len(fsr.Files))
	}
	if len(fsr.Issues) != 0 || len(fsr.Notes) == 0 || fsr.MissingSectors != 0 {
		t.Errorf("issues %v, notes %v, missing %d", fsr.Issues, fsr.Notes, fsr.MissingSectors)
	}

	fsr = checkFilesystem(t, openSource(t, writeBin(t, img[:len(img)/2/2048*2048]), ""), isoTracks,
		&VerifyResult{TotalSectors: int64(len(img) / 2 / 2048), Sectors: make([]SectorState, len(img)/2/2048)})
	if fsr.MissingSectors == 0 {
		t.Error("half of the disc is gone and nothing is missing")
	}
}

// The partition map starts at block 1, so losing sector 0's first block does not
// lose the volume.
func TestAppleDiscWithoutItsFirstBlock(t *testing.T) {
	t.Parallel()
	vol := testfixture.Bytes(t, filepath.Join("..", "hfs", "testdata", "disk.img.gz"))
	img, _ := testapm.Build(testapm.Options{}, testapm.Partition{Name: "disc", Type: "Apple_HFS", Data: vol})
	if n := len(img) % testiso.SectorSize; n != 0 {
		img = append(img, make([]byte, testiso.SectorSize-n)...)
	}
	mapText := testapm.DamageRange(img, [2]int{0, 512})
	fsr := checkFilesystem(t, openSource(t, writeBin(t, img), mapText), isoTracks, nil)
	if fsr.Type != FSHFS || len(fsr.Files) == 0 || len(fsr.Issues) == 0 {
		t.Errorf("found %s with %d files and issues %v", fsr.Type, len(fsr.Files), fsr.Issues)
	}
}

// A hybrid disc is checked through every filesystem it holds.
func TestCheckFilesystemsOnAHybridDisc(t *testing.T) {
	t.Parallel()
	vol := testfixture.Bytes(t, filepath.Join("..", "hfs", "testdata", "disk.img.gz"))
	img := testapm.Hybrid(testiso.Build(), vol)
	all := CheckFilesystems(openSource(t, writeBin(t, img), ""), isoTracks, nil)
	if len(all) != 2 || all[0].Type != FSISO9660 || all[1].Type != FSHFS {
		t.Fatalf("found %v", all)
	}
	for _, res := range all {
		if len(res.Files) == 0 || len(res.Issues) != 0 {
			t.Errorf("%s: %d files, issues %v", res.Type, len(res.Files), res.Issues)
		}
	}
}

func TestCheckFilesystemsOnABridgeDisc(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, filepath.Join("..", "udf", "testdata", "bridge.img.gz"))
	src := openSource(t, writeBin(t, img), "")
	vr, err := VerifyBIN(src, isoTracks)
	if err != nil {
		t.Fatal(err)
	}
	all := CheckFilesystems(src, isoTracks, vr)
	if len(all) != 2 || all[0].Type != FSUDF || all[1].Type != FSISO9660 {
		t.Fatalf("found %d filesystems, the first %s", len(all), all[0].Type)
	}
	if len(all[0].Files) == 0 || len(all[0].Files) != len(all[1].Files) {
		t.Errorf("%d files through UDF and %d through ISO 9660", len(all[0].Files), len(all[1].Files))
	}
	for _, res := range all {
		if len(res.Issues) != 0 || res.MissingSectors != 0 {
			t.Errorf("%s: issues %v, %d missing", res.Type, res.Issues, res.MissingSectors)
		}
	}
}
