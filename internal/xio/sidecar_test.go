package xio

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"samuelks.com/datarescue/ddrescue"
)

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// ownMap writes a map the way the toolkit does.
func ownMap(t *testing.T, path string) {
	t.Helper()
	b := ddrescue.NewMapBuilder(512)
	b.Record(0, true)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.WriteTo(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRefusesAnInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	img, link := filepath.Join(dir, "disk.img"), filepath.Join(dir, "link")
	put(t, img, "image")
	if err := os.Symlink(img, link); err != nil {
		t.Skip(err)
	}
	for _, out := range []string{img, link} {
		for _, force := range []bool{false, true} {
			if _, err := Create(out, force, "", img); !errors.Is(err, ErrIsInput) {
				t.Errorf("Create(%s, %v) = %v; want ErrIsInput", out, force, err)
			}
		}
	}
	if got, _ := os.ReadFile(img); string(got) != "image" {
		t.Errorf("the input now holds %q", got)
	}
}

func TestCreateWithMapRemovesAStaleMap(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "FOO")
	ownMap(t, out+MapSuffix)

	if _, err := CreateWithMap(out, false); !errors.Is(err, ErrExists) {
		t.Errorf("without force = %v; want ErrExists", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("the refused output was created")
	}
	f, err := CreateWithMap(out, true)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // nothing was written
	if _, err := os.Stat(out + MapSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the stale map is still there: %v", err)
	}
}

// Only a map this toolkit wrote is removed. One from ddrescue may be the only
// record of a rescue, and one that is the run's own input is still being used.
func TestCreateWithMapKeepsOthersMaps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := filepath.Join(dir, "FOO")
	put(t, out+MapSuffix, "# Mapfile. Created by GNU ddrescue\n0x0 +\n0x0 0x200 -\n")
	if _, err := CreateWithMap(out, true); err == nil {
		t.Error("an output beside a ddrescue map was created; the map would apply to it")
	}
	ownMap(t, out+MapSuffix)
	if _, err := CreateWithMap(out, true, out+MapSuffix); !errors.Is(err, ErrIsInput) {
		t.Errorf("removing the run's own map = %v; want ErrIsInput", err)
	}
	put(t, out+MapSuffix, "a recovered file that only looks like a map")
	f, err := CreateWithMap(out, true)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // nothing was written
	if _, err := os.Stat(out + MapSuffix); err != nil {
		t.Errorf("a file that is not a map was removed: %v", err)
	}
}
