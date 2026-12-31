package udf

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testcd"
	"samuelks.com/datarescue/internal/testfixture"
)

// The fixtures were written by macOS with 512-byte blocks.
const fixtureBlock = 512

func image(t testing.TB, name string) []byte {
	t.Helper()
	return testfixture.Bytes(t, "testdata/"+name+".img.gz")
}

func open(t *testing.T, img []byte) *Volume {
	t.Helper()
	v, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// files is what every fixture but the small one holds. No byte of big.dat is
// zero.
func files() map[string][]byte {
	big := make([]byte, 150*512+100)
	for i := range big {
		big[i] = byte(i%251 + 1)
	}
	return map[string][]byte{
		"hello.txt": []byte("hello\n"),
		"hard":      []byte("hello\n"),
		"empty":     {},
		"sparse":    slices.Concat([]byte("start"), make([]byte, 199995), []byte("end")),
		"big.dat":   big,

		"dir/sub/café 日本.txt": []byte("unicode\n"),
	}
}

func walk(t *testing.T, v *Volume) map[string]Entry {
	t.Helper()
	got := make(map[string]Entry)
	if err := v.Walk(func(e Entry) error {
		got[e.Path] = e
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return got
}

// check compares the files of a volume with want.
func check(t *testing.T, v *Volume, want map[string][]byte) map[string]Entry {
	t.Helper()
	got := walk(t, v)
	for name, data := range want {
		e, ok := got[name]
		if !ok {
			t.Errorf("%s is missing; found %q", name, slices.Sorted(maps.Keys(got)))
			continue
		}
		r, err := v.OpenFile(e)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if b, err := io.ReadAll(r); err != nil || !bytes.Equal(b, data) {
			t.Errorf("%s: %d bytes, %v; want the %d written", name, len(b), err, len(data))
		}
	}
	return got
}

func TestVolumes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		revision   uint16
		partitions []string
	}{
		{"udf150", 0x0150, []string{"physical"}},
		{"udf201", 0x0201, []string{"physical"}},
		{"udf250", 0x0250, []string{"physical", "metadata"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := open(t, image(t, tc.name))
			if v.Label != "UDF Vol é" && v.Label != "UDF Vol e\u0301" || v.Revision != tc.revision || !slices.Equal(v.Partitions(), tc.partitions) {
				t.Errorf("label %q, revision %x, partitions %v", v.Label, v.Revision, v.Partitions())
			}
			got := check(t, v, files())
			if len(got) != len(files())+3 {
				t.Errorf("entries = %q; want the files, two folders and a link", slices.Sorted(maps.Keys(got)))
			}
			if e := got["dir/link"]; e.Symlink != "../dir/sub/x" || e.Mode != fs.ModeSymlink|0o755 {
				t.Errorf("link = %q, %v", e.Symlink, e.Mode)
			}
			if e := got["hello.txt"]; e.Mode != 0o644 || e.ModTime.Year() != 2026 {
				t.Errorf("hello.txt is %v from %v", e.Mode, e.ModTime)
			}
			var runs int
			v.Ranges(got["big.dat"], func(ImageRange) { runs++ })
			if tc.name == "udf150" && runs < 100 {
				t.Errorf("big.dat is in %d runs; it is meant to need more than one block of descriptors", runs)
			}
			if is := v.Issues(); len(is) != 0 {
				t.Errorf("issues on a sound volume: %v", is)
			}
		})
	}
}

// sectors returns the sectors holding a valid descriptor of one type.
func sectors(img []byte, id uint16) []int {
	var out []int
	for n := range len(img) / fixtureBlock {
		if got, err := checkTag(img[n*fixtureBlock:][:fixtureBlock]); err == nil && got == id {
			out = append(out, n)
		}
	}
	return out
}

func wipe(img []byte, sectors ...int) {
	for _, n := range sectors {
		clear(img[n*fixtureBlock:][:fixtureBlock])
	}
}

// Each structure that is kept twice is lost once, and every file still comes
// back.
func TestLostCopies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, image string
		lose        func(img []byte)
		quiet       bool // nothing needed was lost
	}{
		{"first anchor", "udf201", func(b []byte) { wipe(b, sectors(b, tagAnchor)[0]) }, true},
		{"last anchors", "udf201", func(b []byte) { wipe(b, sectors(b, tagAnchor)[1:]...) }, true},
		{"every anchor", "udf201", func(b []byte) { wipe(b, sectors(b, tagAnchor)...) }, false},
		{"logical volume descriptor", "udf201", func(b []byte) { wipe(b, sectors(b, tagLogicalVolume)[0]) }, false},
		{"partition descriptor", "udf201", func(b []byte) { wipe(b, sectors(b, tagPartition)[0]) }, false},
		{"recognition sequence", "udf201", func(b []byte) { clear(b[32<<10:][:3*2048]) }, true},
		{"metadata file", "udf250", func(b []byte) {
			for _, n := range sectors(b, tagExtendedEntry) {
				if b[n*fixtureBlock+27] == 250 {
					wipe(b, n)
				}
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			img := image(t, tc.image)
			tc.lose(img)
			v := open(t, img)
			if is := v.Issues(); (len(is) == 0) != tc.quiet {
				t.Errorf("issues = %v", is)
			}
			check(t, v, files())
		})
	}
}

func TestDamagedVolumeIsNotAnotherFormat(t *testing.T) {
	t.Parallel()
	img := image(t, "udf201")
	wipe(img, sectors(img, tagAnchor)...)
	wipe(img, sectors(img, tagLogicalVolume)...)
	if _, err := Open(bytes.NewReader(img), int64(len(img))); err == nil || errors.Is(err, ErrNotUDF) {
		t.Errorf("Open = %v; want an error that is not ErrNotUDF", err)
	}
	if _, err := Open(bytes.NewReader(make([]byte, 1<<20)), 1<<20); !errors.Is(err, ErrNotUDF) {
		t.Errorf("Open of zeros = %v; want ErrNotUDF", err)
	}
}

// A lost sector of a directory costs the names in it and none after it.
func TestLostDirectorySector(t *testing.T) {
	t.Parallel()
	img := image(t, "udf150")
	v := open(t, img)
	root, err := v.entry(v.root)
	if err != nil {
		t.Fatal(err)
	}
	root.resolve(v)
	first := root.runs[0]
	if len(root.runs) < 2 || first.length < fixtureBlock {
		t.Fatalf("the root directory's runs are %+v; it is meant to be longer than a sector", root.runs)
	}
	clear(img[first.off:][:fixtureBlock])
	v = open(t, img)
	// The names written first were in it, and the one written last was not.
	got := check(t, v, map[string][]byte{"big.dat": files()["big.dat"]})
	if _, ok := got["hello.txt"]; ok {
		t.Error("the test lost a sector that holds none of the names")
	}
	if is := v.Issues(); len(is) != 1 || !strings.Contains(is[0].String(), "names in them are lost") {
		t.Errorf("issues = %v", is)
	}
}

func TestLostFileEntry(t *testing.T) {
	t.Parallel()
	img := image(t, "udf201")
	e := walk(t, open(t, img))["big.dat"]
	n, _, err := open(t, img).locate(e.fe.at)
	if err != nil {
		t.Fatal(err)
	}
	wipe(img, int(n))
	v := open(t, img)
	want := files()
	delete(want, "big.dat")
	lost := check(t, v, want)["big.dat"]
	if lost.Err == nil || lost.Size != -1 {
		t.Errorf("entry = %+v; want its name with an error and no size", lost)
	}
	if _, err := v.OpenFile(lost); err == nil {
		t.Error("a file with no entry opened")
	}
	if len(v.Issues()) != 1 {
		t.Error("the loss is not reported once")
	}
}

// failing reports bad ranges as unreadable, as a rescue map does.
type failing struct {
	r   io.ReaderAt
	bad [][2]int64
}

func (f failing) ReadAt(p []byte, off int64) (int, error) {
	for _, b := range f.bad {
		if off < b[1] && off+int64(len(p)) > b[0] {
			n := max(b[0]-off, 0)
			if n > 0 {
				if got, err := f.r.ReadAt(p[:n], off); err != nil {
					return got, err
				}
			}
			return int(n), ddrescue.ErrNotRecovered
		}
	}
	return f.r.ReadAt(p, off)
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// A lost sector is zeros recorded in the map when filling, and the end of the
// file otherwise.
func TestLostFileSector(t *testing.T) {
	t.Parallel()
	img := image(t, "udf201")
	var bad ImageRange
	v := open(t, img)
	v.Ranges(walk(t, v)["big.dat"], func(r ImageRange) {
		if r.FileOffset <= 40000 && r.FileOffset+r.Length > 40000 {
			bad = r
		}
	})
	start := bad.ImageOffset + (40000-bad.FileOffset)/fixtureBlock*fixtureBlock
	at := bad.FileOffset + start - bad.ImageOffset
	v, err := Open(failing{bytes.NewReader(img), [][2]int64{{start, start + fixtureBlock}}}, int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	e := walk(t, v)["big.dat"]
	want := files()["big.dat"]

	r, err := v.OpenFile(e)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r)
	if !errors.Is(err, ddrescue.ErrNotRecovered) || !bytes.Equal(b, want[:at]) {
		t.Errorf("read %d bytes, %v; want the %d before the damage", len(b), err, at)
	}

	r, err = v.OpenFile(e)
	if err != nil {
		t.Fatal(err)
	}
	var out, mapFile bytes.Buffer
	filled, err := ddrescue.Fill(nopCloser{&out}, func() (io.WriteCloser, string, error) {
		return nopCloser{&mapFile}, "big.dat.map", nil
	},
		func(l *ddrescue.GapLog) (io.Reader, error) { r.Fill(l); return r, nil })
	if err != nil {
		t.Fatal(err)
	}
	clear(want[at : at+fixtureBlock])
	if !bytes.Equal(out.Bytes(), want) {
		t.Error("the filled file is not the original with one sector of zeros")
	}
	if len(filled.Gaps) != 1 || filled.Gaps[0].FileOffset != at || filled.Gaps[0].Length != fixtureBlock {
		t.Errorf("gaps = %v; want one sector at %d", filled.Gaps, at)
	}
}

// retag makes the descriptor in a sector valid after a test changed it.
func retag(b []byte, sector uint32) {
	le.PutUint32(b[12:], sector)
	n := min(int(le.Uint16(b[10:])), len(b)-tagSize)
	le.PutUint16(b[10:], uint16(n))
	le.PutUint16(b[8:], crc16(b[tagSize:tagSize+n]))
	b[4] = 0
	for i, x := range b[:tagSize] {
		if i != 4 {
			b[4] += x
		}
	}
}

// setMaps replaces the partition maps in both logical volume descriptors.
func setMaps(img []byte, fileSet address, maps ...[]byte) {
	for _, n := range sectors(img, tagLogicalVolume) {
		b := img[n*fixtureBlock:][:fixtureBlock]
		all := slices.Concat(maps...)
		clear(b[440:])
		copy(b[440:], all)
		le.PutUint32(b[264:], uint32(len(all)))
		le.PutUint32(b[268:], uint32(len(maps)))
		le.PutUint32(b[252:], fileSet.block)
		le.PutUint16(b[256:], fileSet.part)
		retag(b, uint32(n))
	}
}

func typeTwo(name string) []byte {
	m := make([]byte, 64)
	m[0], m[1] = 2, 64
	copy(m[5:], name)
	return m
}

// freeRun returns the first of count sectors of zeros in the partition, past
// where the volume keeps anything.
func freeRun(t *testing.T, img []byte, v *Volume, count int) int {
	t.Helper()
	for n := int(v.parts[0].start+v.parts[0].length) - count; n > 0; n -= count {
		if bytes.Count(img[n*fixtureBlock:][:count*fixtureBlock], []byte{0}) == count*fixtureBlock {
			return n
		}
	}
	t.Fatal("the fixture has no free sectors")
	return 0
}

// On a CD-RW a packet with a bad sector is moved, and a table says where.
func TestSparablePartition(t *testing.T) {
	t.Parallel()
	img := image(t, "udf201")
	v := open(t, img)
	const packet = 8
	fe := walk(t, v)["hello.txt"].fe
	sector, _, err := v.locate(fe.at)
	if err != nil {
		t.Fatal(err)
	}
	start := v.parts[0].start
	from := (sector - start) / packet * packet
	free := freeRun(t, img, v, packet+3)

	moved := img[(start+from)*fixtureBlock:][:packet*fixtureBlock]
	copy(img[(free+3)*fixtureBlock:], moved)
	for i := range moved {
		moved[i] = 0xEE
	}
	table := img[(free+1)*fixtureBlock:][:fixtureBlock]
	copy(table[17:], "*UDF Sparing Table")
	le.PutUint16(table[48:], 2)
	le.PutUint32(table[56:], 0xFFFFFFFF)
	le.PutUint32(table[64:], uint32(from))
	le.PutUint32(table[68:], uint32(free+3))

	m := typeTwo("*UDF Sparable Partition")
	le.PutUint16(m[40:], packet)
	m[42] = 2
	le.PutUint32(m[44:], 72)
	le.PutUint32(m[48:], uint32(free)) // a copy that is lost
	le.PutUint32(m[52:], uint32(free+1))
	fileSet := longAD(img[sectors(img, tagLogicalVolume)[0]*fixtureBlock+248:]).at
	setMaps(img, fileSet, m)

	v = open(t, img)
	if p := v.Partitions(); !slices.Equal(p, []string{kindSparable}) {
		t.Fatalf("partitions = %v", p)
	}
	check(t, v, files())
}

// On a CD-R a changed block is written again elsewhere, and a table at the end
// of the disc says which one is current.
func TestVirtualPartition(t *testing.T) {
	t.Parallel()
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("1.50 table %v", old), func(t *testing.T) {
			t.Parallel()
			img := image(t, "udf201")
			v := open(t, img)
			start := v.parts[0].start
			free := freeRun(t, img, v, 4)
			lvd := sectors(img, tagLogicalVolume)[0] * fixtureBlock
			fileSet, _, err := v.locate(longAD(img[lvd+248:]).at)
			if err != nil {
				t.Fatal(err)
			}
			copy(img[free*fixtureBlock:], img[fileSet*fixtureBlock:][:fixtureBlock])
			wipe(img, int(fileSet))

			// The table is a file with its data in its entry.
			entries := make([]byte, 0, 64)
			entries = le.AppendUint32(entries, math.MaxUint32)
			entries = le.AppendUint32(entries, uint32(int64(free)-start))
			kind := byte(typeVAT)
			if old {
				kind = typeUnspecified
				id := make([]byte, 36)
				copy(id[1:], vat150)
				entries = append(entries, id...)
			} else {
				header := make([]byte, 152)
				le.PutUint16(header, 152)
				entries = slices.Concat(header, entries)
			}
			// Two sectors before the end, as a drive leaves it, and not on the
			// anchor in the last one.
			last := len(img)/fixtureBlock - 3
			fe := img[last*fixtureBlock:][:fixtureBlock]
			clear(fe)
			le.PutUint16(fe, tagFileEntry)
			le.PutUint16(fe[10:], fixtureBlock-tagSize)
			le.PutUint16(fe[20:], 4)
			fe[27] = kind
			le.PutUint16(fe[34:], formEmbedded)
			le.PutUint64(fe[56:], uint64(len(entries)))
			le.PutUint32(fe[172:], uint32(len(entries)))
			copy(fe[176:], entries)
			retag(fe, uint32(int64(last)-start))

			virtual := typeTwo(kindVirtualName)
			setMaps(img, address{block: 1, part: 1}, []byte{1, 6, 1, 0, 0, 0}, virtual)
			v = open(t, img)
			if p := v.Partitions(); !slices.Equal(p, []string{kindPhysical, kindVirtual}) {
				t.Fatalf("partitions = %v", p)
			}
			check(t, v, files())
		})
	}
}

const kindVirtualName = "*UDF Virtual Partition"

// A rip can hold whole 2352-byte sectors. A volume on a CD has 2048-byte
// blocks, which macOS's own disc writer was used for.
func TestRawSectors(t *testing.T) {
	t.Parallel()
	img := image(t, "bridge")
	raw := testcd.MODE1(img, 0)
	want := map[string][]byte{"a.txt": []byte("hello\n"), "sub/b.txt": []byte("inner\n")}
	check(t, open(t, img), want)
	v := open(t, raw)
	got := check(t, v, want)
	v.Ranges(got["a.txt"], func(r ImageRange) {
		if string(raw[r.ImageOffset:][:r.Length]) != "hello\n" {
			t.Errorf("range %+v does not hold the file", r)
		}
	})
}

func TestDecodeTime(t *testing.T) {
	t.Parallel()
	b := []byte{0, 0, 0xEA, 7, 2, 28, 10, 20, 30, 1, 2, 3}
	le.PutUint16(b, uint16(1<<12|(0x1000-480))) // eight hours behind UTC
	if got := decodeTime(b).UTC().Format("2006-01-02T15:04:05.000000"); got != "2026-02-28T18:20:30.010203" {
		t.Errorf("time = %s", got)
	}
	b[5] = 30
	if got := decodeTime(b); !got.IsZero() {
		t.Errorf("February 30 = %v; want no time", got)
	}
}
