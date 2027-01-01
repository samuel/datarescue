package cuebin

import (
	"path/filepath"
	"testing"

	"samuelks.com/datarescue/internal/testapm"
	"samuelks.com/datarescue/internal/testcd"
	"samuelks.com/datarescue/internal/testfixture"
	"samuelks.com/datarescue/internal/testiso"
)

// An enhanced music CD has its filesystems in the second session, after the
// audio. Here it is a hybrid one.
func TestCheckFilesystemsInALaterSession(t *testing.T) {
	t.Parallel()
	const start, lost = 300, 300 + testiso.BigLBA + 1
	vol := testfixture.Bytes(t, filepath.Join("..", "hfs", "testdata", "disk.img.gz"))
	img := append(make([]byte, start*testiso.RawSectorSize),
		testcd.MODE1(testapm.Hybrid(testiso.BuildSession(start), vol), start)...)
	mapText := testiso.Damage(img, testiso.RawSectorSize, lost)
	tracks := []CueTrack{
		{Number: 1, Mode: "AUDIO", Indices: []Index{{Number: 1}}, LeadOut: &MSF{S: 2}},
		{Number: 2, Mode: "MODE1/2352", Indices: []Index{{Number: 1, Position: MSF{S: 4}}}},
	}
	src := openSource(t, writeBin(t, img), mapText)
	vr, err := VerifyBIN(src, tracks)
	if err != nil {
		t.Fatal(err)
	}
	all := CheckFilesystems(src, tracks, vr)
	if len(all) != 2 || all[0].Type != FSISO9660 || all[1].Type != FSHFS {
		t.Fatalf("found %d filesystems, the first %s with issues %v", len(all), all[0].Type, all[0].Issues)
	}
	for _, res := range all {
		if len(res.Files) == 0 || len(res.Issues) != 0 || res.MissingSectors != 0 {
			t.Errorf("%s: %d files, issues %v, %d missing", res.Type, len(res.Files), res.Issues, res.MissingSectors)
		}
		for i := range res.Files {
			if f := &res.Files[i]; f.StartLBA < start && f.EndLBA > 0 {
				t.Errorf("%s: %s at sector %d, before the session", res.Type, f.Path, f.StartLBA)
			}
		}
	}
	for _, f := range all[0].Files {
		if hit := f.Path == "/"+testiso.BigName; f.Affected() != hit || hit && f.BadSectors[0] != lost {
			t.Errorf("%s: bad sectors %v", f.Path, f.BadSectors)
		}
	}
}

func TestDataTrackPastTheEndOfTheBIN(t *testing.T) {
	t.Parallel()
	tracks := []CueTrack{
		{Number: 1, Mode: "AUDIO", Indices: []Index{{Number: 1}}},
		{Number: 2, Mode: "MODE1/2352", Indices: []Index{{Number: 1, Position: MSF{S: 4}}}},
	}
	src := openSource(t, writeBin(t, make([]byte, 100*testiso.RawSectorSize)), "")
	if res := checkFilesystem(t, src, tracks, nil); !hasIssue(res.Issues, "past the end of the BIN") {
		t.Errorf("issues = %v", res.Issues)
	}
}
