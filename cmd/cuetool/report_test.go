package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/testout"
)

func verifyOutput(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var code int
	out := testout.CaptureStdout(t, func() { code = runVerify(args) })
	return out, code
}

// truncate drops n bytes from the end of the disc's BIN.
func truncate(t *testing.T, cue string, n int64) {
	t.Helper()
	bin := filepath.Join(filepath.Dir(cue), "disc.bin")
	st, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(bin, st.Size()-n); err != nil {
		t.Fatal(err)
	}
}

// The verdict in words and the exit code must agree.
func TestTruncatedBINIsNotClean(t *testing.T) {
	for _, n := range []int64{2 * 2352, 100} {
		cue := rescueDisc(t)
		truncate(t, cue, n)
		out, code := verifyOutput(t, cue)
		if code != subcmd.ExitDegraded || strings.Contains(out, "CLEAN") {
			t.Errorf("%d bytes short: exit %d\n%s", n, code, out)
		}
		out, _ = verifyOutput(t, "-json", cue)
		if want := n%2352 != 0; strings.Contains(out, `"partial_last_sector": true`) != want {
			t.Errorf("%d bytes short: partial_last_sector is not %v:\n%s", n, want, out)
		}
	}
}

// What stopped the filesystem from being found is the finding.
func TestIssuesArePrintedWithoutAFilesystem(t *testing.T) {
	cue := rescueDisc(t, 16)
	for _, args := range [][]string{{cue}, {"-json", cue}} {
		if out, _ := verifyOutput(t, args...); !strings.Contains(out, "volume descriptor") {
			t.Errorf("%v does not say the volume descriptor was lost:\n%s", args, out)
		}
	}
}

func TestExportOfAMissingTrackFails(t *testing.T) {
	cue := rescueDisc(t)
	dir := t.TempDir()
	if code := runExport([]string{"-o", dir, "-tracks", "1,99", cue}); code != subcmd.ExitFailure {
		t.Errorf("export = %d; want %d", code, subcmd.ExitFailure)
	}
	if _, err := os.Stat(filepath.Join(dir, "track01.iso")); err != nil {
		t.Errorf("the track that exists was not exported: %v", err)
	}
}
