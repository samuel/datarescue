package extfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/testext"
)

// A directory that names one above it, the root included, is reported and
// walked once.
func TestDirectoryLoopIsReported(t *testing.T) {
	t.Parallel()
	if paths, issues := walkIssues(t, testext.Build()); len(issues) != 0 || len(paths) != 7 {
		t.Fatalf("sound volume: paths %v, issues %v", paths, issues)
	}
	for _, target := range []uint32{testext.RootInode, testext.SubInode} {
		data := testext.Build()
		copy(data[testext.SubDirBlock*testext.BlockSize:], testext.DirBlock(append(testext.SubEntries(),
			testext.Entry{Name: "again", Inode: target, Type: testext.TypeDir})...))
		paths, issues := walkIssues(t, data)
		if len(paths) != 8 {
			t.Errorf("inode %d: walked %v; want each entry once", target, paths)
		}
		if len(issues) != 1 || issues[0].Path != "sub/again" || !strings.Contains(issues[0].String(), "loop") {
			t.Errorf("inode %d: issues = %v; want the loop at sub/again", target, issues)
		}
	}
}

func TestVolumeLargerThanTheImageIsReported(t *testing.T) {
	t.Parallel()
	data := testext.Build()
	if d := mustOpen(t, data).Diagnostics(); len(d) != 0 {
		t.Fatalf("sound volume: %v", d)
	}
	d := mustOpen(t, data[:40*testext.BlockSize]).Diagnostics()
	if len(d) != 1 || !d[0].Damage || !strings.Contains(d[0].Text, "24576 bytes") {
		t.Errorf("diagnostics = %v; want the missing 24576 bytes as damage", d)
	}
	// The volume is measured from where it starts.
	fs, err := Open(bytes.NewReader(append(make([]byte, 4096), data...)), 4096)
	if err != nil {
		t.Fatal(err)
	}
	if d := fs.Diagnostics(); len(d) != 0 {
		t.Errorf("a volume at an offset: %v", d)
	}
}

// The block count is off the disk too, so it cannot be the only bound on a
// directory's size: together they would ask for billions of blocks.
func TestADirectorySizeIsBoundedByTheImage(t *testing.T) {
	t.Parallel()
	data := testext.Build()
	binary.LittleEndian.PutUint32(data[testext.BlockSize+4:], 1<<21) // blocks in the volume
	binary.LittleEndian.PutUint32(data[testext.InodeOffset(testext.SubInode)+4:], 0xFFFFFC00)
	fs := mustOpen(t, data)
	_, ino := findInode(t, fs, "sub")
	entries, err := fs.ReadDir(ino, false)
	var de *DirReadError
	if len(entries) != 3 || !errors.As(err, &de) {
		t.Fatalf("%d entries, %v; want the 3 real ones and a *DirReadError", len(entries), err)
	}
	if !strings.Contains(de.Err.Error(), "more than the image holds") {
		t.Errorf("first failure = %v; want the size refused", de.Err)
	}
}
