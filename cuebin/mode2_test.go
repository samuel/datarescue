package cuebin

import (
	"bytes"
	"io"
	"slices"
	"testing"

	"samuelks.com/datarescue/cdrom"
	"samuelks.com/datarescue/internal/testcd"
	"samuelks.com/datarescue/internal/testiso"
	"samuelks.com/datarescue/iso"
)

const rawSS = cdrom.RawSectorSize

func oneTrack(mode string) []CueTrack {
	return []CueTrack{{Number: 1, Mode: mode, Indices: []Index{{Number: 1}}}}
}

func verifyImage(t *testing.T, img []byte, mode, mapText string) *VerifyResult {
	t.Helper()
	vr, err := VerifyBIN(openSource(t, writeBin(t, img), mapText), oneTrack(mode))
	if err != nil {
		t.Fatal(err)
	}
	return vr
}

func export(t *testing.T, img []byte, mode string) []byte {
	t.Helper()
	var out bytes.Buffer
	if _, err := ExtractDataTrack(bytes.NewReader(img), nil, 0, int64(len(img)/rawSS), mode, rawSS, &out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestVerifyMode2(t *testing.T) {
	t.Parallel()
	sound := testiso.BuildXA()
	damaged := func(offs ...int) []byte {
		img := bytes.Clone(sound)
		for _, off := range offs {
			img[off] ^= 0xFF
		}
		return img
	}
	const form1, form2 = testiso.BigLBA * rawSS, testiso.VideoLBA * rawSS
	for _, tt := range []struct {
		name string
		img  []byte
		want int64
	}{
		{"sound", sound, 0},
		{"Form 1 data", damaged(form1 + 100), 1},
		{"Form 2 data", damaged(form2 + 2300), 1},
		{"subheader", damaged(form1 + 17), 1},
	} {
		for _, mode := range []string{"MODE2/2352", "MODE1/2352"} {
			vr := verifyImage(t, tt.img, mode, "")
			if vr.BadEDC != tt.want || vr.BadSync != 0 || vr.BadMSF != 0 {
				t.Errorf("%s as %s: edc=%d sync=%d msf=%d; want %d bad EDC",
					tt.name, mode, vr.BadEDC, vr.BadSync, vr.BadMSF, tt.want)
			}
		}
	}
}

// Mode 2 without subheaders has nothing to check, whatever its data looks like.
func TestVerifyFormlessMode2(t *testing.T) {
	t.Parallel()
	img := testcd.MODE1(testiso.Build(), 0)
	for lba := range testiso.Sectors {
		sec := img[lba*rawSS : (lba+1)*rawSS]
		sec[15] = 2
		for i := 16; i < rawSS; i++ {
			sec[i] = byte(i * 7)
		}
	}
	// This one could pass for a subheader.
	copy(img[5*rawSS+16:], bytes.Repeat([]byte{' '}, 100))
	if vr := verifyImage(t, img, "MODE2/2352", ""); vr.BadEDC != 0 {
		t.Errorf("BadEDC = %d; want 0 on a disc that records none", vr.BadEDC)
	}
	if out := export(t, img, "MODE2/2352"); len(out) != testiso.Sectors*2336 {
		t.Errorf("exported %d bytes; want all 2336 of each sector", len(out))
	}
}

// A sector the rip filled with zeros agrees with its own EDC of zero, which
// says nothing about the map.
func TestZeroFilledSectorsAreNotAStaleMap(t *testing.T) {
	t.Parallel()
	for mode, img := range map[string][]byte{
		"MODE1/2352": testcd.MODE1(testiso.Build(), 0),
		"MODE2/2352": testiso.BuildXA(),
	} {
		clear(img[3*rawSS : 4*rawSS])
		vr := verifyImage(t, img, mode, mapText(int64(len(img)), rawSS, 3))
		if vr.EDCGoodMapBad != 0 || vr.BadMap != 1 {
			t.Errorf("%s: goodMapBad=%d badMap=%d; want 0 and 1", mode, vr.EDCGoodMapBad, vr.BadMap)
		}
	}
}

func TestFilesystemInMode2(t *testing.T) {
	t.Parallel()
	img := testiso.BuildXA()
	src := openSource(t, writeBin(t, img), mapText(int64(len(img)), rawSS, testiso.VideoLBA+1))
	tracks := oneTrack("MODE2/2352")
	vr, err := VerifyBIN(src, tracks)
	if err != nil {
		t.Fatal(err)
	}
	fsr := checkFilesystem(t, src, tracks, vr)
	if fsr.Type != FSISO9660 || len(fsr.Files) != 3 || fsr.AffectedFiles != 1 {
		t.Fatalf("type %s, %d files, %d affected; want ISO 9660, 3 and 1", fsr.Type, len(fsr.Files), fsr.AffectedFiles)
	}
	fe := fsr.Files[2]
	if fe.StartLBA != testiso.VideoLBA || fe.EndLBA != testiso.XASectors || !slices.Equal(fe.BadSectors, []int64{testiso.VideoLBA + 1}) {
		t.Errorf("%+v; want sectors %d-%d with one bad", fe, testiso.VideoLBA, testiso.XASectors)
	}
}

func TestExportMode2(t *testing.T) {
	t.Parallel()
	disc := testiso.BuildXA()
	form1, form2 := disc[:testiso.VideoLBA*rawSS], disc[testiso.VideoLBA*rawSS:]

	// All Form 1 is an ordinary ISO image, with empty Form 2 padding or not,
	// and even when the cue sheet calls it Mode 1.
	padded := slices.Concat(form1, testcd.Mode2Form2(make([]byte, testcd.Form2DataSize), testiso.Sectors))
	for _, mode := range []string{"MODE2/2352", "MODE1/2352"} {
		if got := export(t, form1, mode); len(got) != testiso.Sectors*2048 {
			t.Errorf("%s: Form 1 exports as %d bytes; want 2048 a sector", mode, len(got))
		}
		got := export(t, padded, mode)
		if len(got) != (testiso.Sectors+1)*2048 {
			t.Fatalf("%s: padded Form 1 exports as %d bytes; want 2048 a sector", mode, len(got))
		}
		if _, err := iso.OpenReaderWithSectorSize(bytes.NewReader(got), 2048); err != nil {
			t.Errorf("%s: the exported ISO does not open: %v", mode, err)
		}
	}
	if got := export(t, form2, "MODE2/2352"); !bytes.Equal(got, testiso.VideoData()) {
		t.Errorf("Form 2 exports as %d bytes; want its %d", len(got), len(testiso.VideoData()))
	}

	// A track holding both keeps everything, and still opens.
	r, err := iso.OpenReader(bytes.NewReader(export(t, disc, "MODE2/2352")))
	if err != nil {
		t.Fatal(err)
	}
	e, err := r.Lookup("/" + testiso.VideoName)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(r.OpenFile(e)); err != nil || !bytes.Equal(got, testiso.VideoData()) {
		t.Errorf("%s: %d bytes, %v; want its data", testiso.VideoName, len(got), err)
	}
}
