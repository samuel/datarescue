package hfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/testfixture"
)

const (
	plusImage = "testdata/hfsplus.img.gz"
	hfsxImage = "testdata/hfsx.img.gz"
)

// pattern is what the fixtures' larger files hold. No byte of it is zero.
func pattern(n, shift int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i+shift)%251 + 1)
	}
	return b
}

const bigSize = 30*4096 + 100

// plusFiles is the data fork of every file in both fixtures.
func plusFiles() map[string][]byte {
	return map[string][]byte{
		".metadata_never_index": {},
		"10/20/99 Budget":       []byte("slash\n"),
		"big.dat":               pattern(bigSize, 0),
		"compressed":            bytes.Repeat([]byte("compress me "), 1000),
		"dir|cafe\u0301 日本.txt": []byte("unicode\n"),
		"dir|original":          pattern(5000, 0),
		"dir|sub|inner.txt":     []byte("inner\n"),
		"empty":                 {},
		"forked":                []byte("data fork\n"),
		"hard link":             pattern(5000, 0),
		"hello.txt":             []byte("hello\n"),
		"link":                  []byte("dir/sub/inner.txt"),
	}
}

func readFork(t *testing.T, v *Volume, ref ForkRef) []byte {
	t.Helper()
	r, err := v.OpenFork(ref)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// checkPlus compares a volume's files with want and returns its entries.
func checkPlus(t *testing.T, v *Volume, want map[string][]byte) map[string]Entry {
	t.Helper()
	entries, _, err := v.List()
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]Entry)
	for _, e := range entries {
		name := strings.Join(e.Path, "|")
		if _, ok := got[name]; ok {
			t.Errorf("%q is listed twice", name)
		}
		got[name] = e
		if e.IsDir {
			continue
		}
		data, ok := want[name]
		if !ok {
			t.Errorf("unexpected file %q", name)
			continue
		}
		if b := readFork(t, v, e.DataFork()); !bytes.Equal(b, data) {
			t.Errorf("%q holds %d bytes that are not the %d written", name, len(b), len(data))
		}
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%q is missing", name)
		}
	}
	return got
}

func TestPlusRecordSizes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		v    any
		want int
	}{
		{"volume header", VolumeHeader{}, 512},
		{"folder", plusFolder{}, 88},
		{"file", plusFile{}, 248},
	} {
		if got := binary.Size(tc.v); got != tc.want {
			t.Errorf("%s is %d bytes; want %d", tc.name, got, tc.want)
		}
	}
}

func TestPlusVolumes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		image, format, label string
		caseSensitive        bool
	}{
		{plusImage, "HFS+", "Plus Volume", false},
		{hfsxImage, "HFSX", "X Volume", true},
	} {
		v, err := openBytes(testfixture.Bytes(t, tc.image))
		if err != nil {
			t.Fatal(err)
		}
		if v.Format() != tc.format || v.Label() != tc.label || v.CaseSensitive() != tc.caseSensitive {
			t.Errorf("%s: format %q, label %q, case-sensitive %v", tc.image, v.Format(), v.Label(), v.CaseSensitive())
		}
		want := plusFiles()
		if tc.caseSensitive {
			want["Case"], want["case"] = []byte("upper\n"), []byte("lower\n")
		}
		got := checkPlus(t, v, want)
		if d := v.Diagnostics(); len(d) != 0 {
			t.Errorf("%s: diagnostics on a sound volume: %v", tc.image, d)
		}
		if rs, err := v.ForkRanges(got["big.dat"].DataFork()); err != nil || len(rs) <= 8 {
			t.Errorf("%s: big.dat is in %d runs (%v); more than 8 need the extents overflow file", tc.image, len(rs), err)
		}
		if b := readFork(t, v, got["forked"].ResourceFork()); !bytes.Equal(b, pattern(6000, 7)) {
			t.Errorf("%s: the resource fork is wrong", tc.image)
		}
		if e := got["hello.txt"]; e.Type.String() != "TEXT" || e.Creator.String() != "ttxt" || e.Permissions.FileMode != 0o100644 {
			t.Errorf("%s: hello.txt is %s/%s with mode %o", tc.image, e.Type, e.Creator, e.Permissions.FileMode)
		}
		if target, err := v.ReadLink(got["link"]); err != nil || target != "dir/sub/inner.txt" {
			t.Errorf("%s: link points at %q, %v", tc.image, target, err)
		}
	}
}

// Each structure that has a second way in is lost in turn, and every file still
// comes back.
func TestPlusSurvivesLostStructures(t *testing.T) {
	t.Parallel()
	sound := testfixture.Bytes(t, plusImage)
	v, err := openBytes(sound)
	if err != nil {
		t.Fatal(err)
	}
	block := func(f ForkData) int64 { return v.AllocBlockOffset(f.Extents[0].StartBlock) }
	for _, tc := range []struct {
		name string
		off  int64
	}{
		{"volume header", mdbOffset},
		{"spare volume header", altMDBOffset(int64(len(sound)))},
		{"catalog header", block(v.Header.CatalogFile)},
		{"extents overflow header", block(v.Header.ExtentsFile)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			img := slices.Clone(sound)
			clear(img[tc.off : tc.off+logicalBlockSize])
			v, err := openBytes(img)
			if err != nil {
				t.Fatal(err)
			}
			checkPlus(t, v, plusFiles())
			_, issues, err := v.List()
			if err != nil {
				t.Fatal(err)
			}
			if len(v.Diagnostics())+len(issues) == 0 {
				t.Error("nothing says a structure is lost")
			}
		})
	}
}

// wrap puts an HFS+ volume inside an HFS one, as Mac OS 8.1 did.
func wrap(t *testing.T, inner []byte) (img []byte, at int64) {
	t.Helper()
	const blockSize, start = 4096, 16
	count := len(inner) / blockSize
	mdb := MDB{
		Signature: Signature, AllocationBlocks: uint16(count + 2), AllocationBlockSize: blockSize,
		AllocationStartBlock:           start,
		EmbeddedVolumeSignature:        EmbeddedSignature,
		EmbeddedVolumeExtentDescriptor: 1<<16 | uint32(count),
	}
	var b bytes.Buffer
	if err := binary.Write(&b, binary.BigEndian, &mdb); err != nil {
		t.Fatal(err)
	}
	at = start*logicalBlockSize + blockSize
	img = make([]byte, int(at)+len(inner)+blockSize+2*logicalBlockSize)
	copy(img[mdbOffset:], b.Bytes())
	copy(img[len(img)-2*logicalBlockSize:], b.Bytes())
	copy(img[at:], inner)
	return img, at
}

func TestWrappedPlusVolume(t *testing.T) {
	t.Parallel()
	img, at := wrap(t, testfixture.Bytes(t, plusImage))
	// A volume at a non-zero offset shows an offset added twice or not at all.
	const before = 3 * logicalBlockSize
	disk := append(make([]byte, before), img...)
	v, err := Open(bytes.NewReader(disk), before, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	if !v.Wrapped || v.Format() != "HFS+" {
		t.Errorf("wrapped %v, format %s", v.Wrapped, v.Format())
	}
	checkPlus(t, v, plusFiles())

	// The wrapper says a volume is there, so losing it is damage and not some
	// other format.
	clear(img[at+mdbOffset : at+mdbOffset+logicalBlockSize])
	clear(img[at+altMDBOffset(int64(len(img))-at-4096-2*logicalBlockSize):])
	if _, err := openBytes(img); err == nil || errors.Is(err, ErrNotHFS) {
		t.Errorf("Open with the inner volume lost = %v; want an error that is not ErrNotHFS", err)
	}
}

// fileRecord returns where a file's catalog record is in the image.
func fileRecord(t *testing.T, img []byte, name string) int {
	t.Helper()
	var key []byte
	for _, c := range name {
		key = binary.BigEndian.AppendUint16(key, uint16(c))
	}
	for from := 0; ; {
		i := bytes.Index(img[from:], key)
		if i < 0 {
			t.Fatalf("no catalog record for %q", name)
		}
		at := from + i + len(key)
		if binary.BigEndian.Uint16(img[at:]) == uint16(CatalogRecordFile) {
			return at
		}
		from = at
	}
}

// A file that has no readable contents must not pass for an empty one.
func TestPlusContentsElsewhere(t *testing.T) {
	t.Parallel()
	const ownerFlags, special, dataSize = 41, 44, 88
	for _, tc := range []struct {
		name string
		file string
		want error
		edit func(rec []byte)
	}{
		{"compressed", "compressed", ErrCompressed, func(rec []byte) {
			rec[ownerFlags] |= ownerFlagCompressed
			clear(rec[dataSize : dataSize+80])
		}},
		{"link to nothing", "hard link", errLinkLost, func(rec []byte) {
			binary.BigEndian.PutUint32(rec[special:], 999999)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			img := testfixture.Bytes(t, plusImage)
			tc.edit(img[fileRecord(t, img, tc.file):])
			v, err := openBytes(img)
			if err != nil {
				t.Fatal(err)
			}
			entries, _, err := v.List()
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(entries, func(e Entry) bool { return e.Name == tc.file })
			if i < 0 {
				t.Fatalf("%q is not listed", tc.file)
			}
			if _, err := v.OpenFile(entries[i]); !errors.Is(err, tc.want) {
				t.Errorf("OpenFile = %v; want %v", err, tc.want)
			}
		})
	}
}

// A file nothing links to is data that can be reached no other way.
func TestUnlinkedInodeFileIsListed(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, plusImage)
	for _, name := range []string{"hard link", "original"} {
		copy(img[fileRecord(t, img, name)+48:], "TEXTttxt")
	}
	v, err := openBytes(img)
	if err != nil {
		t.Fatal(err)
	}
	entries, _, err := v.List()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(entries, func(e Entry) bool {
		return strings.HasPrefix(e.Name, "iNode") && e.DataSize == 5000
	}) {
		t.Error("the file both links referred to is not listed")
	}
}

// The counts come off the disk, and a volume that claims more than any medium
// holds must fail or stay bounded.
func TestPlusAbsurdGeometry(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(h []byte){
		"block size 0":     func(h []byte) { binary.BigEndian.PutUint32(h[40:], 0) },
		"block size 3":     func(h []byte) { binary.BigEndian.PutUint32(h[40:], 3) },
		"block size 2 GiB": func(h []byte) { binary.BigEndian.PutUint32(h[40:], 1<<31) },
		"no blocks":        func(h []byte) { binary.BigEndian.PutUint32(h[44:], 0) },
	} {
		img := testfixture.Bytes(t, plusImage)
		edit(img[mdbOffset:])
		clear(img[altMDBOffset(int64(len(img))):])
		if _, err := openBytes(img); err == nil || errors.Is(err, ErrNotHFS) {
			t.Errorf("%s: Open = %v; want an error naming the damage", name, err)
		}
	}

	img := testfixture.Bytes(t, plusImage)
	binary.BigEndian.PutUint64(img[mdbOffset+272:], 1<<63) // the catalog's length
	v, err := openBytes(img)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.List(); err != nil {
		t.Error(err)
	}
}
