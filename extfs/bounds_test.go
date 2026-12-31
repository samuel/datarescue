package extfs_test

import (
	"bytes"
	"io"
	"testing"

	"samuelks.com/datarescue/extfs"
	"samuelks.com/datarescue/internal/testfixture"
)

// A block pointer past the end of the filesystem must not return the bytes
// there: they belong to the next partition.
func TestBlockPastTheVolumeIsNotRead(t *testing.T) {
	t.Parallel()
	vol := testfixture.Bytes(t, testImagePath)
	data := append(bytes.Clone(vol), bytes.Repeat([]byte("NEXT PARTITION! "), 4096)...)
	fs, err := extfs.Open(bytes.NewReader(data), 0)
	if err != nil {
		t.Fatal(err)
	}
	bs := fs.BlockSize()
	past := fs.Superblock().BlocksCount + 2

	if err := fs.ReadBlock(past, make([]byte, bs)); err == nil {
		t.Error("ReadBlock read a block the filesystem does not have")
	}

	ino := &extfs.Inode{Size: int64(3 * bs)}
	ino.Block[1] = uint32(past)
	r, err := fs.ReadInodeData(ino)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); err == nil || len(got) != bs {
		t.Errorf("read %d bytes, %v; want the %d before the bad pointer and an error", len(got), err, bs)
	}

	r, err = fs.ReadInodeData(ino)
	if err != nil {
		t.Fatal(err)
	}
	got, f := fill(t, r)
	if !bytes.Equal(got, make([]byte, 3*bs)) {
		t.Error("the filled read holds bytes from past the volume")
	}
	if len(f.Gaps) != 1 || f.Gaps[0].FileOffset != int64(bs) || f.Gaps[0].Length != int64(bs) {
		t.Errorf("gaps = %v; want the one block", f.Gaps)
	}
}
