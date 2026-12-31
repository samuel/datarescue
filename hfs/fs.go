package hfs

import (
	"errors"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// FS returns the volume as an fs.FS, for code written against io/fs, along with
// the damage found in the catalog. The whole catalog is read here. The result
// also implements fs.ReadDirFS, fs.StatFS and fs.ReadLinkFS, and its files
// implement io.ReaderAt and io.Seeker.
//
// It is safe for concurrent use when the image's io.ReaderAt is, as long as the
// Volume is not used for anything else meanwhile.
//
// A "/" in a name is given as ":", which no name on the volume can hold. A
// second entry with a name its folder already has is left out, and so is a name
// io/fs does not allow. Opening a symbolic link opens the link itself, whose
// contents are its target. Timestamps are taken to be in loc on HFS, which
// records no zone; HFS+ records UTC and loc is not used. A FileInfo's Sys
// returns the Entry it describes, through which the resource fork is reached.
func (v *Volume) FS(loc *time.Location) (fs.FS, []CatalogIssue, error) {
	entries, issues, err := v.List()
	if err != nil {
		return nil, issues, err
	}
	if v.Header != nil {
		loc = time.UTC
	}
	f := &volumeFS{v: v, nodes: map[string]*fsNode{".": {info: fileInfo{name: ".", loc: loc, e: Entry{IsDir: true}}}}}
	for _, e := range entries {
		f.add(e, loc)
	}
	for _, n := range f.nodes {
		slices.SortFunc(n.children, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	}
	return f, issues, nil
}

type volumeFS struct {
	v *Volume
	// mu guards v, whose caches and diagnostics opening a fork can change.
	mu sync.Mutex
	// nodes holds everything on the volume by path.
	nodes map[string]*fsNode
}

type fsNode struct {
	info     fileInfo
	children []fs.DirEntry
}

var (
	_ fs.ReadDirFS  = (*volumeFS)(nil)
	_ fs.StatFS     = (*volumeFS)(nil)
	_ fs.ReadLinkFS = (*volumeFS)(nil)
)

// add places an entry. A folder that was lost and whose name is known from its
// contents' paths is made up on the way.
func (f *volumeFS) add(e Entry, loc *time.Location) {
	parts := make([]string, len(e.Path))
	for i, c := range e.Path {
		parts[i] = strings.ReplaceAll(c, "/", ":")
		if parts[i] == "" || parts[i] == "." || parts[i] == ".." || !utf8.ValidString(parts[i]) {
			return
		}
	}
	dir := "."
	for i, name := range parts {
		last := i == len(parts)-1
		p := path.Join(dir, name)
		n, ok := f.nodes[p]
		switch {
		case !ok:
			info := fileInfo{name: name, loc: loc, e: Entry{Path: e.Path[:i+1], Name: e.Path[i], IsDir: true}}
			if last {
				info.e = e
			}
			f.nodes[p] = &fsNode{info: info}
			f.nodes[dir].children = append(f.nodes[dir].children, fs.FileInfoToDirEntry(info))
		case last || !n.info.IsDir():
			return
		}
		dir = p
	}
}

func (f *volumeFS) lookup(op, name string) (*fsNode, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	n, ok := f.nodes[name]
	if !ok {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}
	return n, nil
}

func (f *volumeFS) Open(name string) (fs.File, error) {
	n, err := f.lookup("open", name)
	if err != nil {
		return nil, err
	}
	if n.info.IsDir() {
		return &dirFile{path: name, info: n.info, entries: n.children}, nil
	}
	f.mu.Lock()
	ra, err := f.v.OpenFileAt(n.info.e)
	f.mu.Unlock()
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return &file{SectionReader: io.NewSectionReader(ra, 0, ra.Size()), info: n.info}, nil
}

func (f *volumeFS) Stat(name string) (fs.FileInfo, error) {
	n, err := f.lookup("stat", name)
	if err != nil {
		return nil, err
	}
	return n.info, nil
}

func (f *volumeFS) Lstat(name string) (fs.FileInfo, error) { return f.Stat(name) }

func (f *volumeFS) ReadLink(name string) (string, error) {
	n, err := f.lookup("readlink", name)
	if err != nil {
		return "", err
	}
	if !n.info.e.IsSymlink() {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	target, err := f.v.ReadLink(n.info.e)
	if err != nil {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: err}
	}
	return target, nil
}

func (f *volumeFS) ReadDir(name string) ([]fs.DirEntry, error) {
	n, err := f.lookup("readdir", name)
	if err != nil {
		return nil, err
	}
	if !n.info.IsDir() {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: errors.New("not a directory")}
	}
	return slices.Clone(n.children), nil
}

type fileInfo struct {
	name string
	loc  *time.Location
	e    Entry
}

func (i fileInfo) Name() string { return i.name }
func (i fileInfo) IsDir() bool  { return i.e.IsDir }
func (i fileInfo) Sys() any     { return i.e }

func (i fileInfo) Size() int64 {
	if i.e.IsDir {
		return 0
	}
	return i.e.DataSize
}

func (i fileInfo) ModTime() time.Time {
	if i.e.Modified.IsZero() {
		return time.Time{}
	}
	return i.e.Modified.Time(i.loc)
}

func (i fileInfo) Mode() fs.FileMode {
	perm := fs.FileMode(i.e.Permissions.FileMode) & fs.ModePerm
	switch {
	case i.e.IsDir:
		if i.e.Permissions.FileMode == 0 {
			perm = 0o555
		}
		return fs.ModeDir | perm
	case i.e.IsSymlink():
		return fs.ModeSymlink | perm
	case i.e.Permissions.FileMode == 0:
		perm = 0o444
	}
	return perm
}

type file struct {
	*io.SectionReader

	info fileInfo
}

func (f *file) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *file) Close() error               { return nil }

type dirFile struct {
	path    string
	info    fileInfo
	entries []fs.DirEntry
}

func (d *dirFile) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *dirFile) Close() error               { return nil }

func (d *dirFile) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.path, Err: errors.New("is a directory")}
}

// ReadDir implements fs.ReadDirFile.
func (d *dirFile) ReadDir(n int) ([]fs.DirEntry, error) {
	if n <= 0 {
		n = len(d.entries)
	} else if len(d.entries) == 0 {
		return nil, io.EOF
	}
	n = min(n, len(d.entries))
	out := slices.Clone(d.entries[:n])
	d.entries = d.entries[n:]
	return out, nil
}
