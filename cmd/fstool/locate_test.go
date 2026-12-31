package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testapm"
	"samuelks.com/datarescue/internal/testfat"
	"samuelks.com/datarescue/internal/testfixture"
	"samuelks.com/datarescue/internal/testiso"
	"samuelks.com/datarescue/internal/testout"
)

const sector = 512

type mbrPart struct {
	kind   byte
	lba, n uint32
}

func putMBR(dst []byte, parts ...mbrPart) {
	for i, p := range parts {
		e := dst[446+16*i:]
		e[4] = p.kind
		binary.LittleEndian.PutUint32(e[8:], p.lba)
		binary.LittleEndian.PutUint32(e[12:], p.n)
	}
	dst[510], dst[511] = 0x55, 0xAA
}

func saveImage(t *testing.T, img []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(path, img, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// expectAt checks that the image opens as the given format at the given place,
// and what verify makes of it.
func expectAt(t *testing.T, path, located, format string, verify int, flags ...string) {
	t.Helper()
	var code int
	out := testout.CaptureStdout(t, func() { code = run("info", append(flags, path)...) })
	if code != subcmd.ExitOK {
		t.Fatalf("info = %d; want it to open", code)
	}
	if !strings.Contains(out, located) || !strings.Contains(out, format) {
		t.Errorf("want %s at %q; got:\n%s", format, located, out)
	}
	testout.CaptureStdout(t, func() { code = run("verify", append(flags, path)...) })
	if code != verify {
		t.Errorf("verify = %d; want %d", code, verify)
	}
}

func extBackupImage(t *testing.T) []byte {
	t.Helper()
	return testfixture.Bytes(t, filepath.Join("..", "..", "extfs", "testdata", "backup.img.gz"))
}

func fat32Image(t *testing.T) []byte {
	t.Helper()
	return testfixture.Bytes(t, filepath.Join("..", "..", "fat", "testdata", "fat32-empty.img.gz"))
}

func smallFAT() []byte {
	return testfat.Build(testfat.Options{Files: []testfat.File{{Name: "HELLO.TXT", Size: 12}}}).Data
}

func hfsVolume(t *testing.T) []byte {
	t.Helper()
	return testfixture.Bytes(t, filepath.Join("..", "..", "hfs", "testdata", "disk.img.gz"))
}

// Each format opens from the second copy of its header, whether a map says the
// first is lost or it is only zeros.
func TestOpensFromTheSpareHeader(t *testing.T) {
	for _, tc := range []struct {
		name, format string
		img          []byte
		off, n       int64
	}{
		{"ext", "ext", extBackupImage(t), 1024, 1024},
		{"hfs", "HFS", hfsVolume(t), 1024, 512},
		{"fat32", "FAT32", fat32Image(t), 0, 512},
	} {
		zeroed := saveImage(t, tc.img)
		lose(t, zeroed, tc.off, tc.n)
		expectAt(t, zeroed, "offset 0", tc.format, subcmd.ExitDegraded)

		mapped := saveImage(t, tc.img)
		writeHoleMap(t, mapped, int64(len(tc.img)), tc.off, tc.n)
		expectAt(t, mapped, "offset 0", tc.format, subcmd.ExitDegraded)
		expectAt(t, mapped, "offset 0", tc.format, subcmd.ExitDegraded, "-fs", tc.name[:3])
	}
}

// The first partition's superblock is where a volume at offset 0 would keep its
// first backup.
func TestExtPartitionIsNotTakenForAVolumeAtOffsetZero(t *testing.T) {
	const lba = 8 << 20 / sector
	vol := extBackupImage(t)
	img := make([]byte, lba*sector+len(vol))
	putMBR(img, mbrPart{0x83, lba, uint32(len(vol) / sector)})
	copy(img[lba*sector:], vol)
	expectAt(t, saveImage(t, img), "partition 1", "ext", subcmd.ExitOK)

	clear(img[lba*sector+1024 : lba*sector+2048])
	expectAt(t, saveImage(t, img), "partition 1", "ext", subcmd.ExitDegraded)
}

// A backup copy outlives the filesystem it belonged to.
func TestAPrimaryHeaderWinsOverASpareOne(t *testing.T) {
	img := extBackupImage(t)
	// The new volume has written its first 4 MiB, short of the old backup.
	copy(img[:4<<20], smallFAT())
	expectAt(t, saveImage(t, img), "offset 0", "FAT16", subcmd.ExitOK)

	// The old volume is still whole here, and the partition is what the disk
	// holds now.
	img = extBackupImage(t)
	clear(img[1024:2048])
	const lba = 16400 // just past the old volume's backup
	img = append(img[:lba*sector], smallFAT()...)
	putMBR(img, mbrPart{0x06, lba, uint32(len(img)/sector - lba)})
	expectAt(t, saveImage(t, img), "partition 1", "FAT16", subcmd.ExitOK)
}

// A partition at the end of the disk has its spare block where a volume filling
// the disk would.
func TestHFSSpareInTheLastPartition(t *testing.T) {
	img, placed := testapm.Build(testapm.Options{}, testapm.Partition{Name: "disk", Type: "Apple_HFS", Data: hfsVolume(t)})
	at := placed[len(placed)-1].Offset
	clear(img[at+1024 : at+1536])
	expectAt(t, saveImage(t, img), "Apple partition 2", "HFS", subcmd.ExitDegraded)
}

// A driver that cannot decide must not stop the ones after it.
func TestExplicitOffsetTriesEveryDriver(t *testing.T) {
	img := smallFAT()
	path := saveImage(t, img)
	// Where an ISO 9660 volume descriptor would be, and part of the FAT is.
	writeHoleMap(t, path, int64(len(img)), 16*2048, 2048)
	expectAt(t, path, "offset 0", "FAT16", subcmd.ExitDegraded, "-offset", "0")
}

func TestLostExtendedBootRecordLeavesThePrimaries(t *testing.T) {
	const lba = 64
	vol := smallFAT()
	img := make([]byte, lba*sector+len(vol)+64*sector)
	end := uint32(lba + len(vol)/sector)
	putMBR(img, mbrPart{0x05, end, 32}, mbrPart{0x06, lba, uint32(len(vol) / sector)})
	copy(img[lba*sector:], vol)
	path := saveImage(t, img)
	expectAt(t, path, "partition 2", "FAT16", subcmd.ExitDegraded)
	expectAt(t, path, "partition 2", "FAT16", subcmd.ExitDegraded, "-partition", "2")
}

func TestLostAppleMapBlocks(t *testing.T) {
	img, _ := testapm.Build(testapm.Options{},
		testapm.Partition{Name: "disk", Type: "Apple_HFS", Data: hfsVolume(t)},
		testapm.Partition{Type: "Apple_Free", Blocks: 8})
	for _, hole := range [][2]int64{{0, 512}, {512, 512}, {0, 1024}} {
		path := saveImage(t, img)
		writeHoleMap(t, path, int64(len(img)), hole[0], hole[1])
		expectAt(t, path, "Apple partition 2", "HFS", subcmd.ExitDegraded)
	}
}

func TestISOOpensFromItsJolietDescriptor(t *testing.T) {
	img := testfixture.Bytes(t, filepath.Join("..", "..", "iso", "testdata", "hdiutil-hybrid.iso.gz"))
	path := saveImage(t, img)
	writeHoleMap(t, path, int64(len(img)), 16*2048, 2048)
	expectAt(t, path, "offset 0", "Joliet", subcmd.ExitDegraded)
}

// A hybrid disc opens as one filesystem, and info names the others with the
// flags that open them.
func TestInfoListsEveryFilesystem(t *testing.T) {
	path := saveImage(t, testapm.Hybrid(testiso.Build(), hfsVolume(t)))
	info := func(flags ...string) string {
		t.Helper()
		var code int
		out := testout.CaptureStdout(t, func() { code = run("info", append(flags, path)...) })
		if code != subcmd.ExitOK {
			t.Fatalf("info %v = %d", flags, code)
		}
		return out
	}
	if out := info(); !strings.Contains(out, "Filesystem:  ISO 9660") || !strings.Contains(out, "; use -fs hfs\n") {
		t.Errorf("the HFS volume is not named:\n%s", out)
	}
	if out := info("-fs", "hfs"); !strings.Contains(out, "Located:     Apple partition") || !strings.Contains(out, "; use -fs iso\n") {
		t.Errorf("the ISO 9660 volume is not named:\n%s", out)
	}
	if out := info("-offset", "0"); !strings.Contains(out, "; use -fs hfs\n") {
		t.Errorf("the HFS volume is not named:\n%s", out)
	}

	if out := testout.CaptureStdout(t, func() { run("info", saveImage(t, hfsVolume(t))) }); strings.Contains(out, "Also holds") {
		t.Errorf("a plain volume is said to hold another:\n%s", out)
	}
}

// Two volumes of one format are told apart by their partitions.
func TestInfoNamesTheSecondPartition(t *testing.T) {
	fat := smallFAT()
	n := uint32(len(fat) / sector)
	img := make([]byte, sector)
	putMBR(img, mbrPart{6, 1, n}, mbrPart{6, 1 + n, n})
	path := saveImage(t, slices.Concat(img, fat, fat))
	out := testout.CaptureStdout(t, func() { run("info", path) })
	if strings.Count(out, "Also holds") != 1 || !strings.Contains(out, "; use -fs fat -partition 2\n") {
		t.Errorf("the second partition is not named:\n%s", out)
	}
	expectAt(t, path, "partition 2", "FAT", subcmd.ExitOK, "-fs", "fat", "-partition", "2")
}
