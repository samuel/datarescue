package extfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testfixture"
)

func ext4Fixture(t testing.TB, name string) []byte {
	t.Helper()
	return testfixture.Bytes(t, filepath.Join("testdata", name+".img.gz"))
}

// pattern is what the fixtures' larger files hold. No byte of it is zero.
func pattern(n, seed int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*7+seed+i/251)%250 + 1)
	}
	return b
}

// fragContents is frag.dat, whose even blocks up to 200 are holes. Its 101
// extents need a tree with two leaves.
func fragContents() []byte {
	b := pattern(300<<10, 9)
	for i := 0; i < 200; i += 2 {
		clear(b[i<<10:][:1<<10])
	}
	return b
}

// The fixtures cover each layout of the metadata: the mke2fs defaults (64-bit
// block numbers, flex_bg, checksums), files and directories stored in inodes,
// meta_bg, and the older checksums of group descriptors alone.
func TestReadsExt4(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ext4", "ext4-inline", "ext4-metabg", "ext4-uninit"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fs := mustOpen(t, ext4Fixture(t, name))
			if d := fs.Diagnostics(); len(d) != 0 {
				t.Errorf("a sound volume has diagnostics: %v", d)
			}
			if f := fs.Superblock().Format(); f != "ext4" {
				t.Errorf("format = %s", f)
			}
			got := make(map[string]string)
			issues, err := fs.Walk(func(path string, _ *DirEntry, ino *Inode) error {
				switch {
				case ino.IsSymlink():
					target, err := fs.ReadLink(ino)
					got[path] = "-> " + target
					return err
				case ino.IsRegular():
					r, err := fs.ReadInodeData(ino)
					if err != nil {
						return err
					}
					data, err := io.ReadAll(r)
					got[path] = string(data)
					return err
				}
				return nil
			})
			if err != nil || len(issues) != 0 {
				t.Fatalf("walk: %v, %v", issues, err)
			}
			want := map[string]string{
				"hello.txt":        "hello from ext4\n",
				"sub/medium.txt":   string(pattern(100, 3)),
				"sub/deep/big.dat": string(pattern(300000, 5)),
				"frag.dat":         string(fragContents()),
				"short":            "-> hello.txt",
				"long":             "-> sub/deep/" + strings.Repeat("x", 70),
			}
			for i := range 60 {
				want[fmt.Sprintf("sub/file-%03d-with-a-longer-name.txt", i)] = fmt.Sprintf("%d\n", i)
			}
			if len(got) != len(want) {
				t.Errorf("%d files; want %d", len(got), len(want))
			}
			for path, w := range want {
				if got[path] != w {
					t.Errorf("%s: %d bytes that differ from the %d written", path, len(got[path]), len(w))
				}
			}

			res, err := fs.ValidateFS()
			if err != nil || len(res.Issues) != 0 {
				t.Errorf("validate: %v, %v", res.Issues, err)
			}
			var orphans []string
			if _, err := fs.WalkOrphans(true, func(path string, _ *DirEntry, _ *Inode) error {
				orphans = append(orphans, path)
				return nil
			}); err != nil || len(orphans) != 0 {
				t.Errorf("orphans: %v, %v", orphans, err)
			}
		})
	}
}

// extentRoot returns the root of the file's extent tree.
func extentRoot(t *testing.T, ino *Inode) *extentNode {
	t.Helper()
	root, err := parseExtentNode(ino.rawBlock(), 0, maxLogicalBlocks)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestALostExtentLeafIsAMeasuredHole(t *testing.T) {
	t.Parallel()
	data := ext4Fixture(t, "ext4")
	fs := mustOpen(t, data)
	num, ino := findInode(t, fs, "frag.dat")
	root := extentRoot(t, ino)
	if root.depth != 1 || len(root.entries) < 2 {
		t.Fatalf("frag.dat has a tree of depth %d with %d entries; the test needs two leaves", root.depth, len(root.entries))
	}
	// The holes before the first extent are not the leaf's.
	first := int(root.entries[0].first) * fs.blkSize
	second := int(root.entries[1].first) * fs.blkSize
	want := fragContents()

	damaged := bytes.Clone(data)
	damaged[int(root.entries[0].phys)*fs.blkSize+20] ^= 1
	for name, fs := range map[string]*FS{
		"unread":  losing(t, data, fs.blkSize, int(root.entries[0].phys)),
		"altered": mustOpen(t, damaged),
	} {
		ino, err := fs.ReadInode(num)
		if err != nil {
			t.Fatal(err)
		}
		r, err := fs.ReadInodeData(ino)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(r); err == nil || len(got) != first {
			t.Errorf("%s: read %d bytes and %v without a map to record the hole", name, len(got), err)
		}

		got, gaps := fillInode(t, fs, ino)
		if len(got) != len(want) || !bytes.Equal(got[:second], make([]byte, second)) || !bytes.Equal(got[second:], want[second:]) {
			t.Errorf("%s: what follows the hole is not where it belongs", name)
		}
		if len(gaps) != 1 || gaps[0].FileOffset != int64(first) || gaps[0].Length != int64(second-first) {
			t.Errorf("%s: gaps = %v; want the %d bytes the leaf covered", name, gaps, second-first)
		}
	}

	// The last leaf's hole runs to the end of the file.
	last := losing(t, data, fs.blkSize, int(root.entries[len(root.entries)-1].phys))
	start := int(root.entries[len(root.entries)-1].first) * fs.blkSize
	got, gaps := fillInode(t, last, ino)
	if len(got) != len(want) || !bytes.Equal(got[:start], want[:start]) {
		t.Error("the part before the last leaf's hole differs")
	}
	if len(gaps) != 1 || gaps[0].FileOffset != int64(start) || gaps[0].Length != int64(len(want)-start) {
		t.Errorf("gaps = %v; want the rest of the file from %d", gaps, start)
	}
}

// fillInode reads a file with its holes filled and recorded.
func fillInode(t *testing.T, fs *FS, ino *Inode) ([]byte, []ddrescue.Gap) {
	t.Helper()
	var out bytes.Buffer
	discard := func() (io.WriteCloser, string, error) { return nopWriteCloser{io.Discard}, "out.map", nil }
	f, err := ddrescue.Fill(nopWriteCloser{&out}, discard, func(l *ddrescue.GapLog) (io.Reader, error) {
		r, err := fs.ReadInodeData(ino)
		if err != nil {
			return nil, err
		}
		r.Fill(l)
		return r, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), f.Gaps
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// With its root node damaged nothing says where any of the file is, and a file
// of zeros would be evidence of nothing.
func TestADamagedExtentRootIsNotFilled(t *testing.T) {
	t.Parallel()
	data := ext4Fixture(t, "ext4")
	fs := mustOpen(t, data)
	num, _ := findInode(t, fs, "frag.dat")
	data[inodeOffset(fs, num)+40] ^= 0xFF
	fs = mustOpen(t, data)
	ino, err := fs.ReadInode(num)
	if err != nil {
		t.Fatal(err)
	}
	if !ino.BadChecksum {
		t.Error("the inode's checksum still matches")
	}
	r, err := fs.ReadInodeData(ino)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r); len(got) != 0 || !errors.Is(err, errExtentNode) {
		t.Errorf("read %d bytes and %v", len(got), err)
	}
	issues, err := fs.Walk(func(string, *DirEntry, *Inode) error { return nil })
	if err != nil || len(issues) != 1 || issues[0].Path != "frag.dat" {
		t.Errorf("walk issues = %v, %v; want the damaged inode", issues, err)
	}
}

func TestParseExtentNodeRefusesWhatDoesNotFit(t *testing.T) {
	t.Parallel()
	node := func(depth uint16, entries ...[3]uint32) []byte {
		b := make([]byte, 60)
		binary.LittleEndian.PutUint16(b, extentMagic)
		binary.LittleEndian.PutUint16(b[2:], uint16(len(entries)))
		binary.LittleEndian.PutUint16(b[6:], depth)
		for i, e := range entries {
			at := b[12*(i+1):]
			binary.LittleEndian.PutUint32(at, e[0])
			if depth > 0 {
				binary.LittleEndian.PutUint32(at[4:], e[2])
				continue
			}
			binary.LittleEndian.PutUint16(at[4:], uint16(e[1]))
			binary.LittleEndian.PutUint32(at[8:], e[2])
		}
		return b
	}
	for name, tc := range map[string]struct {
		buf []byte
		ok  bool
	}{
		"in order":          {node(0, [3]uint32{10, 5, 100}, [3]uint32{15, 5, 200}), true},
		"index":             {node(1, [3]uint32{10, 0, 100}, [3]uint32{20, 0, 200}), true},
		"overlapping":       {node(0, [3]uint32{10, 5, 100}, [3]uint32{14, 5, 200}), false},
		"before its range":  {node(0, [3]uint32{9, 5, 100}), false},
		"past its range":    {node(0, [3]uint32{98, 5, 100}), false},
		"in the superblock": {node(0, [3]uint32{10, 5, 0}), false},
		"empty extent":      {node(0, [3]uint32{10, 0, 100}), false},
		"too deep":          {node(6, [3]uint32{10, 0, 100}), false},
		"index repeated":    {node(1, [3]uint32{10, 0, 100}, [3]uint32{10, 0, 200}), false},
		"no signature":      {make([]byte, 60), false},
	} {
		if _, err := parseExtentNode(tc.buf, 10, 100); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}

	n, err := parseExtentNode(node(0, [3]uint32{10, maxExtentLen + 4, 100}), 10, 100)
	if err != nil || n.entries[0].count != 4 || n.entries[0].phys != 0 {
		t.Errorf("an extent that was never written = %+v, %v; want 4 blocks with no data", n, err)
	}
}

// Metadata that reads and was altered is found by its checksum, and the copy
// is used.
func TestExt4ChecksumsSendOpenToTheBackups(t *testing.T) {
	t.Parallel()
	sound := ext4Fixture(t, "ext4")
	for name, off := range map[string]int{
		"superblock":       superblockOffset + 48, // the last write, a field nothing else checks
		"group descriptor": 2*1024 + 12,           // its count of free blocks
	} {
		data := bytes.Clone(sound)
		data[off] ^= 1
		fs := mustOpen(t, data)
		var said bool
		for _, d := range fs.Diagnostics() {
			said = said || d.Damage && strings.Contains(d.Text, "backup")
		}
		if !said {
			t.Errorf("%s: diagnostics = %v; want the backup named", name, fs.Diagnostics())
		}
		findInode(t, fs, "sub/deep/big.dat")
	}

	// A sole copy is still used.
	data := bytes.Clone(ext4Fixture(t, "ext4-inline"))
	fs := mustOpen(t, data)
	data[superblockOffset+48] ^= 1
	if len(fs.gds) > 1 {
		clear(data[superblockOffset+int(fs.sb.BlocksPerGroup)*fs.blkSize:][:1024])
	}
	fs = mustOpen(t, data)
	if len(fs.Diagnostics()) != 1 {
		t.Errorf("diagnostics = %v; want one", fs.Diagnostics())
	}
}

func TestMetaBGDescriptorsComeFromTheirCopies(t *testing.T) {
	t.Parallel()
	data := ext4Fixture(t, "ext4-metabg")
	fs := mustOpen(t, data)
	perBlock := fs.blkSize / fs.sb.descSize
	if len(fs.gds) <= perBlock {
		t.Fatalf("%d groups fit in one block of descriptors", len(fs.gds))
	}
	var primary []int
	for n := range int64((len(fs.gds) + perBlock - 1) / perBlock) {
		blk, ok := fs.descriptorBlock(n, 0)
		if !ok {
			t.Fatalf("descriptor block %d has no place", n)
		}
		primary = append(primary, int(blk))
	}
	want := slices.Clone(fs.gds)
	fs = losing(t, data, fs.blkSize, primary...)
	for i, gd := range fs.gds {
		if gd.InodeTable != want[i].InodeTable || gd.InodeBitmap != want[i].InodeBitmap {
			t.Fatalf("group %d = %+v; want %+v", i, gd, want[i])
		}
	}
	if _, ino := findInode(t, fs, "sub/medium.txt"); ino.Size != 100 {
		t.Errorf("medium.txt has %d bytes", ino.Size)
	}
}

func TestADamagedDirectoryBlockIsFoundByItsChecksum(t *testing.T) {
	t.Parallel()
	data := ext4Fixture(t, "ext4")
	i := bytes.Index(data, []byte("file-030-with"))
	if i < 0 {
		t.Fatal("the name is not in the image")
	}
	data[i] = 'g'
	fs := mustOpen(t, data)
	issues, err := fs.Walk(func(string, *DirEntry, *Inode) error { return nil })
	if err != nil || len(issues) != 1 || issues[0].Path != "sub" {
		t.Errorf("issues = %v, %v; want the directory", issues, err)
	}
	findInode(t, fs, "sub/file-031-with-a-longer-name.txt")
}

// The part of an inline file kept as an extended attribute can be lost alone.
func TestInlineFileCutShort(t *testing.T) {
	t.Parallel()
	data := ext4Fixture(t, "ext4-inline")
	fs := mustOpen(t, data)
	num, ino := findInode(t, fs, "sub/medium.txt")
	if ino.Flags&InodeFlagInline == 0 {
		t.Fatal("medium.txt is not stored in its inode")
	}
	clear(data[inodeOffset(fs, num)+int(inodeRawMinSize)+32:][:4]) // the attributes' signature
	fs = mustOpen(t, data)
	if ino, _ = fs.ReadInode(num); ino == nil {
		t.Fatal("the inode did not read")
	}
	r, err := fs.ReadInodeData(ino)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if !errors.Is(err, errInlineCut) || !bytes.Equal(got, pattern(100, 3)[:inlineBlockSize]) {
		t.Errorf("read %d bytes and %v; want the first %d and an error", len(got), err, inlineBlockSize)
	}
}

func TestExtendedTimes(t *testing.T) {
	t.Parallel()
	raw := make([]byte, 256)
	binary.LittleEndian.PutUint16(raw, ModeIFREG)
	binary.LittleEndian.PutUint32(raw[16:], 0x80000000) // mtime
	binary.LittleEndian.PutUint16(raw[128:], 32)
	binary.LittleEndian.PutUint32(raw[0x88:], 123456789<<2|1)
	ino, err := parseInode(raw, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := ino.MTime.UTC().Format("2006-01-02T15:04:05.000000000"); got != "2038-01-19T03:14:08.123456789" {
		t.Errorf("mtime = %s", got)
	}
}
