package hfs

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"samuelks.com/datarescue/internal/testfixture"
)

// An extent naming blocks the volume does not have must not return the bytes
// past it, which belong to the next partition.
func TestExtentPastTheVolumeIsNotRead(t *testing.T) {
	t.Parallel()
	vol := testfixture.Bytes(t, testImagePath)
	data := append(bytes.Clone(vol), bytes.Repeat([]byte("NEXT PARTITION! "), 1<<16)...)
	v, err := Open(bytes.NewReader(data), 0, int64(len(vol)))
	if err != nil {
		t.Fatal(err)
	}
	bs := v.blockBytes()
	// The last block of the volume and two it does not have.
	ref := ForkRef{CNID: 9999, Size: 3 * bs}
	ref.Extents[0] = Extent{StartBlock: v.MDB.AllocationBlocks - 1, BlockCount: 3}

	ranges, err := v.ForkRanges(ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 2 || ranges[0].Outside || !ranges[1].Outside || ranges[1].Length != 2*bs {
		t.Fatalf("ranges = %+v; want one block inside and two outside", ranges)
	}
	var reported bool
	for _, d := range v.Diagnostics() {
		reported = reported || d.Kind == DiagExtentOutOfRange
	}
	if !reported {
		t.Error("the extent was not reported")
	}

	r, err := v.OpenFork(ref)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); !errors.Is(err, errExtentOutside) || int64(len(got)) != bs {
		t.Errorf("read %d bytes, %v; want the %d inside and errExtentOutside", len(got), err, bs)
	}

	r, err = v.OpenFork(ref)
	if err != nil {
		t.Fatal(err)
	}
	log := armedLog(t)
	r.Fill(log)
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got[bs:], make([]byte, 2*bs)) {
		t.Error("the filled read holds bytes from past the volume")
	}
	if g := log.Gaps(); len(g) != 1 || g[0].FileOffset != bs || g[0].Length != 2*bs {
		t.Errorf("gaps = %v; want the two blocks outside", g)
	}

	f, err := v.openFork(ref)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.readAt(make([]byte, 3*bs), 0); !errors.Is(err, errExtentOutside) || int64(n) != bs {
		t.Errorf("readAt = %d, %v; want %d and errExtentOutside", n, err, bs)
	}
}
