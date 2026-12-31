package fat_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/fat"
	"samuelks.com/datarescue/internal/testfat"
)

func mustOpen(t *testing.T, data []byte) *fat.FAT {
	t.Helper()
	fs, err := fat.Open(bytes.NewReader(data), 0)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

// setEntry writes one FAT16 entry in the given table copies.
func setEntry(fs *fat.FAT, data []byte, cluster, value uint16, copies ...int) {
	for _, c := range copies {
		binary.LittleEndian.PutUint16(data[fs.FATTableOffsets[c]+int64(cluster)*2:], value)
	}
}

// losing opens the image with the given sectors unrecovered, in order.
func losing(t *testing.T, data []byte, sectors ...int64) *fat.FAT {
	t.Helper()
	var m []ddrescue.Block
	var pos int64
	for _, s := range sectors {
		m = append(m, ddrescue.Block{Offset: pos, Size: s*testfat.SectorSize - pos, Status: ddrescue.BlockStatusFinished},
			ddrescue.Block{Offset: s * testfat.SectorSize, Size: testfat.SectorSize, Status: ddrescue.BlockStatusFailedBlockBadSectors})
		pos = (s + 1) * testfat.SectorSize
	}
	m = append(m, ddrescue.Block{Offset: pos, Size: int64(len(data)) - pos, Status: ddrescue.BlockStatusFinished})
	r, err := ddrescue.NewReader(bytes.NewReader(data), m)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := fat.Open(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

// A chain that breaks part way still gives up the clusters before the break,
// and a reader that can record the rest fills it to the file's size.
func TestABrokenChainKeepsItsKnownPart(t *testing.T) {
	t.Parallel()
	want := testfat.Content(bigFile, bigSize)
	const known = 2 * testfat.ClusterSize
	for name, value := range map[string]uint16{
		"free": 0, "bad": 0xFFF7, "reserved": 1, "ends early": 0xFFFF, "loops": 0xFFFE, "past the table": 0xFFE0,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: bigFile, Size: bigSize}}})
			p := im.Find(bigFile)
			if name == "loops" {
				value = p.Cluster
			}
			setEntry(mustOpen(t, im.Data), im.Data, p.Cluster+1, value, 0, 1)
			fs := mustOpen(t, im.Data)

			r, err := fs.OpenClusterChain(uint32(p.Cluster), bigSize)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r)
			if err == nil || !bytes.Equal(got, want[:known]) {
				t.Errorf("read %d bytes, %v; want the first %d and an error", len(got), err, known)
			}

			r, err = fs.OpenClusterChain(uint32(p.Cluster), bigSize)
			if err != nil {
				t.Fatal(err)
			}
			got, filled := fill(t, r)
			if filled.Err != nil || len(got) != bigSize || !bytes.Equal(got[:known], want[:known]) {
				t.Fatalf("filled %d bytes, %v; want %d", len(got), filled.Err, bigSize)
			}
			if len(filled.Gaps) != 1 || filled.Gaps[0].FileOffset != known || filled.Gaps[0].Length != bigSize-known {
				t.Errorf("gaps = %+v; want everything from %d", filled.Gaps, known)
			}

			extents, err := fs.ChainExtents(uint32(p.Cluster), bigSize)
			if len(extents) != 1 || extents[0].Length != known {
				t.Errorf("extents = %+v, %v; want the known part", extents, err)
			}
		})
	}
}

// A size the volume cannot hold is not a measure of what is missing.
func TestABrokenChainIsNotFilledToAnImpossibleSize(t *testing.T) {
	t.Parallel()
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: bigFile, Size: bigSize}}})
	r, err := mustOpen(t, im.Data).OpenClusterChain(uint32(im.Find(bigFile).Cluster), 1<<31)
	if err != nil {
		t.Fatal(err)
	}
	if got, f := fill(t, r); f.Err == nil || len(got) != 4*testfat.ClusterSize {
		t.Errorf("delivered %d bytes, %v; want the chain's own clusters and an error", len(got), f.Err)
	}
}

func TestABrokenDirectoryChainKeepsItsKnownPart(t *testing.T) {
	t.Parallel()
	opts, _ := multiClusterDir()
	im := testfat.Build(opts)
	d := im.Dirs[0]
	setEntry(mustOpen(t, im.Data), im.Data, d.Cluster, 0, 0, 1)
	entries, err := mustOpen(t, im.Data).ReadDirectory(uint32(d.Cluster), true)
	if err == nil || len(entries) != testfat.EntriesPerCluster {
		t.Errorf("%d entries, %v; want the first cluster's %d and an error", len(entries), err, testfat.EntriesPerCluster)
	}

	// A cluster given to another file since is not a directory any more.
	copy(im.Data[d.Offset:], testfat.Content("X", testfat.ClusterSize))
	if entries, err := mustOpen(t, im.Data).ReadDirectory(uint32(d.Cluster), true); err == nil || len(entries) != 0 {
		t.Errorf("%d entries, %v; want none from a cluster that holds no directory", len(entries), err)
	}
}

// The copies complete each other entry by entry.
func TestTableCopiesThatLostDifferentSectors(t *testing.T) {
	t.Parallel()
	// Long enough that its chain uses the first two sectors of the table.
	const size = 400 * testfat.ClusterSize
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: bigFile, Size: size}}})
	fs := mustOpen(t, im.Data)
	copy0, copy1 := fs.FATTableOffsets[0]/testfat.SectorSize, fs.FATTableOffsets[1]/testfat.SectorSize
	for _, policy := range []fat.ChainPolicy{fat.ChainPolicyStrict, fat.ChainPolicyBestEffort} {
		fs := losing(t, im.Data, copy0, copy1+1)
		fs.ChainPolicy = policy
		r, err := fs.OpenClusterChain(uint32(im.Find(bigFile).Cluster), size)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, testfat.Content(bigFile, size)) {
			t.Errorf("%s: read %d bytes, %v; want the whole file", policy, len(got), err)
		}
		if merged, err := fs.MergedTable(); err != nil || len(merged.Unreadable) != 0 {
			t.Errorf("%s: merged table lost %v, %v; want nothing", policy, merged.Unreadable, err)
		}
		if c, err := fs.AnalyzeFATConflicts(); err != nil || len(c) != 0 {
			t.Errorf("%s: %d conflicts, %v; an unreadable entry is not one", policy, len(c), err)
		}
	}

	// Lost in both, the entries are unknown rather than free.
	s, err := losing(t, im.Data, copy0, copy1).AllocationSummary()
	if err != nil {
		t.Fatal(err)
	}
	if s.Unknown != testfat.SectorSize/2-2 {
		t.Errorf("summary = %+v; want %d unknown", s, testfat.SectorSize/2-2)
	}
}

// Any value from 0xFFF8 up ends a chain, so two copies using different ones
// agree.
func TestDifferentEndMarkersAgree(t *testing.T) {
	t.Parallel()
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: bigFile, Size: bigSize}}})
	p := im.Find(bigFile)
	setEntry(mustOpen(t, im.Data), im.Data, p.Cluster+3, 0xFFF8, 1)
	fs := mustOpen(t, im.Data)
	r, err := fs.OpenClusterChain(uint32(p.Cluster), bigSize)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err != nil {
		t.Error(err)
	}
	if c, err := fs.AnalyzeFATConflicts(); err != nil || len(c) != 0 {
		t.Errorf("conflicts = %+v, %v; want none", c, err)
	}
}

// Where the copies hold two sound chains there is no telling which is right, so
// the file is known only up to where they part.
func TestCopiesThatDisagreeGiveTheCommonPart(t *testing.T) {
	t.Parallel()
	im := testfat.Build(testfat.Options{Files: []testfat.File{
		{Name: bigFile, Size: bigSize}, {Name: "B.BIN", Size: 2 * testfat.ClusterSize},
	}})
	p, b := im.Find(bigFile), im.Find("B.BIN")
	setEntry(mustOpen(t, im.Data), im.Data, p.Cluster+1, b.Cluster, 1)
	r, err := mustOpen(t, im.Data).OpenClusterChain(uint32(p.Cluster), bigSize)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); err == nil || len(got) != 2*testfat.ClusterSize {
		t.Errorf("read %d bytes, %v; want two clusters and an error", len(got), err)
	}
}

// lfn builds the long name entries for name, last part first, for a short entry
// with the given 11-byte name.
func lfn(name, short string) []byte {
	var sum byte
	for i := range len(short) {
		sum = sum&1<<7 + sum>>1 + short[i]
	}
	units := utf16.Encode([]rune(name))
	if len(units)%13 != 0 {
		units = append(units, 0)
	}
	for len(units)%13 != 0 {
		units = append(units, 0xFFFF)
	}
	var out []byte
	parts := len(units) / 13
	for p := parts; p > 0; p-- {
		e := make([]byte, testfat.EntrySize)
		e[0] = byte(p)
		if p == parts {
			e[0] |= 0x40
		}
		e[11], e[13] = 0x0F, sum
		for i, u := range units[(p-1)*13 : p*13] {
			off := 1 + i*2
			if i >= 5 {
				off = 14 + (i-5)*2
			}
			if i >= 11 {
				off = 28 + (i-11)*2
			}
			binary.LittleEndian.PutUint16(e[off:], u)
		}
		out = append(out, e...)
	}
	return out
}

func shortEntry(name string) []byte {
	e := make([]byte, testfat.EntrySize)
	copy(e, name)
	e[11] = 0x20
	return e
}

// rootNames lists the root directory after its entries are replaced.
func rootNames(t *testing.T, deleted bool, entries ...[]byte) []string {
	t.Helper()
	im := testfat.Build(testfat.Options{})
	fs := mustOpen(t, im.Data)
	copy(im.Data[fs.RootDirectoryOffset:], slices.Concat(entries...))
	walk := fs.Walk
	if deleted {
		walk = fs.WalkDeleted
	}
	var names []string
	if _, err := walk(func(p string, e *fat.DirectoryEntry) error {
		names = append(names, e.Name+"|"+e.ShortName)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestNameDecoding(t *testing.T) {
	t.Parallel()
	const short = "LONGFI~1TXT"
	for _, tc := range []struct {
		what    string
		entries [][]byte
		want    string
	}{
		{"code page 437", [][]byte{shortEntry("\x80TUDE\x9a  \x8e  ")}, "ÇTUDEÜ.Ä|ÇTUDEÜ.Ä"},
		{"0x05 for 0xE5", [][]byte{shortEntry("\x05A         ")}, "σA|σA"},
		{"past the basic plane", [][]byte{lfn("a 😀 name.txt", short), shortEntry(short)}, "a 😀 name.txt|LONGFI~1.TXT"},
		{"missing first part", [][]byte{lfn("a name of two parts.txt", short)[:testfat.EntrySize], shortEntry(short)}, "LONGFI~1.TXT|LONGFI~1.TXT"},
		{"sequence zero", [][]byte{func() []byte { e := lfn("name", short); e[0] = 0x40; return e }(), shortEntry(short)}, "LONGFI~1.TXT|LONGFI~1.TXT"},
	} {
		if got := rootNames(t, false, tc.entries...); len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: names = %q; want %q", tc.what, got, tc.want)
		}
	}
}

// A deleted entry keeps its whole long name, and the name's checksum gives back
// the first letter of the short one.
func TestDeletedNames(t *testing.T) {
	t.Parallel()
	const short = "LONGFI~1TXT"
	gone := func(b []byte) []byte {
		b = bytes.Clone(b)
		for i := 0; i < len(b); i += testfat.EntrySize {
			b[i] = 0xE5
		}
		return b
	}
	entries := [][]byte{
		gone(lfn("a deleted name longer than one entry.txt", short)), gone(shortEntry(short)),
		gone(shortEntry("PLAIN   TXT")), shortEntry("LIVE    TXT"),
	}
	want := []string{"a deleted name longer than one entry.txt|LONGFI~1.TXT", "?LAIN.TXT|?LAIN.TXT", "LIVE.TXT|LIVE.TXT"}
	if got := rootNames(t, true, entries...); !slices.Equal(got, want) {
		t.Errorf("with deleted entries: %q; want %q", got, want)
	}
	if got := rootNames(t, false, entries...); !slices.Equal(got, want[2:]) {
		t.Errorf("without: %q; want %q", got, want[2:])
	}
}

// What was in a deleted directory is listed while its cluster is untouched.
func TestWalkDeletedDescends(t *testing.T) {
	t.Parallel()
	var got []string
	if _, err := openFAT(t, fatcatDeleted).WalkDeleted(func(p string, e *fat.DirectoryEntry) error {
		if e.Deleted {
			got = append(got, p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, "/") && strings.HasSuffix(p, "file.txt") }) {
		t.Errorf("deleted entries = %q; want the file in the deleted directory", got)
	}
}

// Every cluster the summary counts as orphaned is in a chain FindOrphans
// returns, a loop with no head included, and a chain with no end says so.
func TestFindOrphansCoversTheSummary(t *testing.T) {
	t.Parallel()
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: "KEPT.BIN", Size: 10}}})
	fs := mustOpen(t, im.Data)
	for c, v := range map[uint16]uint16{100: 101, 101: 102, 102: 100, 200: 201, 201: 0, 300: 0xFFFF, 400: 1} {
		setEntry(fs, im.Data, c, v, 0, 1)
	}
	fs = mustOpen(t, im.Data)
	orphans, err := fs.FindOrphans()
	if err != nil {
		t.Fatal(err)
	}
	cut := map[uint32]bool{}
	for _, o := range orphans {
		cut[o.StartCluster] = o.Cut != nil
	}
	if want := map[uint32]bool{100: true, 200: true, 300: false, 400: true}; len(cut) != len(want) ||
		cut[100] != true || cut[200] != true || cut[300] || !cut[400] {
		t.Errorf("chains and whether they were cut = %v; want %v", cut, want)
	}
	s, err := fs.AllocationSummary()
	if err != nil || s.Orphaned != 6 { // 201 is marked free
		t.Errorf("summary = %+v, %v; want 6 orphaned clusters", s, err)
	}
	for _, o := range orphans {
		r, err := fs.OpenOrphan(o)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, r)
		if n != o.Size || (err != nil) != (o.Cut != nil) {
			t.Errorf("orphan %d: read %d of %d bytes, %v", o.StartCluster, n, o.Size, err)
		}
	}
}

// A copy named by the policy is that copy on the disk, whichever were read.
func TestChainPolicyNamesTheCopyOnDisk(t *testing.T) {
	t.Parallel()
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: "A.BIN", Size: 3 * testfat.ClusterSize}}})
	sound := mustOpen(t, im.Data)
	var first []int64
	for s := range int64(sound.FATTableSize / testfat.SectorSize) {
		first = append(first, sound.FATTableOffsets[0]/testfat.SectorSize+s)
	}
	fs := losing(t, im.Data, first...)
	if !slices.Equal(fs.TableCopies, []int{1}) {
		t.Fatalf("copies read = %v; want only 1", fs.TableCopies)
	}
	cluster := uint32(im.Find("A.BIN").Cluster)
	fs.ChainPolicy = fat.ChainPolicyCopy1
	if _, err := fs.OpenClusterChain(cluster, 10); err != nil {
		t.Errorf("copy1: %v", err)
	}
	fs.ChainPolicy = fat.ChainPolicyCopy0
	if _, err := fs.OpenClusterChain(cluster, 10); err == nil || !strings.Contains(err.Error(), "copy 0") {
		t.Errorf("copy0 = %v; want it reported as not read", err)
	}
}

// DOS before 4.0 wrote no extended boot signature.
func TestBootSectorWithoutASignature(t *testing.T) {
	t.Parallel()
	im := testfat.Build(testfat.Options{Files: []testfat.File{{Name: "A.BIN", Size: 40}}})
	old := func(change func(data []byte)) []byte {
		data := bytes.Clone(im.Data)
		copy(data[0x24:], bytes.Repeat([]byte{0xFA}, 0x1A)) // boot code
		if change != nil {
			change(data)
		}
		return data
	}
	fs := mustOpen(t, old(nil))
	if fs.VolumeID != nil {
		t.Errorf("VolumeID = %+v from a boot sector that has none", fs.VolumeID)
	}
	if entries, err := fs.ReadDirectory(0, true); err != nil || len(entries) != 1 {
		t.Errorf("root = %v, %v", entries, err)
	}
	fatOff := fs.FATTableOffsets[0]
	for name, change := range map[string]func([]byte){
		"no jump":              func(d []byte) { d[0] = 0x33 },
		"three FATs":           func(d []byte) { d[0x10] = 3 },
		"odd cluster size":     func(d []byte) { d[0x0D] = 3 },
		"bad media byte":       func(d []byte) { d[0x15] = 0x12 },
		"a table too small":    func(d []byte) { d[0x16] = 1 },
		"no table where it is": func(d []byte) { clear(d[fatOff : fatOff+4]) },
	} {
		if _, err := fat.Open(bytes.NewReader(old(change)), 0); !errors.Is(err, fat.ErrNotFAT) {
			t.Errorf("%s: %v; want ErrNotFAT", name, err)
		}
	}
	// The sector with the table's first entry was lost, so nothing disproves it.
	if fs := losing(t, old(nil), fatOff/testfat.SectorSize, fs.FATTableOffsets[1]/testfat.SectorSize); fs == nil {
		t.Error("not opened")
	}
}
