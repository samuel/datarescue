package xio

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrExists reports that the output path is already present and force was not given.
var ErrExists = errors.New("output file already exists")

// ErrIsInput reports that the output path is a file the run is reading from.
var ErrIsInput = errors.New("output would overwrite an input of this run")

// Create makes a file for writing, refusing to truncate an existing one unless
// force is set. Parent directories are created as needed.
//
// inputs are the files the run reads from. An output that is one of them, by
// whatever name, is refused even with force: a rescued image is often the only
// copy.
func Create(path string, force bool, inputs ...string) (*os.File, error) {
	if err := CheckInputs(path, inputs); err != nil {
		return nil, err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("creating directory %s: %w", dir, err)
		}
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if !force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0o644) //nolint:gosec // the output path is the tool's argument
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%s: %w (use -f to overwrite)", path, ErrExists)
		}
		return nil, err
	}
	return f, nil
}

// CheckInputs reports ErrIsInput when path names the same file as an input.
func CheckInputs(path string, inputs []string) error {
	target, err := os.Stat(path)
	if err != nil {
		return nil //nolint:nilerr // nothing is there to overwrite; opening it reports any real problem
	}
	for _, in := range inputs {
		if in == "" {
			continue
		}
		if info, err := os.Stat(in); err == nil && os.SameFile(target, info) {
			return fmt.Errorf("%s: %w", path, ErrIsInput)
		}
	}
	return nil
}

// EnsureDir creates dir if needed and verifies it is a usable directory.
func EnsureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating output directory %s: %w", dir, err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("output directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("output path %s is not a directory", dir)
	}
	return nil
}
