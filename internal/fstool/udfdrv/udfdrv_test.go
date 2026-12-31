package udfdrv

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/fstool"
	"samuelks.com/datarescue/internal/fstool/isodrv"
	"samuelks.com/datarescue/internal/testcd"
	"samuelks.com/datarescue/internal/testfixture"
)

func open(t *testing.T, img []byte, mapText string) (fstool.Driver, fstool.Volume) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "disc.img")
	if err := os.WriteFile(path, img, 0o600); err != nil {
		t.Fatal(err)
	}
	if mapText != "" {
		if err := os.WriteFile(path+".map", []byte(mapText), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	drv, im, hint, err := fstool.Detect(path, &fstool.CommonFlags{Offset: -1}, []fstool.Driver{New(), isodrv.New()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { im.Close() }) //nolint:errcheck // test cleanup
	vol, err := drv.Open(im, hint)
	if err != nil {
		t.Fatal(err)
	}
	return drv, vol
}

func walk(t *testing.T, vol fstool.Volume) (map[string]fstool.Entry, []fstool.Diagnostic) {
	t.Helper()
	got := make(map[string]fstool.Entry)
	diags, err := vol.Walk(func(e fstool.Entry) error {
		got[e.Path] = e
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got, diags
}

func TestVolume(t *testing.T) {
	t.Parallel()
	_, vol := open(t, testfixture.Bytes(t, "../../../udf/testdata/udf250.img.gz"), "")
	got, diags := walk(t, vol)
	if len(diags) != 0 {
		t.Errorf("diagnostics = %v", diags)
	}
	if e := got["dir/link"]; e.Symlink != "../dir/sub/x" || e.Mode != "lrwxr-xr-x" {
		t.Errorf("link = %+v", e)
	}
	r, err := vol.Open(got["hello.txt"])
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != "hello\n" {
		t.Errorf("hello.txt = %q, %v", b, err)
	}
	var info strings.Builder
	if err := vol.Info(&info); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"UDF Vol", "2.50", "physical, metadata"} {
		if !strings.Contains(info.String(), want) {
			t.Errorf("info lacks %q:\n%s", want, &info)
		}
	}
}

// A bridge disc holds the same files twice. The ISO 9660 tree is what is left
// when the UDF one is lost.
func TestBridgeDisc(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, "../../../udf/testdata/bridge.img.gz")
	drv, _ := open(t, img, "")
	if drv.Name() != "udf" {
		t.Errorf("a sound bridge disc opened as %s", drv.Name())
	}
	clear(img[272*2048:][:2048]) // the file set descriptor
	drv, vol := open(t, img, "")
	if drv.Name() != "iso" {
		t.Errorf("with its UDF root lost, a bridge disc opened as %s", drv.Name())
	}
	if got, _ := walk(t, vol); len(got) == 0 {
		t.Error("no files")
	}
}

func TestDamageCountsFileBytes(t *testing.T) {
	t.Parallel()
	img := testfixture.Bytes(t, "../../../udf/testdata/udf201.img.gz")
	at := int64(strings.Index(string(img), "end\x00"))
	_, vol := open(t, img, testcd.MapText(int64(len(img)), 512, at/512))
	got, _ := walk(t, vol)
	if lost, ranges := vol.Damage(got["sparse"]); lost != 200003%512 || ranges != 1 {
		t.Errorf("Damage = %d bytes in %d ranges; want the %d the file has in its last sector", lost, ranges, 200003%512)
	}
	if lost, _ := vol.Damage(got["hello.txt"]); lost != 0 {
		t.Errorf("an undamaged file lost %d bytes", lost)
	}
}
