package main

import (
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testarchive"
	"samuelks.com/datarescue/internal/testout"
)

// A file from a damaged compressed segment is reported as not what the medium
// recorded, with the range in doubt, whatever its map says.
func TestExtractReportsBytesInDoubt(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.zip")
	if code := runExtract([]string{"-format", "zip", "-o", out, damagedArchive(t)}); code != subcmd.ExitDegraded {
		t.Fatalf("exit %d, want %d", code, subcmd.ExitDegraded)
	}
	report := testarchive.Zip(t, out)["datarescue-report.txt"].Data
	for _, want := range []string{"may be wrong", "not what the medium records"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report does not say %q:\n%s", want, report)
		}
	}
}

func TestVerifyNamesFilesInDoubt(t *testing.T) {
	var code int
	text := testout.CaptureStdout(t, func() { code = runVerify([]string{damagedArchive(t)}) })
	if code != subcmd.ExitDegraded {
		t.Errorf("exit %d, want %d", code, subcmd.ExitDegraded)
	}
	if !strings.Contains(text, " damaged, ") || strings.Contains(text, " 0 damaged, ") {
		t.Errorf("no damaged file is counted:\n%s", text)
	}
}
