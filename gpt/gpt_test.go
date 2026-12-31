package gpt

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"samuelks.com/datarescue/internal/testfixture"
	"samuelks.com/datarescue/internal/testgpt"
)

const linux = "0FC63DAF-8483-4772-8E79-3D69D8477DE4"

func build(sectorSize int) ([]byte, []int64) {
	parts := []testgpt.Partition{
		{Name: "EFI", Type: EFISystem, Data: make([]byte, 4096)},
		{Name: "root", Type: linux, Data: make([]byte, 8192)},
	}
	for range 4 {
		parts = append(parts, testgpt.Partition{Name: "more", Type: linux, Data: make([]byte, 4096)})
	}
	return testgpt.Build(sectorSize, parts...)
}

func read(t *testing.T, img []byte) *Table {
	t.Helper()
	tab, err := Read(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	return tab
}

func TestRead(t *testing.T) {
	t.Parallel()
	for _, ss := range []int{512, 4096} {
		img, offsets := build(ss)
		tab := read(t, img)
		if tab.SectorSize != ss || len(tab.Partitions) != 6 || len(tab.Issues) != 0 {
			t.Fatalf("%d: %+v", ss, tab)
		}
		p := tab.Partitions[1]
		if p.Index != 2 || p.Name != "root" || p.Offset != offsets[1] || p.Size != 8192 || p.Type.TypeName() != "Linux filesystem" {
			t.Errorf("%d: second partition = %+v", ss, p)
		}
	}
}

// The fixture was written by macOS.
func TestReadARealDisk(t *testing.T) {
	t.Parallel()
	tab := read(t, testfixture.Bytes(t, filepath.Join("testdata", "macos.img.gz")))
	if len(tab.Issues) != 0 || len(tab.Partitions) != 1 {
		t.Fatalf("%+v", tab)
	}
	if p := tab.Partitions[0]; p.Type.TypeName() != "Apple HFS+" || p.Name != "disk image" || p.Offset != 40*512 {
		t.Errorf("partition = %+v (%s)", p, p.Type.TypeName())
	}
}

func TestADamagedCopyIsCompletedByTheOther(t *testing.T) {
	t.Parallel()
	const ss = 512
	sound, _ := build(ss)
	want := read(t, sound).Partitions
	end := len(sound) - ss         // the backup header
	backupEntries := end - 128*128 // and its entries
	for name, damage := range map[string]func(img []byte){
		"no MBR":              func(img []byte) { clear(img[:ss]) },
		"primary header":      func(img []byte) { clear(img[ss : 2*ss]) },
		"primary header bit":  func(img []byte) { img[ss+40] ^= 1 },
		"primary entries":     func(img []byte) { img[2*ss+40] ^= 1 },
		"whole primary":       func(img []byte) { clear(img[:34*ss]) },
		"backup header":       func(img []byte) { clear(img[end:]) },
		"backup entries":      func(img []byte) { img[backupEntries] ^= 1 },
		"each lost a sector":  func(img []byte) { clear(img[2*ss : 3*ss]); clear(img[backupEntries+ss : backupEntries+2*ss]) },
		"both headers":        func(img []byte) { clear(img[ss : 2*ss]); clear(img[end:]) },
		"headers and entries": func(img []byte) { clear(img[ss : 3*ss]); clear(img[end:]) },
	} {
		img := bytes.Clone(sound)
		damage(img)
		tab := read(t, img)
		if len(tab.Partitions) != len(want) {
			t.Errorf("%s: %d partitions; want %d (%v)", name, len(tab.Partitions), len(want), tab.Issues)
			continue
		}
		for i := range want {
			if tab.Partitions[i] != want[i] {
				t.Errorf("%s: partition %d = %+v; want %+v", name, i, tab.Partitions[i], want[i])
			}
		}
		if (len(tab.Issues) == 0) != (name == "no MBR") {
			t.Errorf("%s: issues = %v", name, tab.Issues)
		}
	}
}

func TestNoTable(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 512, 1 << 20} {
		if _, err := Read(bytes.NewReader(make([]byte, n)), int64(n)); !errors.Is(err, ErrNotGPT) {
			t.Errorf("%d zeros: %v", n, err)
		}
	}
	img, _ := build(512)
	clear(img[512:])
	if _, err := Read(bytes.NewReader(img), int64(len(img))); err == nil || errors.Is(err, ErrNotGPT) {
		t.Errorf("a protective MBR alone: %v; want the table named as lost", err)
	}
}

// A disk partitioned with an MBR after it had a GUID table can keep the copy at
// its end.
func TestALeftoverTableIsIgnored(t *testing.T) {
	t.Parallel()
	img, _ := build(512)
	img[446+4] = 0x83
	if _, err := Read(bytes.NewReader(img), int64(len(img))); !errors.Is(err, ErrNotGPT) {
		t.Errorf("got %v; want the MBR to stand", err)
	}
}

func FuzzRead(f *testing.F) {
	img, _ := build(512)
	f.Add(img)
	noHeaders := bytes.Clone(img)
	clear(noHeaders[512:1024])
	clear(noHeaders[len(img)-512:])
	f.Add(noHeaders)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		tab, err := Read(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return
		}
		for _, p := range tab.Partitions {
			if p.Offset <= 0 || p.Size <= 0 || p.Offset+p.Size < p.Offset {
				t.Fatalf("partition at %d of %d bytes", p.Offset, p.Size)
			}
		}
	})
}
