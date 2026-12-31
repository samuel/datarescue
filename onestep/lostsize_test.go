package onestep

import (
	"io"
	"testing"
)

// A file whose size is lost and whose chunks cannot be placed must not read as
// an empty file that is whole.
func TestLostSizeWithoutUsableChunksIsNotAnEmptyFile(t *testing.T) {
	for name, rows := range map[string][]Chunk{
		"no rows":           nil,
		"no usable numbers": {{Serial: 7, Sequence: seqLost, OrigSize: 100, CompSize: 100, Level: LevelStored}},
	} {
		a := &Archive{}
		f := &File{Path: "A", sizeLost: true}
		f.Chunks = a.orderChunks(f, rows)
		if f.Recoverable() {
			t.Errorf("%s: reported as recoverable", name)
		}
		if n, err := io.Copy(io.Discard, a.OpenFile(f)); err == nil {
			t.Errorf("%s: read %d bytes to a clean end; want an error", name, n)
		}
	}
}
