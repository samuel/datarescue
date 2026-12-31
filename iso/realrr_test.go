package iso

import (
	"bytes"
	"strings"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testfixture"
)

const rockRidgeFixture = "testdata/pycdlib-rockridge.iso.gz"

// openLosing opens the image through a map that lost the given sectors.
func openLosing(t *testing.T, img []byte, lbas ...int64) *Reader {
	t.Helper()
	var blocks []ddrescue.Block
	var pos int64
	add := func(end int64, st ddrescue.BlockStatus) {
		if end > pos {
			blocks = append(blocks, ddrescue.Block{Offset: pos, Size: end - pos, Status: st})
			pos = end
		}
	}
	for _, lba := range lbas {
		add(lba*UserDataSize, ddrescue.BlockStatusFinished)
		add((lba+1)*UserDataSize, ddrescue.BlockStatusFailedBlockBadSectors)
	}
	add(int64(len(img)), ddrescue.BlockStatusFinished)
	ra, err := ddrescue.NewReader(bytes.NewReader(img), blocks)
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(ra)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// The fixture was written by pycdlib. Its long name and two of its symlinks
// continue in another sector.
func TestRockRidgeFromAnotherWriter(t *testing.T) {
	t.Parallel()
	r := openLosing(t, testfixture.Bytes(t, rockRidgeFixture))
	if r.Names() != "Rock Ridge" {
		t.Fatalf("Names = %q", r.Names())
	}
	got := walkAll(t, r)
	if issues := r.Issues(); len(issues) != 0 {
		t.Errorf("issues: %v", issues)
	}
	if long := "/long-" + strings.Repeat("n", 240) + ".txt"; got[long].Size != 10 {
		t.Errorf("the long name is missing: %v", keys(got))
	}
	var far strings.Builder
	for i := range 20 {
		far.WriteString("/d" + string([]byte{byte('0' + i/10), byte('0' + i%10)}) + strings.Repeat("x", 20))
	}
	for name, want := range map[string]string{
		"/abs":  "/usr/lib",
		"/rel":  "../a/bc",
		"/far":  far.String(),
		"/wide": strings.Repeat("w", 240) + "/" + strings.Repeat("v", 240),
	} {
		if got[name].Symlink != want {
			t.Errorf("%s -> %q; want %q", name, got[name].Symlink, want)
		}
	}
}

func TestUseNames(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, rockRidgeFixture)
	for names, want := range map[NameSource]string{
		NamesAuto: "/outer directory/beside.txt", NamesRockRidge: "/outer directory/beside.txt",
		NamesJoliet: "/long.txt", NamesISO: "/OUTER/BESIDE.TXT",
	} {
		r := openLosing(t, img)
		if err := r.UseNames(names); err != nil {
			t.Fatal(err)
		}
		if got := walkAll(t, r); got[want].Path == "" {
			t.Errorf("%q: no %s in %v", names, want, keys(got))
		}
	}
	if err := openLosing(t, img).UseNames("nope"); err == nil {
		t.Error("an unknown name source was accepted")
	}
}

// The path table still locates the directories a lost sector listed.
func TestLostDirectoryIsFoundThroughThePathTable(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, rockRidgeFixture)
	for _, names := range []NameSource{NamesRockRidge, NamesJoliet} {
		sound := openLosing(t, img)
		if err := sound.UseNames(names); err != nil {
			t.Fatal(err)
		}
		outer, err := sound.Lookup("outer directory")
		if err != nil {
			t.Fatal(err)
		}
		r := openLosing(t, img, outer.StartLBA)
		if err := r.UseNames(names); err != nil {
			t.Fatal(err)
		}
		inner := "INNER"
		if names == NamesJoliet {
			inner = "inner directory"
		}
		path := "/outer directory/" + inner + "/deep file.txt"
		if got := walkAll(t, r); got[path].Size != 10 {
			t.Errorf("%s: no %s in %v", names, path, keys(got))
		}
		if _, err := r.Lookup(path); err != nil {
			t.Errorf("%s: Lookup: %v", names, err)
		}
		if !hasIssue(r, "path table") {
			t.Errorf("%s: issues %v", names, r.Issues())
		}
	}
}

func TestLostJolietRootFallsBackToThePrimaryTree(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, "testdata/hdiutil-hybrid.iso.gz")
	sound := openLosing(t, img)
	if !sound.UsesJoliet() {
		t.Fatal("the fixture does not use Joliet")
	}
	want := len(walkAll(t, sound))
	r := openLosing(t, img, sound.trees[treeJoliet].lba)
	if got := walkAll(t, r); r.UsesJoliet() || len(got) != want {
		t.Errorf("Joliet %v, %d entries; want the primary tree's %d", r.UsesJoliet(), len(got), want)
	}
	if !hasIssue(r, "Joliet root") {
		t.Errorf("issues %v", r.Issues())
	}
}
