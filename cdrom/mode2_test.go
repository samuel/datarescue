package cdrom

import (
	"bytes"
	"errors"
	"testing"

	"samuelks.com/datarescue/internal/testcd"
)

func TestForm1Data(t *testing.T) {
	t.Parallel()
	want := bytes.Repeat([]byte{7}, DataSectorSize)
	raw := testcd.Mode2Form1(want, 0)
	if got, err := form1Data(raw); err != nil || !bytes.Equal(got, want) {
		t.Errorf("Form 1: %d bytes, %v; want its data", len(got), err)
	}
	if _, err := form1Data(testcd.Mode2Form2(want, 0)); !errors.Is(err, errNotForm1) {
		t.Errorf("Form 2: %v; want errNotForm1", err)
	}
	if _, err := form1Data(testcd.MODE1(want, 0)); !errors.Is(err, errNotMode2) {
		t.Errorf("Mode 1: %v; want errNotMode2", err)
	}
	for name, raw := range map[string][]byte{"Mode 1": testcd.MODE1(want, 0), "Mode 2 Form 1": raw} {
		if got, err := userData(raw); err != nil || !bytes.Equal(got, want) {
			t.Errorf("userData of %s: %d bytes, %v; want its data", name, len(got), err)
		}
	}
	if _, err := userData(make([]byte, RawSectorSize)); !errors.Is(err, errNotData) {
		t.Errorf("userData of audio: %v; want errNotData", err)
	}
	if got := SectorMode(raw); got != Mode2 {
		t.Errorf("SectorMode = %d; want 2", got)
	}
	if got := SectorMode(make([]byte, RawSectorSize)); got != 0 {
		t.Errorf("SectorMode of a sector with no header = %d; want 0", got)
	}
}
