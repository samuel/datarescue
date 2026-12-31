package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/internal/subcmd"
	"samuelks.com/datarescue/internal/test1step"
)

func TestExtractWritesAFileWithNoRow(t *testing.T) {
	files := test1step.DefaultFiles()
	paths := backup(t, test1step.Options{Compress: true, EditFiles: func(rows [][]string) [][]string {
		return slices.DeleteFunc(rows, func(r []string) bool { return strings.TrimSpace(r[len(r)-1]) == "ATTRIB.EXE" })
	}})
	dir := t.TempDir()
	if code := runExtract(append([]string{"-o", dir}, paths...)); code != subcmd.ExitDegraded {
		t.Errorf("exit %d, want %d", code, subcmd.ExitDegraded)
	}
	got, err := os.ReadFile(filepath.Join(dir, "file-00000003.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, files[2].Data) {
		t.Errorf("%d bytes came back, want the %d of ATTRIB.EXE", len(got), len(files[2].Data))
	}
}

func TestExtractWithADamagedHeader(t *testing.T) {
	paths := backup(t, test1step.Options{Compress: true, Disks: 2})
	for i := range paths {
		set := backup(t, test1step.Options{Compress: true, Disks: 2})
		b, err := os.ReadFile(set[i])
		if err != nil {
			t.Fatal(err)
		}
		clear(b[:test1step.HeaderSize])
		if err := os.WriteFile(set[i], b, 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if code := runExtract(append([]string{"-o", dir}, set...)); code != subcmd.ExitDegraded {
			t.Errorf("disk %d: exit %d, want %d", i+1, code, subcmd.ExitDegraded)
		}
		for _, f := range test1step.DefaultFiles() {
			got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(member(f))))
			if err != nil || !bytes.Equal(got, f.Data) {
				t.Errorf("disk %d: %s: %d bytes came back (%v)", i+1, f.Name, len(got), err)
			}
		}
	}
}
