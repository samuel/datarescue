package iso

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"samuelks.com/datarescue/internal/testcd"
)

func TestUserData(t *testing.T) {
	t.Parallel()
	want := make([]byte, 5*UserDataSize)
	for i := range want {
		want[i] = byte(i%251) + 1
	}
	mode2 := testcd.Mode2Form1(want, 0)
	var short []byte
	for i := 0; i < len(mode2); i += RawSectorSize {
		short = append(short, mode2[i+16:i+RawSectorSize]...)
	}
	for _, tc := range []struct {
		img  []byte
		geom Geometry
	}{
		{want, geometries[0]},
		{testcd.MODE1(want, 0), geometries[1]},
		{mode2, geometries[2]},
		{short, geometries[3]},
	} {
		u := UserData{Image: bytes.NewReader(tc.img), Geometry: tc.geom}
		if got := u.Size(int64(len(tc.img))); got != int64(len(want)) {
			t.Errorf("%+v: size = %d; want %d", tc.geom, got, len(want))
		}
		got := make([]byte, 5000)
		if n, err := u.ReadAt(got, 1000); err != nil || n != len(got) || !bytes.Equal(got, want[1000:6000]) {
			t.Errorf("%+v: read %d bytes, %v; want the payload", tc.geom, n, err)
		}
		if n, err := u.ReadAt(got, int64(len(want))-10); n != 10 || !errors.Is(err, io.EOF) {
			t.Errorf("%+v: read at the end = %d, %v; want 10, EOF", tc.geom, n, err)
		}
	}
}

// 2048 bytes of a Form 2 sector are not its data.
func TestUserDataRefusesForm2(t *testing.T) {
	t.Parallel()
	img := testcd.Mode2Form1(make([]byte, UserDataSize), 0)
	img = append(img, testcd.Mode2Form2([]byte("video"), 1)...)
	u := UserData{Image: bytes.NewReader(img), Geometry: geometries[2]}
	n, err := u.ReadAt(make([]byte, 3000), 0)
	if n != UserDataSize || !errors.Is(err, ErrSectorForm) {
		t.Errorf("read %d bytes, %v; want the first sector and ErrSectorForm", n, err)
	}
}
