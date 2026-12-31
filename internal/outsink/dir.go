package outsink

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"samuelks.com/datarescue/internal/safepath"
	"samuelks.com/datarescue/internal/xio"
)

// Dir writes recovered files as loose files under a directory.
type Dir struct {
	root    string
	force   bool
	times   bool
	inputs  []string
	written xio.Claims
}

// NewDir prepares root as an output directory. inputs are the files the run
// reads from, which no entry may overwrite.
func NewDir(root string, force, times bool, inputs ...string) (*Dir, error) {
	if err := xio.EnsureDir(root); err != nil {
		return nil, err
	}
	return &Dir{root: root, force: force, times: times, inputs: inputs}, nil
}

// Create makes the file for one entry, creating parent directories as needed.
//
// force replaces files left by an earlier run, never one this run wrote: two
// entries that reach one file are ErrDuplicate either way.
func (d *Dir) Create(e Entry) (io.WriteCloser, string, error) {
	path, err := safepath.Join(d.root, e.Path)
	if err != nil {
		return nil, "", err
	}
	if d.written.Has(path) {
		return nil, "", fmt.Errorf("%w %q (from %q)", ErrDuplicate, d.rel(path), e.Path)
	}
	create := xio.CreateWithMap
	if d.written.Has(path + MapSuffix) {
		// The file in the sidecar's place is one this run recovered, not a
		// map left from an earlier one.
		create = xio.Create
	}
	f, err := create(path, d.force, d.inputs...)
	if err != nil {
		return nil, "", err
	}
	if err := d.written.Add(path); err != nil {
		_ = f.Close() // the file cannot be tracked, so it is not written
		return nil, "", err
	}
	mod := e.ModTime
	if !d.times {
		mod = time.Time{}
	}
	return &dirFile{File: f, path: path, mod: mod}, d.rel(path), nil
}

// Discard removes the file written for an entry. A file is the one destination
// that can be taken back, so here the "no zeros without a map" guarantee is
// enforced rather than only reported.
func (d *Dir) Discard(e Entry) error {
	path, err := safepath.Join(d.root, e.Path)
	if err != nil {
		return err
	}
	d.written.Remove(path)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Manifest keeps nothing: a directory has nowhere to put a report that would
// not look like another recovered file.
func (d *Dir) Manifest(string) error { return nil }

// Close has nothing to finish; each file was closed as it was written.
func (d *Dir) Close() error { return nil }

// rel renders an output path relative to the output directory, for messages.
func (d *Dir) rel(path string) string {
	if rel, err := filepath.Rel(d.root, path); err == nil {
		return rel
	}
	return path
}

// dirFile applies the recorded modification time once the data is written. A
// file that stopped partway keeps its time too: it is still what the medium
// recorded, and the partial data is still evidence.
type dirFile struct {
	*os.File
	path string
	mod  time.Time
}

func (w *dirFile) Close() error {
	if err := w.File.Close(); err != nil {
		return err
	}
	if w.mod.IsZero() {
		return nil
	}
	return os.Chtimes(w.path, w.mod, w.mod)
}
