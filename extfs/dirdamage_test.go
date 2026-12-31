package extfs

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/testfixture"
)

func walkIssues(t *testing.T, data []byte) (paths []string, issues []WalkIssue) {
	t.Helper()
	fs, err := Open(bytes.NewReader(data), 0)
	if err != nil {
		t.Fatal(err)
	}
	issues, err = fs.Walk(func(p string, _ *DirEntry, _ *Inode) error { paths = append(paths, p); return nil })
	if err != nil {
		t.Fatal(err)
	}
	return paths, issues
}

// A live entry whose inode was zeroed, or says another type, is damage.
func TestEntryThatDisagreesWithItsInodeIsReported(t *testing.T) {
	t.Parallel()
	sound := testfixture.Bytes(t, "testdata/disk.img.gz")
	if _, issues := walkIssues(t, sound); len(issues) != 0 {
		t.Fatalf("the sound volume has issues: %v", issues)
	}
	fs, err := Open(bytes.NewReader(sound), 0)
	if err != nil {
		t.Fatal(err)
	}
	var num uint32
	if _, err := fs.Walk(func(p string, e *DirEntry, _ *Inode) error {
		if p == "hello.txt" {
			num = e.Inode
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	off := int(fs.gds[0].InodeTable)*fs.blkSize + int(num-1)*int(fs.sb.InodeSize)
	for _, tc := range []struct {
		name string
		mode uint16
		want string
		seen bool
	}{
		{"empty inode", 0, "is empty", false},
		{"other type", 0x41ed, "one of them is damaged", true},
	} {
		data := bytes.Clone(sound)
		binary.LittleEndian.PutUint16(data[off:], tc.mode)
		paths, issues := walkIssues(t, data)
		if len(issues) == 0 || !strings.Contains(issues[0].String(), tc.want) {
			t.Errorf("%s: issues = %v; want %q", tc.name, issues, tc.want)
		}
		if seen := strings.Contains(strings.Join(paths, " "), "hello.txt"); seen != tc.seen {
			t.Errorf("%s: listed = %v; want %v", tc.name, seen, tc.seen)
		}
	}
}

func TestNameThatDoesNotFitIsDamage(t *testing.T) {
	t.Parallel()
	block := make([]byte, 64)
	rec := func(off, inode, recLen, nameLen int) {
		binary.LittleEndian.PutUint32(block[off:], uint32(inode))
		binary.LittleEndian.PutUint16(block[off+4:], uint16(recLen))
		block[off+6] = byte(nameLen)
	}
	rec(0, 11, 16, 200)
	rec(16, 12, 48, 4)
	if got, ok := parseDirBlock(block, false, false); ok || len(got) != 1 {
		t.Errorf("%d entries, sound %v; want 1 and damage", len(got), ok)
	}
	rec(0, 0, 16, 200)
	if _, ok := parseDirBlock(block, false, false); !ok {
		t.Error("an unused record was taken for damage")
	}
}
