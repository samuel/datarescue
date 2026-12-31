package iso

import (
	"bytes"
	"encoding/binary"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/testfixture"
	"samuelks.com/datarescue/internal/testiso"

	"samuelks.com/datarescue/ddrescue"
)

// testdata/hdiutil-hybrid.iso.gz is the output of
//
//	hdiutil makehybrid -iso -joliet -o hybrid.iso src
//
// where src holds "Long File Name.txt" (mode 0755) and "Sub Folder/Another
// Long Name.dat". hdiutil writes SP, PX and TF in both trees but no NM, so
// Rock Ridge has attributes and no names, and the names are Joliet's.
func TestHdiutilHybridUsesJolietNames(t *testing.T) {
	t.Parallel()
	r, err := OpenReader(testfixture.Reader(t, "testdata/hdiutil-hybrid.iso.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if !r.UsesJoliet() || r.Names() != "Joliet" || !r.HasRockRidge() {
		t.Errorf("UsesJoliet %v, Names %q, HasRockRidge %v; want Joliet names with Rock Ridge attributes",
			r.UsesJoliet(), r.Names(), r.HasRockRidge())
	}
	got := walkAll(t, r)
	for _, p := range []string{"/Long File Name.txt", "/Sub Folder/", "/Sub Folder/Another Long Name.dat"} {
		if _, ok := got[p]; !ok {
			t.Errorf("no %s; got %v", p, keys(got))
		}
	}
	f := got["/Long File Name.txt"]
	if !f.HasPOSIX || f.Mode != 0o755 {
		t.Errorf("Long File Name.txt: HasPOSIX %v mode %v; want the 0755 PX records", f.HasPOSIX, f.Mode)
	}
	if f.ModTime.IsZero() {
		t.Error("Long File Name.txt has no modification time")
	}
	if d := got["/Sub Folder/"]; !d.Mode.IsDir() || d.Mode.Perm() != 0o755 {
		t.Errorf("Sub Folder mode = %v, want drwxr-xr-x", d.Mode)
	}
	if data, err := io.ReadAll(r.OpenFile(f)); err != nil || string(data) != "hello\n" {
		t.Errorf("read %q, %v", data, err)
	}
	if _, err := fs.ReadFile(r.FS(), "Sub Folder/Another Long Name.dat"); err != nil {
		t.Errorf("FS ReadFile: %v", err)
	}
	if len(r.Issues()) != 0 {
		t.Errorf("issues = %q, want none", r.Issues())
	}
}

// hybridISO builds a primary tree whose root has the SP entry and a Joliet
// tree with plain records. withNM decides whether the primary tree's file
// record carries a Rock Ridge name.
func hybridISO(t *testing.T, withNM bool) *isoBuilder {
	t.Helper()
	b := newISOBuilder()
	svdLBA := b.alloc()
	b.buildSetTerminator(b.alloc())
	rootLBA, jRoot := b.alloc(), b.alloc()

	root := b.sector(rootLBA)
	off := rrRoot(root, rootLBA)
	sua := [][]byte{pxEntry(0o100644, 0, 0)}
	if withNM {
		sua = append(sua, nmEntry("rr name.txt"))
	}
	rrRecord(root, off, 0, false, "LONGNAME.TXT;1", nil, sua...)

	jr := b.sector(jRoot)
	off = dotEntries(jr, jRoot, jRoot)
	putDirRecord(jr, off, 0, 0, false, encodeUCS2("Joliet Name.txt;1"))
	b.buildJolietSVD(svdLBA, uint32(jRoot), 2048, "J")
	b.buildPVD(uint32(rootLBA), 2048, "HYBRID")
	return b
}

// Rock Ridge with no names would give 8.3 names, so Joliet is read instead.
// This Joliet tree has no Rock Ridge of its own, so the attributes are the
// defaults.
func TestRockRidgeWithoutNamesYieldsToJoliet(t *testing.T) {
	t.Parallel()
	r := openBuilt(t, hybridISO(t, false))
	got := walkAll(t, r)
	e, ok := got["/Joliet Name.txt"]
	if !ok {
		t.Fatalf("no /Joliet Name.txt; got %v", keys(got))
	}
	if e.HasPOSIX || r.HasRockRidge() || r.Names() != "Joliet" {
		t.Errorf("HasPOSIX %v, HasRockRidge %v, Names %q; want Joliet with no Rock Ridge",
			e.HasPOSIX, r.HasRockRidge(), r.Names())
	}
}

// Rock Ridge that does supply names still wins over Joliet: it carries
// attributes and symlinks that Joliet cannot.
func TestRockRidgeWithNamesWinsOverJoliet(t *testing.T) {
	t.Parallel()
	r := openBuilt(t, hybridISO(t, true))
	got := walkAll(t, r)
	e, ok := got["/rr name.txt"]
	if !ok {
		t.Fatalf("no /rr name.txt; got %v", keys(got))
	}
	if !e.HasPOSIX || r.UsesJoliet() || r.Names() != "Rock Ridge" {
		t.Errorf("HasPOSIX %v, UsesJoliet %v, Names %q; want Rock Ridge", e.HasPOSIX, r.UsesJoliet(), r.Names())
	}
}

// One lost descriptor must not cost the ones after it.
func TestJolietSurvivesALostDescriptorBeforeIt(t *testing.T) {
	t.Parallel()
	b := newISOBuilder()
	for range 21 {
		b.alloc()
	}
	b.buildPVD(20, 2048, "PLAIN")
	copy(b.sector(17), "\x00CD001\x01EL TORITO SPECIFICATION")
	b.buildJolietSVD(18, 20, 2048, "JOLIET")
	b.buildSetTerminator(19)
	dotEntries(b.sector(20), 20, 20)
	img := flatten(b)
	for _, tc := range []struct {
		lost       int64
		fromJoliet bool
	}{{17, false}, {16, true}} {
		blocks := []ddrescue.Block{
			{Offset: 0, Size: tc.lost * 2048, Status: ddrescue.BlockStatusFinished},
			{Offset: tc.lost * 2048, Size: 2048, Status: ddrescue.BlockStatusFailedBlockBadSectors},
			{Offset: (tc.lost + 1) * 2048, Size: int64(len(img)) - (tc.lost+1)*2048, Status: ddrescue.BlockStatusFinished},
		}
		ra, err := ddrescue.NewReader(bytes.NewReader(img), blocks)
		if err != nil {
			t.Fatal(err)
		}
		r, err := OpenReader(ra)
		if err != nil {
			t.Fatalf("sector %d lost: %v", tc.lost, err)
		}
		if !r.HasJoliet() || r.PrimaryLost != tc.fromJoliet || len(r.Issues()) == 0 {
			t.Errorf("sector %d lost: Joliet %v, from Joliet %v, issues %v", tc.lost, r.HasJoliet(), r.PrimaryLost, r.Issues())
		}
	}
}

func TestVersionSuffix(t *testing.T) {
	r := &Reader{}
	for name, want := range map[string]string{
		"a.txt;1":       "a.txt",
		"a.txt;32767":   "a.txt",
		"one; two.txt":  "one; two.txt",
		"x;y.txt;2":     "x;y.txt",
		"trailing;":     "trailing;",
		"release;1beta": "release;1beta",
	} {
		raw := encodeUCS2(name)
		if got := r.decodeName(append(make([]byte, 33), raw...), len(raw), treeJoliet); got != want {
			t.Errorf("%q = %q; want %q", name, got, want)
		}
	}
}

// Some writers pad a Joliet identifier with spaces a byte out of step, which
// decode as U+2000.
func TestJolietIdentifierPadding(t *testing.T) {
	vd := make([]byte, 2048)
	for i := vdLabel; i < vdIdentEnd; i += 2 {
		vd[i] = 0x20
	}
	copy(vd[vdLabel:], encodeUCS2("Label"))
	if v := identifiers(vd, true); v.Label != "Label" || v.Publisher != "" {
		t.Errorf("label %q, publisher %q; want the padding trimmed", v.Label, v.Publisher)
	}
}

// A seek away from damage reads again; a retry at it does not.
func TestFSSeekClearsAFailedRead(t *testing.T) {
	sector := int64(testiso.BigLBA+1) * testiso.SectorSize
	r, err := OpenReader(failRange{data: testiso.Build(), from: sector, to: sector + testiso.SectorSize})
	if err != nil {
		t.Fatal(err)
	}
	f, err := r.FS().Open(testiso.BigName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(f); err == nil {
		t.Fatal("the damaged sector read")
	}
	if n, err := f.Read(make([]byte, 10)); n != 0 || err == nil {
		t.Errorf("a retry at the damage = %d, %v; want the same failure", n, err)
	}
	if _, err := f.(io.Seeker).Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if n, err := f.Read(make([]byte, 10)); n != 10 || err != nil {
		t.Errorf("read after a seek = %d, %v; want 10 bytes", n, err)
	}
}

// Most writers give the enhanced descriptor the primary tree. The fixture is
// from pycdlib at interchange level 4.
func TestEnhancedNamesInTheSharedTree(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, filepath.Join("testdata", "pycdlib-enhanced.iso.gz"))
	want := []string{
		"/A directory with a long name/",
		"/A directory with a long name/" + strings.Repeat("n", 150) + ".text",
		"/ends with a dot.",
	}
	for _, lost := range []bool{false, true} {
		var r *Reader
		if lost {
			r = openLosing(t, img, 16)
		} else {
			r = openLosing(t, img)
		}
		if r.PrimaryLost != lost || r.HasEnhanced() != lost || r.VolumeLabel() != "ENHANCED" {
			t.Errorf("primary lost %v, enhanced tree %v, label %q", r.PrimaryLost, r.HasEnhanced(), r.VolumeLabel())
		}
		var got []string
		if err := r.Walk(func(e DirEntry) error {
			got = append(got, e.Path)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("lost %v: names = %q", lost, got)
		}
	}
}

func TestEnhancedTreeOfItsOwn(t *testing.T) {
	t.Parallel()
	const long = "A name; longer than 8.3 allows.document"
	build := func(joliet bool) []byte {
		b := newISOBuilder()
		for range 23 {
			b.alloc()
		}
		b.buildPVD(20, 2048, "PLAIN")
		evd := b.sector(17)
		copy(evd, "\x02CD001\x02")
		binary.LittleEndian.PutUint16(evd[128:], 2048)
		binary.BigEndian.PutUint16(evd[130:], 2048)
		putRootDirRecord(evd, 156, 21, 2048)
		if joliet {
			b.buildJolietSVD(18, 22, 2048, "JOLIET")
		} else {
			copy(b.sector(18), "\x00CD001\x01")
		}
		b.buildSetTerminator(19)
		putDirRecord(b.sector(20), dotEntries(b.sector(20), 20, 20), 0, 0, false, []byte("ANAMELON.DOC;1"))
		putDirRecord(b.sector(21), dotEntries(b.sector(21), 21, 21), 0, 0, false, []byte(long))
		putDirRecord(b.sector(22), dotEntries(b.sector(22), 22, 22), 0, 0, false, padUCS2("joliet", 12))
		return flatten(b)
	}
	first := func(r *Reader) string {
		t.Helper()
		var name string
		if err := r.Walk(func(e DirEntry) error {
			name = e.Path
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return name
	}

	r := openLosing(t, build(false))
	if got := first(r); got != "/"+long || r.Names() != "ISO 9660:1999" {
		t.Errorf("name %q from %s", got, r.Names())
	}
	if err := r.UseNames(NamesISO); err != nil || first(r) != "/ANAMELON.DOC" {
		t.Errorf("8.3 names: %v, %q", err, first(r))
	}

	// Joliet is preferred, and either tree stands in for the other.
	r = openLosing(t, build(true))
	if got := first(r); got != "/joliet" {
		t.Errorf("with Joliet: %q", got)
	}
	if err := r.UseNames(NamesEnhanced); err != nil || first(r) != "/"+long {
		t.Errorf("asked for: %v, %q", err, first(r))
	}
	if got := first(openLosing(t, build(true), 22)); got != "/"+long {
		t.Errorf("with the Joliet root lost: %q", got)
	}
	if got := first(openLosing(t, build(false), 21)); got != "/ANAMELON.DOC" {
		t.Errorf("with the enhanced root lost: %q", got)
	}
}
