package extfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testfixture"
)

func mustOpen(t *testing.T, data []byte) *FS {
	t.Helper()
	fs, err := Open(bytes.NewReader(data), 0)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

// losing opens the image with the given blocks unrecovered.
func losing(t *testing.T, data []byte, blkSize int, blocks ...int) *FS {
	t.Helper()
	slices.Sort(blocks)
	var m []ddrescue.Block
	var pos int64
	add := func(end int64, status ddrescue.BlockStatus) {
		if end > pos {
			m = append(m, ddrescue.Block{Offset: pos, Size: end - pos, Status: status})
			pos = end
		}
	}
	for _, b := range blocks {
		add(int64(b*blkSize), ddrescue.BlockStatusFinished)
		add(int64((b+1)*blkSize), ddrescue.BlockStatusFailedBlockBadSectors)
	}
	add(int64(len(data)), ddrescue.BlockStatusFinished)
	r, err := ddrescue.NewReader(bytes.NewReader(data), m)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := Open(r, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func inodeOffset(fs *FS, num uint32) int {
	return int(fs.gds[(num-1)/fs.sb.InodesPerGroup].InodeTable)*fs.blkSize +
		int((num-1)%fs.sb.InodesPerGroup)*int(fs.sb.InodeSize)
}

func findInode(t *testing.T, fs *FS, path string) (num uint32, ino *Inode) {
	t.Helper()
	if _, err := fs.Walk(func(p string, e *DirEntry, i *Inode) error {
		if p == path {
			num, ino = e.Inode, i
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if num == 0 {
		t.Fatalf("no %s in the fixture", path)
	}
	return num, ino
}

func dirBlock(blkSize int, name string, inode uint32) []byte {
	b := make([]byte, blkSize)
	binary.LittleEndian.PutUint32(b, inode)
	binary.LittleEndian.PutUint16(b[4:], uint16(blkSize))
	b[6] = byte(len(name))
	b[7] = byte(FileTypeRegular)
	copy(b[8:], name)
	return b
}

// One lost block of a directory costs only the entries in it.
func TestADirectoryIsReadPastALostBlock(t *testing.T) {
	t.Parallel()
	data := testfixture.Bytes(t, "testdata/disk.img.gz")
	fs := mustOpen(t, data)
	num, dir := findInode(t, fs, "testdir")
	file, big := findInode(t, fs, "big.dat")
	// Two of big.dat's blocks become the directory's second and third.
	bs := fs.blkSize
	for i, name := range []string{"lost", "kept"} {
		phys := big.Block[i]
		copy(data[int(phys)*bs:], dirBlock(bs, name, file))
		binary.LittleEndian.PutUint32(data[inodeOffset(fs, num)+40+(i+1)*4:], phys)
	}
	binary.LittleEndian.PutUint32(data[inodeOffset(fs, num)+4:], uint32(3*bs))
	_ = dir

	names := func(fs *FS) (string, error) {
		_, ino := findInode(t, fs, "testdir")
		entries, err := fs.ReadDir(ino, false)
		var out []string
		for _, e := range entries {
			out = append(out, e.Name)
		}
		return strings.Join(out, " "), err
	}
	if got, err := names(mustOpen(t, data)); got != ". .. lost kept" || err != nil {
		t.Fatalf("the whole directory = %q, %v", got, err)
	}
	got, err := names(losing(t, data, bs, int(big.Block[0])))
	if got != ". .. kept" {
		t.Errorf("entries = %q; want the ones after the lost block too", got)
	}
	var dre *DirReadError
	if !errors.As(err, &dre) || dre.Lost != int64(bs) || dre.Recovered != int64(2*bs) {
		t.Errorf("error = %v; want one block lost and two recovered", err)
	}
}

// A size no volume could hold does not make a directory read run long, or
// report each block it does not have.
func TestADirectorySizeIsBounded(t *testing.T) {
	t.Parallel()
	data := testfixture.Bytes(t, "testdata/disk.img.gz")
	fs := mustOpen(t, data)
	_, dir := findInode(t, fs, "testdir")
	dir.Size = 1 << 32
	entries, err := fs.ReadDir(dir, false)
	if len(entries) != 2 || err == nil {
		t.Errorf("%d entries, %v; want the two there are and an error", len(entries), err)
	}
	if err != nil && len(err.Error()) > 400 {
		t.Errorf("the error is %d bytes long", len(err.Error()))
	}
}

// The descriptor table is taken from the backup for each descriptor the primary
// copy does not give, whether it is unreadable or reads as zeros.
func TestGroupDescriptorsComeFromTheBackup(t *testing.T) {
	t.Parallel()
	data := testfixture.Bytes(t, "testdata/backup.img.gz")
	fs := mustOpen(t, data)
	if len(fs.gds) < 2 {
		t.Fatalf("the fixture has %d groups; want at least 2", len(fs.gds))
	}
	want := slices.Clone(fs.gds)
	gdt := (int(fs.sb.FirstDataBlock) + 1) * fs.blkSize
	backup := gdt + int(fs.sb.BlocksPerGroup)*fs.blkSize

	for _, tc := range []struct {
		name   string
		damage func([]byte)
	}{
		{"zeroed table", func(b []byte) { clear(b[gdt : gdt+fs.blkSize]) }},
		{"one impossible descriptor", func(b []byte) { binary.LittleEndian.PutUint32(b[gdt+8:], 0x7fffffff) }},
		{"each copy lost a different one", func(b []byte) {
			clear(b[gdt : gdt+groupDescriptorSize])
			clear(b[backup+groupDescriptorSize : backup+2*groupDescriptorSize])
		}},
	} {
		img := bytes.Clone(data)
		tc.damage(img)
		got := mustOpen(t, img)
		if !slices.Equal(got.gds, want) {
			t.Errorf("%s: descriptors = %+v; want %+v", tc.name, got.gds, want)
		}
		if len(got.Diagnostics()) == 0 {
			t.Errorf("%s: nothing says the backup was used", tc.name)
		}
		findInode(t, got, "hello.txt")
	}
	if got := losing(t, data, fs.blkSize, gdt/fs.blkSize); !slices.Equal(got.gds, want) {
		t.Errorf("unreadable table: descriptors = %+v; want %+v", got.gds, want)
	}
}

func TestSuperblockGroupSizesAreBounded(t *testing.T) {
	t.Parallel()
	data := testfixture.Bytes(t, "testdata/disk.img.gz")
	for name, off := range map[string]int{"blocks": 32, "inodes": 40} {
		sb := bytes.Clone(data[1024:2048])
		binary.LittleEndian.PutUint32(sb[off:], 8193)
		if _, err := parseSuperblock(sb); err == nil {
			t.Errorf("accepted 8193 %s per group, which a 1 KiB bitmap cannot cover", name)
		}
	}
}

// With the root directory's block lost, every file is still found by its inode.
func TestWalkOrphans(t *testing.T) {
	t.Parallel()
	data := testfixture.Bytes(t, "testdata/disk.img.gz")
	fs := mustOpen(t, data)
	hello, _ := findInode(t, fs, "hello.txt")
	list := func(fs *FS, free bool) map[string]uint32 {
		got := map[string]uint32{}
		if _, err := fs.WalkOrphans(free, func(p string, e *DirEntry, _ *Inode) error {
			got[p] = e.Inode
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := list(fs, false); len(got) != 0 {
		t.Errorf("the sound volume has orphans: %v", got)
	}

	root, err := fs.ReadInode(RootInodeNum)
	if err != nil {
		t.Fatal(err)
	}
	got := list(losing(t, data, fs.blkSize, int(root.Block[0])), false)
	var files int
	for p, num := range got {
		if strings.HasSuffix(p, ".bin") {
			files++
		}
		if num == RootInodeNum {
			t.Error("the root directory is listed as an orphan")
		}
	}
	if files != 2 {
		t.Errorf("orphans = %v; want the volume's two files", got)
	}

	// An orphaned directory gives its files their names back. The entry goes in
	// the block of the root, whose own inode is then lost.
	img := bytes.Clone(data)
	num, dir := findInode(t, fs, "testdir")
	blk := img[int(dir.Block[0])*fs.blkSize:][:fs.blkSize]
	binary.LittleEndian.PutUint16(blk[12+4:], 12) // ".." no longer fills the block
	entry := dirBlock(fs.blkSize-24, "named.txt", hello)
	copy(blk[24:], entry)
	clear(img[int(root.Block[0])*fs.blkSize:][:fs.blkSize])
	paths := list(mustOpen(t, img), false)
	var found bool
	for p, n := range paths {
		if n == hello {
			found = strings.HasPrefix(p, "inode-") && strings.HasSuffix(p, "/named.txt")
		}
	}
	if !found {
		t.Errorf("orphans = %v; want inode %d named by directory %d", paths, hello, num)
	}
}

// An inode marked free is an orphan only when asked for.
func TestWalkOrphansWithFreeInodes(t *testing.T) {
	t.Parallel()
	data := testfixture.Bytes(t, "testdata/disk.img.gz")
	fs := mustOpen(t, data)
	hello, ino := findInode(t, fs, "hello.txt")
	const free = 900
	copy(data[inodeOffset(fs, free):], data[inodeOffset(fs, hello):][:fs.sb.InodeSize])
	fs = mustOpen(t, data)
	for _, include := range []bool{false, true} {
		var found bool
		if _, err := fs.WalkOrphans(include, func(_ string, e *DirEntry, i *Inode) error {
			found = found || e.Inode == free && i.Size == ino.Size
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if found != include {
			t.Errorf("includeFree %t: found the free inode = %t", include, found)
		}
	}
}
