package main

import (
	"encoding/binary"
	"math"
	"os"
	"testing"

	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/test1step"
	"samuelks.com/datarescue/internal/testout"
)

// status runs a command with its output discarded.
func status(t *testing.T, run func([]string) int, args ...string) int {
	t.Helper()
	var code int
	testout.CaptureStdout(t, func() { code = run(args) })
	return code
}

// A disk of another backup is not restored or checked, so a run given one did
// not do all that was asked.
func TestADiskOfAnotherBackupFailsTheRun(t *testing.T) {
	paths := backup(t, test1step.Options{Compress: true, Disks: 3})
	other := backup(t, test1step.Options{Compress: true, Disks: 3})
	editTimestamp(t, other[1])
	set := []string{paths[0], paths[1], other[1], paths[2]}
	if got := status(t, runVerify, set...); got != subcmd.ExitFailure {
		t.Errorf("verify = %d; want %d", got, subcmd.ExitFailure)
	}
	if got := status(t, runExtract, append([]string{"-o", t.TempDir()}, set...)...); got != subcmd.ExitFailure {
		t.Errorf("extract = %d; want %d", got, subcmd.ExitFailure)
	}
}

// Losing a file's row from the catalog is damage even though every file still
// listed restores whole.
func TestALostCatalogRowIsDamage(t *testing.T) {
	paths := backup(t, test1step.Options{Compress: true, EditFiles: func(rows [][]string) [][]string {
		return rows[:len(rows)-1]
	}})
	if got := status(t, runVerify, paths...); got != subcmd.ExitDegraded {
		t.Errorf("verify = %d; want %d", got, subcmd.ExitDegraded)
	}
	if got := status(t, runExtract, append([]string{"-o", t.TempDir()}, paths...)...); got != subcmd.ExitDegraded {
		t.Errorf("extract = %d; want %d", got, subcmd.ExitDegraded)
	}
}

// editTimestamp moves a disk to another backup by changing the day its header
// records.
func editTimestamp(t *testing.T, path string) {
	t.Helper()
	const timestamp = 0x0c // an 8-byte little-endian float
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	var b [8]byte
	if _, err := f.ReadAt(b[:], timestamp); err != nil {
		t.Fatal(err)
	}
	day := math.Float64frombits(binary.LittleEndian.Uint64(b[:]))
	binary.LittleEndian.PutUint64(b[:], math.Float64bits(day+1))
	if _, err := f.WriteAt(b[:], timestamp); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
