package hfs

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testfixture"
)

func openNamed(t *testing.T, name string) (*Volume, []byte) {
	t.Helper()
	data := testfixture.Bytes(t, filepath.Join("testdata", name))
	v, err := Open(bytes.NewReader(data), 0, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return v, data
}

func TestFS(t *testing.T) {
	t.Parallel()
	for name, expected := range map[string][]string{
		"disk.img.gz":    {"TwinPeaksTrivia"},
		"hfsplus.img.gz": {"10:20:99 Budget", "big.dat", "dir/sub/inner.txt", "link", "hard link"},
		"hfsx.img.gz":    {"10:20:99 Budget", "big.dat"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			v, _ := openNamed(t, name)
			fsys, issues, err := v.FS(time.UTC)
			if err != nil || len(issues) != 0 {
				t.Fatalf("%v, %v", issues, err)
			}
			if err := fstest.TestFS(fsys, expected...); err != nil {
				t.Error(err)
			}
			var n int
			if err := fs.WalkDir(fsys, ".", func(string, fs.DirEntry, error) error { n++; return nil }); err != nil {
				t.Fatal(err)
			}
			entries, _, err := v.List()
			if err != nil || n != len(entries)+1 {
				t.Errorf("walked %d entries; the catalog has %d and the root, %v", n, len(entries), err)
			}
		})
	}
}

func TestFSContents(t *testing.T) {
	t.Parallel()
	v, _ := openNamed(t, "hfsplus.img.gz")
	fsys, _, err := v.FS(nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for name, want := range plusFiles() {
		p := strings.ReplaceAll(strings.ReplaceAll(name, "/", ":"), "|", "/")
		wg.Go(func() {
			if got, err := fs.ReadFile(fsys, p); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: %d bytes, %v; want %d", p, len(got), err, len(want))
			}
		})
	}
	wg.Wait()
	if target, err := fs.ReadLink(fsys, "link"); err != nil || target != "dir/sub/inner.txt" {
		t.Errorf("link -> %q, %v", target, err)
	}
	if _, err := fs.Stat(fsys, "nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing file: %v", err)
	}
}

func TestForkReaderAt(t *testing.T) {
	t.Parallel()
	v, data := openNamed(t, "hfsplus.img.gz")
	entries, _, err := v.List()
	if err != nil {
		t.Fatal(err)
	}
	var big Entry
	for _, e := range entries {
		if e.Name == "big.dat" {
			big = e
		}
	}
	want := pattern(bigSize, 0)
	r, err := v.OpenFileAt(big)
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int{0, 1, 4095, 4096, 50000, bigSize - 1} {
		for _, n := range []int{1, 5000, bigSize} {
			buf := make([]byte, n)
			got, err := r.ReadAt(buf, int64(off))
			end := min(off+n, bigSize)
			if !bytes.Equal(buf[:got], want[off:end]) || (err != nil) != (off+n > bigSize) || err != nil && !errors.Is(err, io.EOF) {
				t.Errorf("%d bytes at %d: %d, %v", n, off, got, err)
			}
		}
	}
	if _, err := r.ReadAt(make([]byte, 1), -1); err == nil {
		t.Error("a negative offset was read")
	}

	// A sector lost inside the file ends the read there and nowhere else.
	ranges, err := v.ForkRanges(big.DataFork())
	if err != nil || len(ranges) < 3 {
		t.Fatalf("ranges = %v, %v; the test needs a fragmented file", ranges, err)
	}
	bad := ranges[1].ImageOffset
	size := int64(len(data))
	lossy, err := ddrescue.NewReader(bytes.NewReader(data), []ddrescue.Block{
		{Offset: 0, Size: bad, Status: ddrescue.BlockStatusFinished},
		{Offset: bad, Size: 512, Status: ddrescue.BlockStatusFailedBlockBadSectors},
		{Offset: bad + 512, Size: size - bad - 512, Status: ddrescue.BlockStatusFinished},
	})
	if err != nil {
		t.Fatal(err)
	}
	v, err = Open(lossy, 0, size)
	if err != nil {
		t.Fatal(err)
	}
	if r, err = v.OpenFileAt(big); err != nil {
		t.Fatal(err)
	}
	hole := ranges[1].FileOffset
	got, err := r.ReadAt(make([]byte, bigSize), 0)
	if fe, ok := errors.AsType[*ForkReadError](err); !ok || int64(got) != hole || fe.FileOffset != hole || !errors.Is(err, ddrescue.ErrNotRecovered) {
		t.Errorf("read %d bytes, %v; want the %d before the hole", got, err, hole)
	}
	buf := make([]byte, 100)
	if _, err := r.ReadAt(buf, hole+512); err != nil || !bytes.Equal(buf, want[hole+512:][:100]) {
		t.Errorf("after the hole: %v", err)
	}

	// Bytes no extent accounts for are damage and not the end of the file.
	ref := big.DataFork()
	ref.Extents, ref.CNID = ExtentsRecord{big.DataExtents[0]}, 0xFFFFFF
	if r, err = v.OpenForkAt(ref); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAt(buf, bigSize-100); !errors.Is(err, errNoExtent) {
		t.Errorf("past the known extents: %v", err)
	}
}
