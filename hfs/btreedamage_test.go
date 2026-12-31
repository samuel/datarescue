package hfs

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
	"testing/iotest"

	"samuelks.com/datarescue/internal/testfixture"
)

// Without the catalog's header nothing says where the leaves begin, but they
// can all be found by looking.
func TestALostCatalogHeaderDoesNotLoseTheVolume(t *testing.T) {
	t.Parallel()
	data := testfixture.Bytes(t, testImagePath)
	sound, err := openBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	want, _, err := sound.List()
	if err != nil {
		t.Fatal(err)
	}
	header := sound.AllocBlockOffset(uint32(sound.MDB.CatalogFileExtentsRecord[0].StartBlock))
	zeroed := bytes.Clone(data)
	clear(zeroed[header:][:logicalBlockSize])
	for name, r := range map[string]io.ReaderAt{
		"unreadable": damaged(t, data, [2]int64{header, logicalBlockSize}),
		"zeroed":     bytes.NewReader(zeroed),
	} {
		v, err := Open(r, 0, int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		got, issues, err := v.List()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != len(want) || len(issues) == 0 {
			t.Errorf("%s: %d entries and issues %v; want %d entries and an issue", name, len(got), issues, len(want))
		}
	}
}

// overflowVolume is a volume holding nothing but an extents overflow file with
// three leaves of one record each, for files 101 to 103.
func overflowVolume() ([]byte, MDB) {
	const n = logicalBlockSize
	data := make([]byte, 5*n)
	head := data[14:]
	data[8] = byte(BTreeNodeTypeHeader)
	binary.BigEndian.PutUint32(head[6:], 3)  // leaf records
	binary.BigEndian.PutUint32(head[10:], 1) // first leaf
	binary.BigEndian.PutUint32(head[14:], 3) // last leaf
	binary.BigEndian.PutUint16(head[18:], n)
	binary.BigEndian.PutUint32(head[22:], 5)
	leaf := BTreeNodeTypeLeaf
	for i := range 3 {
		node := data[(i+1)*n:][:n]
		if i < 2 {
			binary.BigEndian.PutUint32(node, uint32(i+2))
		}
		node[8] = byte(leaf)
		binary.BigEndian.PutUint16(node[10:], 1)
		node[14] = extentKeyLength
		binary.BigEndian.PutUint32(node[16:], uint32(101+i))
		binary.BigEndian.PutUint16(node[20:], 5)
		binary.BigEndian.PutUint16(node[22:], 2)
		binary.BigEndian.PutUint16(node[24:], 1)
		binary.BigEndian.PutUint16(node[n-2:], 14)
	}
	m := MDB{AllocationBlockSize: n, AllocationBlocks: 5, ExtentsFileSize: 5 * n}
	m.ExtentsRecord[0] = ShortExtent{BlockCount: 5}
	return data, m
}

// A bad leaf costs its own records and none of those after it. Whether records
// may be missing decides if a short fork can be filled.
func TestADamagedOverflowFileIsSearched(t *testing.T) {
	t.Parallel()
	const n = logicalBlockSize
	for _, tc := range []struct {
		name    string
		damage  func([]byte)
		lost    int64 // node that will not read, 0 for none
		files   int
		partial bool
		diag    bool
	}{
		{name: "sound", files: 3},
		{name: "unreadable leaf", lost: 2, files: 2, partial: true, diag: true},
		{name: "cut chain", damage: func(b []byte) { clear(b[n : n+4]) }, files: 3, diag: true},
		{name: "looping chain", damage: func(b []byte) { b[2*n+3] = 1 }, files: 3, diag: true},
		{name: "lost header", damage: func(b []byte) { clear(b[:n]) }, files: 3, partial: true, diag: true},
		{name: "malformed record", damage: func(b []byte) { b[2*n+14] = 9 }, files: 2, partial: true, diag: true},
	} {
		data, mdb := overflowVolume()
		if tc.damage != nil {
			tc.damage(data)
		}
		var r io.ReaderAt = bytes.NewReader(data)
		if tc.lost > 0 {
			r = damaged(t, data, [2]int64{tc.lost * n, n})
		}
		v := &Volume{r: r, MDB: mdb}
		got, err := v.extentsOverflow()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(got) != tc.files || v.overflowPartial != tc.partial {
			t.Errorf("%s: %d records, partial %t; want %d, %t", tc.name, len(got), v.overflowPartial, tc.files, tc.partial)
		}
		if diag := len(v.Diagnostics()) > 0; diag != tc.diag {
			t.Errorf("%s: reported = %t; want %t", tc.name, diag, tc.diag)
		}
	}
}

// A full 4 GiB volume has allocation blocks a little over 64 KiB. They are read
// in pieces, and a bad sector in one costs that sector.
func TestAllocationBlocksOver64KiB(t *testing.T) {
	t.Parallel()
	const blockSize = 66048
	mdb := MDB{AllocationBlockSize: blockSize, AllocationBlocks: 0xFFFF}
	if err := validateMDB(&mdb); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 3*blockSize)
	for i := range data {
		data[i] = byte(i%251) + 1
	}
	ref := ForkRef{CNID: 20, Size: 2*blockSize + 100}
	ref.Extents[0] = Extent{StartBlock: 0, BlockCount: 3}
	mdb.AllocationBlocks = 3

	read := func(r io.ReaderAt) ([]byte, error) {
		fr, err := (&Volume{r: r, MDB: mdb}).OpenFork(ref)
		if err != nil {
			t.Fatal(err)
		}
		// One byte at a time, so nothing the reader is holding when it fails
		// can be dropped unnoticed.
		return io.ReadAll(iotest.OneByteReader(fr))
	}
	if got, err := read(bytes.NewReader(data)); err != nil || !bytes.Equal(got, data[:ref.Size]) {
		t.Errorf("read %d bytes, %v; want the whole fork", len(got), err)
	}
	const hole = blockSize + 40*logicalBlockSize
	if got, err := read(damaged(t, data, [2]int64{hole, logicalBlockSize})); err == nil || !bytes.Equal(got, data[:hole]) {
		t.Errorf("read %d bytes, %v; want the %d before the hole and an error", len(got), err, hole)
	}
}
