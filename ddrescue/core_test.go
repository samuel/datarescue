package ddrescue

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func fillFrom(t *testing.T, r io.Reader) Filled {
	t.Helper()
	noMap := func() (io.WriteCloser, string, error) { return nil, "", errors.New("no map expected") }
	f, err := Fill(nopWriteCloser{io.Discard}, noMap, func(*GapLog) (io.Reader, error) { return r, nil })
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Only a bare io.EOF is the end of a file: a wrapped one is a truncated image.
func TestFillReportsAWrappedEOF(t *testing.T) {
	t.Parallel()
	f := fillFrom(t, readerFunc(func([]byte) (int, error) {
		return 0, fmt.Errorf("medium error: %w", io.EOF)
	}))
	if f.Err == nil {
		t.Error("a wrapped io.EOF was taken for the end of the file")
	}
}

func TestFillStopsOnAStuckReader(t *testing.T) {
	t.Parallel()
	f := fillFrom(t, readerFunc(func([]byte) (int, error) { return 0, nil }))
	if !errors.Is(f.Err, io.ErrNoProgress) {
		t.Errorf("Err = %v; want io.ErrNoProgress", f.Err)
	}
}

func TestGapsAreSortedAndMerged(t *testing.T) {
	t.Parallel()
	l := &GapLog{armed: true}
	l.Add(100, 10, errUnreadable)
	l.Add(0, 10, errUnreadable)
	l.Add(5, 10, errUnreadable)
	l.Add(110, 5, errUnreadable)
	l.Add(300, 1, errUnreadable)
	got := l.Gaps()
	want := [][2]int64{{0, 15}, {100, 15}, {300, 1}}
	if len(got) != len(want) {
		t.Fatalf("Gaps() = %v; want %v", got, want)
	}
	for i, w := range want {
		if got[i].FileOffset != w[0] || got[i].Length != w[1] {
			t.Errorf("gap %d = %v; want %v", i, got[i], w)
		}
	}
	if l.Bytes() != 31 {
		t.Errorf("Bytes() = %d; want 31", l.Bytes())
	}
}

func TestNewReaderChecksItsBlocks(t *testing.T) {
	t.Parallel()
	ra := bytes.NewReader(make([]byte, 200))
	for name, blocks := range map[string][]Block{
		"overlap":  {{0, 200, BlockStatusFinished}, {50, 10, BlockStatusFailedBlockBadSectors}},
		"negative": {{-1, 200, BlockStatusFinished}},
		"wraps":    {{1, 1<<63 - 1, BlockStatusFinished}},
	} {
		if _, err := NewReader(ra, blocks); err == nil {
			t.Errorf("%s: the blocks were accepted", name)
		}
	}
	r, err := NewReader(ra, []Block{{100, 100, BlockStatusFinished}, {0, 100, BlockStatusFailedBlockBadSectors}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAt(make([]byte, 10), 0); !errors.Is(err, ErrNotRecovered) {
		t.Errorf("a failed block given out of order = %v; want ErrNotRecovered", err)
	}
	if _, err := r.ReadAt(make([]byte, 10), 150); err != nil {
		t.Errorf("a finished block given out of order = %v", err)
	}
}

// A map that lists nothing says nothing was recovered, which is not the same as
// having no map.
func TestSourceEmptyMap(t *testing.T) {
	t.Parallel()
	img := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(img, make([]byte, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(img+".map", []byte(mapHeader), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSource(img, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close() //nolint:errcheck // read-only
	if got := s.UnrecoveredBytes(0, 512); got != 512 {
		t.Errorf("UnrecoveredBytes = %d; want all 512", got)
	}
	if _, err := s.Checked().ReadAt(make([]byte, 1), 0); !errors.Is(err, ErrNotRecovered) {
		t.Errorf("read = %v; want ErrNotRecovered", err)
	}
}
