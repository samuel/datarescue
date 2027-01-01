package diskimage

import (
	"bytes"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testapm"
	"samuelks.com/datarescue/internal/testcd"
	"samuelks.com/datarescue/iso"
)

// shapes frames img in every kind of sector that holds more than user data.
func shapes(img []byte) map[string][]byte {
	mode2 := testcd.Mode2Form1(img, 0)
	var short []byte
	for s := range slices.Chunk(mode2, iso.RawSectorSize) {
		short = append(short, s[16:]...)
	}
	return map[string][]byte{"mode 1": testcd.MODE1(img, 0), "mode 2": mode2, "mode 2 without headers": short}
}

func TestOpenLooksInsideRawSectors(t *testing.T) {
	t.Parallel()
	img, placed := testapm.Build(testapm.Options{MapBlocks: 10}, hfsPartitions()...)
	want := placed[2].Offset
	copy(img[want:], "volume")
	accept := func(r io.ReadSeeker, off, _ int64) Match {
		var b [6]byte
		if n, _ := r.(io.ReaderAt).ReadAt(b[:], off); n == len(b) && string(b[:]) == "volume" {
			return FullMatch
		}
		return NoMatch
	}
	for name, raw := range shapes(img) {
		path := filepath.Join(t.TempDir(), "disc.bin")
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, opts := range []Options{{Offset: -1, Accept: accept}, {Offset: -1, Partition: 3}} {
			fromFile, err := Open(path, opts)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			fromReader, err := OpenReaderAt(bytes.NewReader(raw), int64(len(raw)), opts)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			for _, im := range []*Image{fromFile, fromReader} {
				if im.Offset != want || im.Partition != 3 || !strings.Contains(im.Source, "-byte sectors") {
					t.Errorf("%s: found at %d, partition %d, %q; want %d in partition 3", name, im.Offset, im.Partition, im.Source, want)
				}
			}
			fromFile.Close() //nolint:errcheck // test cleanup
		}
	}
}

func TestRawGeometryNeedsEvidence(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // test data
	random := make([]byte, 64*iso.RawSectorSize)
	for i := range random {
		random[i] = byte(rng.Uint32())
	}
	for name, img := range map[string][]byte{
		"zeros":  make([]byte, len(random)),
		"fill":   bytes.Repeat([]byte{0xF6}, len(random)),
		"random": random,
		"tiny":   {1, 2, 3},
		"empty":  nil,
	} {
		if g, ok := rawGeometry(bytes.NewReader(img), int64(len(img))); ok {
			t.Errorf("%s: taken for %+v", name, g)
		}
	}
	// Sectors at the front can be lost.
	for name, img := range shapes(bytes.Repeat([]byte("data"), 64*512)) {
		clear(img[:len(img)*3/4])
		if _, ok := rawGeometry(bytes.NewReader(img), int64(len(img))); !ok {
			t.Errorf("%s: not recognized with its front lost", name)
		}
	}
}

func TestUserBlocks(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // test data
	const sectors = 6
	for _, size := range []int{iso.RawSectorSize, iso.Mode2SectorSize} {
		geoms, err := iso.Geometries(size)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range geoms {
			u := iso.UserData{Geometry: g}
			for range 50 {
				// A map with holes in it, cut anywhere.
				var image []ddrescue.Block
				status := []ddrescue.BlockStatus{ddrescue.BlockStatusFinished, ddrescue.BlockStatusNonTried}
				end := int64(sectors * size)
				for off := int64(0); off < end; {
					n := min(rng.Int64N(3000)+1, end-off)
					if rng.IntN(4) > 0 {
						image = append(image, ddrescue.Block{Offset: off, Size: n, Status: status[rng.IntN(2)]})
					}
					off += n
				}
				got := (&userReader{geom: g}).blocks(image)
				for off := range int64(sectors * iso.UserDataSize) {
					want := ddrescue.UnrecoveredBytes(image, u.Offset(off), 1)
					if lost := ddrescue.UnrecoveredBytes(got, off, 1); lost != want {
						t.Fatalf("%+v: byte %d: lost = %d; want %d\nimage %v\nuser  %v", g, off, lost, want, image, got)
					}
				}
			}
		}
	}
}
