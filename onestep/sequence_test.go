package onestep_test

import (
	"bytes"
	"encoding/binary"
	"io"
	"slices"
	"strings"
	"testing"

	"samuelks.com/datarescue/ddrescue"
	"samuelks.com/datarescue/internal/test1step"
	"samuelks.com/datarescue/onestep"
)

// Columns of the chunk table, and of the file table.
const (
	colSequence = 2
	colOrigSize = 3
	colChecksum = 6
	colOffset   = 9
	colFileSize = 6
)

const bigName = "BIG.BIN"

// bigRows returns the indexes of BIG.BIN's chunk rows.
func bigRows(files []test1step.File, rows [][]string) []int {
	serial := 1 + slices.IndexFunc(files, func(f test1step.File) bool { return f.Name == bigName })
	var out []int
	for i, r := range rows {
		if strings.TrimSpace(r[1]) == strings.TrimSpace(num(serial)) {
			out = append(out, i)
		}
	}
	return out
}

func num(v int) string { return string(rune('0' + v)) }

type buffer struct{ bytes.Buffer }

func (*buffer) Close() error { return nil }

func fillFile(t *testing.T, a *onestep.Archive, f *onestep.File) ([]byte, ddrescue.Filled) {
	t.Helper()
	var data, mapped buffer
	res, err := ddrescue.Fill(&data,
		func() (io.WriteCloser, string, error) { return &mapped, "map", nil },
		func(l *ddrescue.GapLog) (io.Reader, error) {
			r := a.OpenFile(f)
			r.Fill(l)
			return r, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return data.Bytes(), res
}

func damageNumber(rows [][]string, row, col int) {
	rows[row] = slices.Clone(rows[row])
	rows[row][col] = "????????????"
}

// Whatever happens to a chunk's row, the bytes that come back are at the offset
// the file gives them, and what is missing is recorded.
func TestDamagedChunkRows(t *testing.T) {
	t.Parallel()
	const full = test1step.ChunkSize
	files := test1step.DefaultFiles()
	want := fileData(files, bigName)
	size := int64(len(want))
	drop := func(which ...int) func([][]string, []int) [][]string {
		return func(rows [][]string, big []int) [][]string {
			for _, w := range slices.Backward(which) {
				rows = slices.Delete(rows, big[w], big[w]+1)
			}
			return rows
		}
	}
	damage := func(col int, which ...int) func([][]string, []int) [][]string {
		return func(rows [][]string, big []int) [][]string {
			for _, w := range which {
				damageNumber(rows, big[w], col)
			}
			return rows
		}
	}
	for _, tc := range []struct {
		name string
		edit func(rows [][]string, big []int) [][]string
		gaps [][2]int64
	}{
		{"first row lost", drop(0), [][2]int64{{0, full}}},
		{"middle row lost", drop(1), [][2]int64{{full, full}}},
		{"two apart lost", drop(0, 2), [][2]int64{{0, full}, {2 * full, full}}},
		{"last row lost", drop(3), [][2]int64{{3 * full, size - 3*full}}},
		{"middle and last lost", drop(1, 3), [][2]int64{{full, full}, {3 * full, size - 3*full}}},
		{"sequence unreadable", damage(colSequence, 1), nil},
		{"every sequence unreadable", damage(colSequence, 0, 1, 2, 3), nil},
		{"size unreadable", damage(colOrigSize, 1), [][2]int64{{full, full}}},
		{"offset unreadable", damage(colOffset, 1), [][2]int64{{full, full}}},
		{"sequence wrong", func(rows [][]string, big []int) [][]string {
			rows[big[1]][colSequence] = rows[big[2]][colSequence]
			return rows
		}, [][2]int64{{full, full}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := openPaths(t, writeDisks(t, test1step.Options{Compress: true, Files: files,
				EditChunks: func(rows [][]string) [][]string { return tc.edit(rows, bigRows(files, rows)) },
			}, nil)...)
			if len(a.Diagnostics()) == 0 {
				t.Error("nothing was reported")
			}
			got, f := fillFile(t, a, fileNamed(t, a, bigName))
			if f.Err != nil {
				t.Fatal(f.Err)
			}
			expect := bytes.Clone(want)
			var gaps [][2]int64
			for _, g := range f.Gaps {
				gaps = append(gaps, [2]int64{g.FileOffset, g.Length})
			}
			for _, g := range tc.gaps {
				clear(expect[g[0] : g[0]+g[1]])
			}
			if !slices.Equal(gaps, tc.gaps) {
				t.Errorf("gaps = %v; want %v", gaps, tc.gaps)
			}
			if !bytes.Equal(got, expect) {
				t.Errorf("%d bytes came back and differ from the %d expected", len(got), len(expect))
			}
			// The other files are untouched by it.
			other := fileNamed(t, a, "ATTRIB.EXE")
			if b, res := fillFile(t, a, other); len(res.Gaps) > 0 || !bytes.Equal(b, fileData(files, "ATTRIB.EXE")) {
				t.Error("ATTRIB.EXE was affected")
			}
		})
	}
}

// Where the missing chunks' sizes cannot be worked out, the read stops rather
// than guess an offset for what follows.
func TestUnmeasurableChunkGapLatches(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	a := openPaths(t, writeDisks(t, test1step.Options{Files: files,
		EditChunks: func(rows [][]string) [][]string {
			big := bigRows(files, rows)
			return slices.Delete(slices.Delete(rows, big[2], big[2]+1), big[0], big[0]+1)
		},
		EditFiles: func(rows [][]string) [][]string {
			for _, r := range rows {
				if strings.Contains(strings.Join(r, " "), bigName) {
					r[colFileSize] = "150000      "
				}
			}
			return rows
		},
	}, nil)...)
	got, f := fillFile(t, a, fileNamed(t, a, bigName))
	if f.Err == nil || len(got) != 0 {
		t.Errorf("%d bytes, %v; want the read to stop at the first gap", len(got), f.Err)
	}
}

func TestUnreadableFileSize(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	lose := func(rows [][]string) [][]string {
		for i, r := range rows {
			if strings.Contains(strings.Join(r, " "), bigName) {
				damageNumber(rows, i, colFileSize)
			}
		}
		return rows
	}
	a := openPaths(t, writeDisks(t, test1step.Options{Files: files, EditFiles: lose}, nil)...)
	got, f := fillFile(t, a, fileNamed(t, a, bigName))
	if f.Err != nil || !bytes.Equal(got, fileData(files, bigName)) {
		t.Errorf("%d bytes, %v; want the whole file from its chunks", len(got), f.Err)
	}

	a = openPaths(t, writeDisks(t, test1step.Options{Files: files, EditFiles: lose,
		EditChunks: func(rows [][]string) [][]string {
			last := bigRows(files, rows)[3]
			return slices.Delete(rows, last, last+1)
		},
	}, nil)...)
	if _, f = fillFile(t, a, fileNamed(t, a, bigName)); f.Err == nil {
		t.Error("a file of unknown length ended cleanly")
	}
}

func TestUnreadableChecksumIsReported(t *testing.T) {
	t.Parallel()
	a := openPaths(t, writeDisks(t, test1step.Options{Compress: true,
		EditChunks: func(rows [][]string) [][]string {
			damageNumber(rows, attribChunk-1, colChecksum)
			return rows
		},
	}, nil)...)
	var found bool
	for _, d := range a.Diagnostics() {
		found = found || strings.Contains(d.Message, "CHK_SUM") && strings.Contains(d.Message, "row 3")
	}
	if !found {
		t.Error("the row and field were not reported")
	}
}

// Disks are located by number, so one from another backup must not supply this
// one's chunks, and neither must a worse image of the same disk.
func TestStrayDisksAreNotUsed(t *testing.T) {
	t.Parallel()
	files := test1step.DefaultFiles()
	opts := test1step.Options{Files: files, Disks: 2}
	paths := writeDisks(t, opts, nil)

	otherFiles := test1step.DefaultFiles()
	for i := range otherFiles {
		otherFiles[i].Data = bytes.Repeat([]byte("X"), len(otherFiles[i].Data))
	}
	stray := writeDisks(t, test1step.Options{Files: otherFiles, Disks: 2}, func(_ int, b []byte) []byte {
		at := binary.LittleEndian.Uint64(b[0x0c:])
		binary.LittleEndian.PutUint64(b[0x0c:], at+1<<40) // another timestamp
		return b
	})
	short := writeDisks(t, opts, func(_ int, b []byte) []byte { return b[:len(b)/2] })

	for name, extra := range map[string]string{"another backup's disk": stray[0], "a shorter image of disk 1": short[0]} {
		for _, order := range [][]string{{paths[0], extra, paths[1]}, {extra, paths[0], paths[1]}} {
			a := openPaths(t, order...)
			if kinds(a.Diagnostics())[onestep.DiagDiskMismatch] != 1 {
				t.Errorf("%s: not reported once", name)
			}
			for _, want := range files {
				got, f := fillFile(t, a, fileNamed(t, a, want.Name))
				if f.Err != nil || len(f.Gaps) > 0 || !bytes.Equal(got, want.Data) {
					t.Errorf("%s: %s came back wrong (%v, %d gaps)", name, want.Name, f.Err, len(f.Gaps))
				}
			}
		}
	}
}
