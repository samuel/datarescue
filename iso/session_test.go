package iso_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/testiso"
	"samuelks.com/datarescue/iso"
)

const sessionStart = 300

func bigFile(t *testing.T, r *iso.Reader) iso.DirEntry {
	t.Helper()
	e, err := r.Lookup(testiso.BigName)
	if err != nil {
		t.Fatalf("%v; issues %v", err, r.Issues())
	}
	return e
}

func checkBig(t *testing.T, r *iso.Reader) {
	t.Helper()
	e := bigFile(t, r)
	if got, err := io.ReadAll(r.OpenFile(e)); err != nil || !bytes.Equal(got, testiso.BigData()) {
		t.Errorf("OpenFile: %d bytes, %v", len(got), err)
	}
	got := make([]byte, testiso.BigSize)
	if _, err := r.OpenFileAt(e).ReadAt(got, 0); err != nil || !bytes.Equal(got, testiso.BigData()) {
		t.Errorf("OpenFileAt: %v", err)
	}
	if issues := r.Issues(); len(issues) != 0 {
		t.Errorf("issues: %v", issues)
	}
}

// The addresses in a later session count from the start of the disc, whether
// the image holds the whole disc or that session alone.
func TestLaterSession(t *testing.T) {
	t.Parallel()
	session := testiso.BuildSession(sessionStart)
	disc := append(make([]byte, sessionStart*testiso.SectorSize), session...)

	r, err := iso.OpenSession(bytes.NewReader(disc), testiso.SectorSize, sessionStart)
	if err != nil {
		t.Fatal(err)
	}
	checkBig(t, r)
	if r.FirstSector() != 0 || r.End() != sessionStart+testiso.Sectors {
		t.Errorf("whole disc: first sector %d, end %d", r.FirstSector(), r.End())
	}

	r, err = iso.OpenReader(bytes.NewReader(session))
	if err != nil {
		t.Fatal(err)
	}
	checkBig(t, r)
	if r.FirstSector() != sessionStart || r.End() != testiso.Sectors {
		t.Errorf("session alone: first sector %d, end %d", r.FirstSector(), r.End())
	}
	if off, _ := r.ExtentBytes(bigFile(t, r).Extents[0]); off != testiso.BigLBA*testiso.SectorSize {
		t.Errorf("ExtentBytes = %d; want the offset in the image", off)
	}
}

// Some writers count the volume's size from the start of its session.
func TestLaterSessionWithARelativeSize(t *testing.T) {
	t.Parallel()
	session := testiso.BuildSession(sessionStart)
	binary.LittleEndian.PutUint32(session[16*testiso.SectorSize+80:], testiso.Sectors)
	r, err := iso.OpenReader(bytes.NewReader(session))
	if err != nil {
		t.Fatal(err)
	}
	checkBig(t, r)
	if r.End() != testiso.Sectors {
		t.Errorf("end = %d; want %d", r.End(), testiso.Sectors)
	}
}

// With the root directory lost the path table gives the addresses.
func TestLaterSessionFromThePathTable(t *testing.T) {
	t.Parallel()
	const table, root = 17, 18
	session := testiso.BuildSession(sessionStart)
	pvd := session[16*testiso.SectorSize:]
	binary.LittleEndian.PutUint32(pvd[132:], 10)
	binary.LittleEndian.PutUint32(pvd[140:], sessionStart+table)
	rec := session[table*testiso.SectorSize:][:testiso.SectorSize]
	clear(rec)
	rec[0], rec[6] = 1, 1
	binary.LittleEndian.PutUint32(rec[2:], sessionStart+root)
	r, err := iso.OpenReader(lossy(t, session, root))
	if err != nil {
		t.Fatal(err)
	}
	if r.FirstSector() != sessionStart {
		t.Errorf("first sector = %d; want %d", r.FirstSector(), sessionStart)
	}
}

// A disc written over several sessions leads back to files in the earlier ones,
// which an image of the last one does not hold.
func TestFileInAnEarlierSession(t *testing.T) {
	t.Parallel()
	session := testiso.BuildSession(sessionStart)
	old := binary.LittleEndian.AppendUint32(nil, sessionStart+testiso.BigLBA)
	at := bytes.Index(session[18*testiso.SectorSize:], old) + 18*testiso.SectorSize
	binary.LittleEndian.PutUint32(session[at:], 50)

	r, err := iso.OpenReader(bytes.NewReader(session))
	if err != nil {
		t.Fatal(err)
	}
	e := bigFile(t, r)
	if n, err := io.Copy(io.Discard, r.OpenFile(e)); n != 0 || !errors.Is(err, iso.ErrEarlierSession) {
		t.Errorf("OpenFile: %d bytes, %v", n, err)
	}
	if n, err := r.OpenFileAt(e).ReadAt(make([]byte, 100), 5000); n != 0 || !errors.Is(err, iso.ErrEarlierSession) {
		t.Errorf("OpenFileAt: %d bytes, %v", n, err)
	}

	// The whole disc has it.
	disc := append(make([]byte, sessionStart*testiso.SectorSize), session...)
	copy(disc[50*testiso.SectorSize:], testiso.BigData())
	if r, err = iso.OpenSession(bytes.NewReader(disc), testiso.SectorSize, sessionStart); err != nil {
		t.Fatal(err)
	}
	checkBig(t, r)
}

// A lost root on an ordinary disc says nothing about sessions.
func TestALostRootIsNotALaterSession(t *testing.T) {
	t.Parallel()
	r, err := iso.OpenReader(lossy(t, testiso.Build(), 18))
	if err != nil {
		t.Fatal(err)
	}
	if r.FirstSector() != 0 {
		t.Errorf("first sector = %d; want 0", r.FirstSector())
	}
}

// lossy reads img through a map that leaves one sector unrecovered.
func lossy(t *testing.T, img []byte, lost int64) io.ReaderAt {
	t.Helper()
	const ss = testiso.SectorSize
	ra, err := ddrescue.NewReader(bytes.NewReader(img), []ddrescue.Block{
		{Offset: 0, Size: lost * ss, Status: ddrescue.BlockStatusFinished},
		{Offset: lost * ss, Size: ss, Status: ddrescue.BlockStatusFailedBlockBadSectors},
		{Offset: (lost + 1) * ss, Size: int64(len(img)) - (lost+1)*ss, Status: ddrescue.BlockStatusFinished},
	})
	if err != nil {
		t.Fatal(err)
	}
	return ra
}
