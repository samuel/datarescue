package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testarchive"
	"samuelks.com/datarescue/internal/testout"
	"samuelks.com/datarescue/internal/testqic"
)

// A catalog that lost records names fewer files than the backup holds. The rest
// can restore whole, which is not the same as the backup doing so.
func TestALostCatalogRecordIsDamage(t *testing.T) {
	path := backup(t, testqic.Options{Compress: true, BadRecLen: 2})
	for _, tc := range []struct {
		name string
		run  func([]string) int
		args []string
		want int
	}{
		{"verify", runVerify, []string{path}, subcmd.ExitDegraded},
		{"extract", runExtract, []string{"-o", t.TempDir(), path}, subcmd.ExitDegraded},
		{"extract a missing path", runExtract, []string{"-o", t.TempDir(), path, "NOPE"}, subcmd.ExitDegraded},
		{"cat a missing path", runCat, []string{path, "NOPE"}, subcmd.ExitDegraded},
		{"ls", runLS, []string{path}, subcmd.ExitOK},
	} {
		var code int
		testout.CaptureStdout(t, func() { code = tc.run(tc.args) })
		if code != tc.want {
			t.Errorf("%s = %d; want %d", tc.name, code, tc.want)
		}
	}
}

// Reading the file list by scanning is how the run was done, not a fault in the
// archive.
func TestScanningASoundArchiveIsNotDamage(t *testing.T) {
	path := backup(t, testqic.Options{Compress: true})
	var code int
	testout.CaptureStdout(t, func() { code = runVerify([]string{"-source", "scan", path}) })
	if code != subcmd.ExitOK {
		t.Errorf("verify = %d; want %d", code, subcmd.ExitOK)
	}
}

func TestExtractTakesPathsAsArguments(t *testing.T) {
	path := backup(t, testqic.Options{Compress: true})
	list := testout.CaptureStdout(t, func() { runLS([]string{path}) })
	var first string
	if _, err := fmt.Sscanln(list, &first); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out.zip")
	if code := runExtract([]string{"-format", "zip", "-o", out, path, first}); code != subcmd.ExitOK {
		t.Fatalf("extract = %d", code)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatal(err)
	}
	// The one file and the report.
	if got := testarchive.Zip(t, out); len(got) != 2 {
		t.Errorf("the archive holds %d members; want 2", len(got))
	}
}
