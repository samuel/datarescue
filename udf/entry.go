package udf

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"
)

// File types, in the ICB tag.
const (
	typeUnspecified = 0
	typeDirectory   = 4
	typeFile        = 5
	typeBlock       = 6
	typeChar        = 7
	typeFIFO        = 9
	typeSocket      = 10
	typeSymlink     = 12
	typeVAT         = 248
	typeRealTime    = 249
)

// fileEntry is a file entry or an extended file entry.
type fileEntry struct {
	at       address
	fileType byte
	size     int64
	uid, gid uint32
	perm     uint32
	flags    uint16
	modified time.Time
	// form says how the allocation descriptors in ads are laid out. For
	// formEmbedded they are the file's data.
	form int
	ads  []byte
	// adsAt is where ads is in the image's user data.
	adsAt int64

	resolved bool
	runs     []run
	// tailErr is why the runs cover less than size.
	tailErr error
	// tailLost means the bytes after the runs are lost and their number is
	// known, so they can be filled.
	tailLost bool
}

const (
	formShort = iota
	formLong
	formExtended
	formEmbedded
)

// maxFileSize keeps an untrusted length far enough from the top of int64 for
// the offsets added to it.
const maxFileSize = 1 << 60

// entry reads the file entry at an address.
func (v *Volume) entry(at address) (*fileEntry, error) {
	sector, _, err := v.locate(at)
	if err != nil {
		return nil, err
	}
	b, err := v.blockAt(sector)
	if err != nil {
		return nil, err
	}
	return v.parseEntry(b, at, sector)
}

// parseEntry decodes the file entry in b, which was read from sector.
func (v *Volume) parseEntry(b []byte, at address, sector int64) (*fileEntry, error) {
	id, err := checkTag(b)
	if err != nil {
		return nil, fmt.Errorf("%w in %s", err, at)
	}
	var modified, lengths int
	switch id {
	case tagFileEntry:
		modified, lengths = 84, 168
	case tagExtendedEntry:
		modified, lengths = 92, 208
	default:
		return nil, fmt.Errorf("udf: descriptor type %d where a file entry should be, in %s", id, at)
	}
	if strategy := le.Uint16(b[20:]); strategy != 4 {
		return nil, fmt.Errorf("udf: ICB strategy %d is not supported, in %s", strategy, at)
	}
	fe := &fileEntry{
		at: at, fileType: b[27], flags: le.Uint16(b[34:]),
		uid: le.Uint32(b[36:]), gid: le.Uint32(b[40:]), perm: le.Uint32(b[44:]),
		size:     int64(min(le.Uint64(b[56:]), maxFileSize)), //nolint:gosec // bounded here
		modified: decodeTime(b[modified:]),
	}
	fe.form = int(fe.flags & 7)
	attrs, length := int64(le.Uint32(b[lengths:])), int64(le.Uint32(b[lengths+4:]))
	start := int64(lengths) + 8 + attrs
	if start+length > int64(len(b)) || fe.form > formEmbedded {
		return nil, fmt.Errorf("udf: the file entry in %s is damaged", at)
	}
	fe.ads = b[start : start+length]
	fe.adsAt = sector*int64(v.BlockSize) + start
	return fe, nil
}

// mode renders the permissions, which UDF keeps five bits to a class.
func (fe *fileEntry) mode() fs.FileMode {
	var m fs.FileMode
	for class := range 3 { // other, group, owner
		bits := fe.perm >> (5 * class)
		m |= fs.FileMode(bits&1|bits&2|bits&4) << (3 * class)
	}
	for _, f := range []struct {
		flag uint16
		mode fs.FileMode
	}{{1 << 6, fs.ModeSetuid}, {1 << 7, fs.ModeSetgid}, {1 << 8, fs.ModeSticky}} {
		if fe.flags&f.flag != 0 {
			m |= f.mode
		}
	}
	switch fe.fileType {
	case typeDirectory:
		m |= fs.ModeDir
	case typeSymlink:
		m |= fs.ModeSymlink
	case typeBlock:
		m |= fs.ModeDevice
	case typeChar:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case typeFIFO:
		m |= fs.ModeNamedPipe
	case typeSocket:
		m |= fs.ModeSocket
	case typeFile, typeUnspecified, typeRealTime:
	default:
		m |= fs.ModeIrregular
	}
	return m
}

// Entry is one file or folder.
type Entry struct {
	Path    string // from the root, separated by "/", with none at either end
	Name    string
	Mode    fs.FileMode
	Size    int64
	ModTime time.Time
	// UID and GID are 0xFFFFFFFF when none was recorded.
	UID, GID uint32
	Symlink  string
	// Err is why the entry's own record cannot be read. Only its name is known.
	Err error

	fe *fileEntry
}

// IsDir reports whether the entry is a folder.
func (e Entry) IsDir() bool { return e.Mode.IsDir() }

const (
	// maxDepth guards the stack. UDF's own limit is a path of 1023 bytes.
	maxDepth = 256
	// maxDirectory bounds the memory a damaged length can ask for.
	maxDirectory = 64 << 20
	maxSymlink   = 1 << 16
)

// Characteristics of a file identifier.
const (
	charDirectory = 1 << 1
	charDeleted   = 1 << 2
	charParent    = 1 << 3
)

// Walk calls fn for every file and folder, a folder before what is in it.
// Damage does not stop it: what was wrong is in Issues.
func (v *Volume) Walk(fn func(Entry) error) error {
	root, err := v.entry(v.root)
	if err != nil {
		return err
	}
	w := walker{v: v, fn: fn, seen: map[address]bool{v.root: true}}
	return w.dir(root, "", 0)
}

type walker struct {
	v    *Volume
	fn   func(Entry) error
	seen map[address]bool // directories already read
}

func (w *walker) dir(fe *fileEntry, dir string, depth int) error {
	v := w.v
	data := v.readDirectory(fe, dir)
	var lost int64
	for pos := 0; pos < len(data); {
		id, size, err := fileIdentifier(data[pos:])
		if err != nil {
			// Identifiers begin on multiples of four bytes, and a valid one
			// has a checksum and a CRC, so the next can be found by looking.
			lost += 4
			pos += 4
			continue
		}
		pos += size
		if id.chars&(charDeleted|charParent) != 0 {
			continue
		}
		if err := w.entry(id, dir, depth); err != nil {
			return err
		}
	}
	if lost > 0 {
		v.issue(dir, "udf: %d bytes of the directory do not read or are damaged, and the names in them are lost", lost)
	}
	return nil
}

func (w *walker) entry(id identifierRecord, dir string, depth int) error {
	v := w.v
	e := Entry{Path: path.Join(dir, safeName(id.name)), Name: id.name}
	fe, err := v.entry(id.icb)
	if err != nil {
		e.Err = err
		e.Size = -1
		if id.chars&charDirectory != 0 {
			e.Mode = fs.ModeDir
		}
		v.issue(e.Path, "udf: its file entry cannot be read, so only the name is known: %w", err)
		return w.fn(e)
	}
	e.fe, e.Mode, e.Size, e.ModTime, e.UID, e.GID = fe, fe.mode(), fe.size, fe.modified, fe.uid, fe.gid
	if e.Mode&fs.ModeSymlink != 0 {
		if e.Symlink, err = v.readLink(fe); err != nil {
			v.issue(e.Path, "udf: read symbolic link: %w", err)
		}
	}
	if err := w.fn(e); err != nil {
		return err
	}
	if !e.IsDir() {
		return nil
	}
	if w.seen[id.icb] || depth >= maxDepth {
		v.issue(e.Path, "udf: the directory is listed in more than one place or too deep, and was not read again")
		return nil
	}
	w.seen[id.icb] = true
	return w.dir(fe, e.Path, depth+1)
}

// safeName keeps a separator inside a name from splitting the path.
func safeName(name string) string {
	switch name {
	case "", ".", "..":
		return "_" + name
	}
	return strings.ReplaceAll(name, "/", "_")
}

type identifierRecord struct {
	name  string
	chars byte
	icb   address
}

// fileIdentifier decodes the file identifier at the start of b and returns its
// size with padding.
func fileIdentifier(b []byte) (identifierRecord, int, error) {
	const fixed = 38
	if len(b) < fixed {
		return identifierRecord{}, 0, errTag
	}
	if le.Uint16(b) != tagFileIdentifier {
		return identifierRecord{}, 0, errTag
	}
	nameLen, useLen := int(b[19]), int(le.Uint16(b[36:]))
	end := fixed + useLen + nameLen
	if end > len(b) {
		return identifierRecord{}, 0, errTag
	}
	if _, err := checkTag(b[:end]); err != nil {
		// Some writers count the padding in the CRC.
		if _, err := checkTag(b[:min((end+3)&^3, len(b))]); err != nil {
			return identifierRecord{}, 0, err
		}
	}
	return identifierRecord{
		name: decodeCS0(b[fixed+useLen : end]), chars: b[18], icb: longAD(b[20:]).at,
	}, min((end+3)&^3, len(b)), nil
}

// readDirectory returns a directory's contents, with zeros for what did not
// read. A zero is not a valid identifier, so the walk steps over them.
func (v *Volume) readDirectory(fe *fileEntry, dir string) []byte {
	fe.resolve(v)
	size := min(fe.size, fe.covered())
	if size > maxDirectory {
		v.issue(dir, "udf: the directory declares %d bytes, and only %d of them were looked at", size, maxDirectory)
		size = maxDirectory
	}
	if fe.tailErr != nil {
		v.issue(dir, "udf: the end of the directory is lost: %w", fe.tailErr)
	}
	out := make([]byte, 0, min(size, 1<<20))
	var damage error
	for _, r := range fe.runs {
		for off := int64(0); off < r.length && int64(len(out)) < size; {
			b := make([]byte, min(int64(v.BlockSize), r.length-off, size-int64(len(out))))
			if r.kind == runData {
				if n, err := v.ra.ReadAt(b, r.off+off); n < len(b) {
					damage = cmp.Or(damage, err)
					clear(b[n:])
				}
			}
			out = append(out, b...)
			off += int64(len(b))
		}
	}
	if damage != nil {
		v.issue(dir, "udf: read directory: %w", damage)
	}
	return out
}

// readAll returns a whole file of at most limit bytes.
func (v *Volume) readAll(fe *fileEntry, limit int64) ([]byte, error) {
	fe.resolve(v)
	if fe.size > limit || fe.size > fe.covered() {
		return nil, cmp.Or(fe.tailErr, fmt.Errorf("udf: a length of %d bytes is not possible here", fe.size))
	}
	out := make([]byte, 0, fe.size)
	for _, r := range fe.runs {
		b := make([]byte, r.length)
		switch r.kind {
		case runLost:
			return nil, errOutside
		case runData:
			if n, err := v.ra.ReadAt(b, r.off); n < len(b) {
				return nil, fmt.Errorf("udf: read %s: %w", fe.at, err)
			}
		}
		out = append(out, b...)
	}
	return out, nil
}

// readLink joins the path components a symbolic link's data holds.
func (v *Volume) readLink(fe *fileEntry) (string, error) {
	const unknown = "?" // an empty target would make the entry a file
	data, err := v.readAll(fe, maxSymlink)
	if err != nil {
		return unknown, err
	}
	var parts []string
	root := ""
	for len(data) >= 4 {
		n := 4 + int(data[1])
		if n > len(data) {
			return unknown, errors.New("a path component is longer than the link")
		}
		switch data[0] {
		case 1, 2:
			root, parts = "/", nil
		case 3:
			parts = append(parts, "..")
		case 4:
			parts = append(parts, ".")
		case 5:
			parts = append(parts, decodeCS0(data[4:n]))
		default:
			return unknown, fmt.Errorf("path component type %d is not known", data[0])
		}
		data = data[n:]
	}
	target := root + strings.Join(parts, "/")
	if target == "" {
		return unknown, errors.New("the link holds no path")
	}
	return target, nil
}
