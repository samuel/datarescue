package onestep

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"samuelks.com/datarescue/internal/dbf"
)

// Compression levels recorded per chunk. A chunk is stored rather than
// deflated when compressing it did not make it smaller, which is decided per
// chunk and not per file, so one file can hold both kinds. An empty file is
// recorded as a single chunk at LevelEmpty, which holds no bytes at all.
const (
	LevelStored  = -1
	LevelEmpty   = 0
	LevelDeflate = 4
)

// ChunkSize is the amount of original data one chunk holds at most. The writer
// filled a buffer this size and emitted a chunk each time it flushed, so a
// file's chunk count is its size divided by this, rounded up.
const ChunkSize = 65535

// DiskInfo describes one source drive the backup read from.
type DiskInfo struct {
	Serial int
	// Label is the drive's volume name and Letter its drive letter with the
	// colon, as in "C:". Paths are built from Letter; Label is informational.
	Label    string
	Letter   string
	Used     int64
	Free     int64
	Modified time.Time
}

// Job describes the backup as a whole. There is one job record per catalog.
type Job struct {
	Number      int
	Disks       int
	Compressed  bool
	HasPassword bool
	Created     time.Time
	Description string
}

// Session records which chunks were written to one media disk.
type Session struct {
	Disk int
	// FirstChunk and LastChunk are inclusive chunk serials. The reference
	// documentation calls them a buffer read count of unknown meaning; there
	// is one count per chunk, so the range identifies the chunks on this disk.
	FirstChunk int
	LastChunk  int
	Date       time.Time
}

// Selection is one entry from the set of paths the operator chose to back up.
// It does not enumerate subdirectories, so it describes the operator's intent
// rather than the contents; use Files for that.
type Selection struct {
	Path   string
	IsFile bool
}

// Chunk is one stored run of a file's data.
type Chunk struct {
	Serial int
	// File is the serial of the file this chunk belongs to.
	File     int
	Sequence int
	OrigSize int64
	CompSize int64
	// Disk is the media disk of the set holding this chunk's bytes, counted
	// from 1, or 0 when it could not be worked out.
	Disk int
	// Offset is where the chunk starts within its own disk's file. Offsets are
	// per-disk and restart at HeaderSize on each one, so a chunk cannot be
	// located without knowing which disk it is on.
	Offset int64
	// Checksum is the one's complement of the CRC-32 of the chunk's original
	// bytes. It is 0 when none was recorded, which is the case for a stored
	// chunk and for every chunk of a backup whose writer did not record them.
	Checksum uint32
	Level    int
	// Last marks the final chunk of its file.
	Last bool

	// Missing marks a stand-in for chunks the catalog has no usable row for.
	// OrigSize is how much of the file they held, or -1 when that cannot be
	// worked out.
	Missing bool

	// lost says the row did not give a usable location for the chunk's data.
	lost bool
	// diskIdx indexes Archive.disks, or is -1 when no supplied disk holds this
	// chunk's bytes.
	diskIdx int
}

// Stored reports whether the chunk holds its data uncompressed.
func (c Chunk) Stored() bool { return c.Level == LevelStored }

// HasChecksum reports whether the catalog recorded a checksum for the chunk.
// Not every writer did: a backup can carry 0 in the field throughout, and a
// stored chunk never has one, so 0 means absent rather than a value to check
// against.
func (c Chunk) HasChecksum() bool { return c.Checksum != 0 }

// Empty reports whether the chunk holds nothing, which is how a zero-length
// file is recorded. It has no stored bytes and no checksum, so it comes back
// whether or not its disk was supplied.
func (c Chunk) Empty() bool { return c.Level == LevelEmpty }

// File is one backed-up file.
type File struct {
	Serial int
	// Name is the name as stored and Path the full path rebuilt from the
	// directory table, in the DOS form the backup recorded, as in
	// `C:\DOS\ATTRIB.EXE`.
	Name       string
	Path       string
	Size       int64
	Modified   time.Time
	Attributes uint32
	Status     int
	Chunks     []Chunk
	// NameLost marks a file the catalog has data for but no usable row, so its
	// name is made from its serial and it has no directory or date.
	NameLost bool

	// sizeLost says the row's size field was unreadable, and Size was worked
	// out from the chunks. cut says it could not be, so Size counts only what
	// was found and the file may be longer.
	sizeLost, cut bool

	// dirSer is the directory table row the file sits in, kept so Path can be
	// built after the whole directory table is read.
	dirSer int
}

// Recoverable reports whether every one of the file's chunks is on a disk that
// was supplied.
func (f *File) Recoverable() bool {
	if f.cut {
		return false
	}
	if len(f.Chunks) == 0 {
		// A file with no chunks has nothing to read, which is correct only
		// when the file is empty.
		return f.Size == 0
	}
	for _, c := range f.Chunks {
		if c.diskIdx < 0 && !c.Empty() {
			return false
		}
	}
	return true
}

// tableID identifies the seven tables the catalog holds.
type tableID int

const (
	tblDisk tableID = iota
	tblDir
	tblFile
	tblChunk
	tblJob
	tblText
	tblSession
	numTables
)

// tableSpecs pairs each table with its container member name and its complete
// field list. The member name identifies a table found through the directory;
// the field list identifies one found by scanning, where there is no name.
var tableSpecs = [numTables]struct {
	member string
	fields []string
}{
	tblDisk: {"IOADISK", []string{
		"SERIAL", "NUMDIRS", "NUMFILES", "VLSRDW", "USED_HI", "USED_LO",
		"FREE_HI", "FREE_LO", "LABEL", "VLSRDT", "DATETIME", "DRV_LTR", "HASDSKST",
	}},
	tblDir: {"IOADIR", []string{"SERIAL", "DISKSER", "DIRSER", "NAME"}},
	tblFile: {"IOAFILE", []string{
		"SERIAL", "DIRSER", "STATUS", "DISKSER", "ATTRIB", "SIZE_HI", "SIZE_LO",
		"DATETIME", "NAME",
	}},
	tblChunk: {"IOAARCF", []string{
		"SERIAL", "ORGSER", "SEQUENCE", "ORGSIZE", "COMPSIZE", "ARCDSKSE",
		"CHK_SUM", "COMP_LVL", "OFFS_HI", "OFFS_LO", "IS_LAST",
	}},
	tblJob: {"IOJOB", []string{
		"SERIAL", "JOBNUM", "NUMDISKS", "TGDRV", "TGDRVT", "HASPSW", "ISCUST",
		"ISCOMP", "CUSTDATE", "PASSWORD", "DESCR",
	}},
	tblText: {"IOTEXT", []string{"SERIAL", "DATATYPE", "DATATEXT"}},
	tblSession: {"IOSESS", []string{
		"SERIAL", "SESSFROM", "SESSTO", "JOBNUM", "DISKNUM", "SESSDATE",
	}},
}

func (id tableID) String() string { return tableSpecs[id].member }

// memberTableID returns the table a container member holds, if any. The .CDX
// members are FoxPro indexes over the same rows and carry nothing the restore
// needs.
func memberTableID(name string) (tableID, bool) {
	name = strings.ToUpper(name)
	if !strings.HasSuffix(name, ".DBF") {
		return 0, false
	}
	stem := strings.TrimSuffix(name, ".DBF")
	for id := range numTables {
		if stem == tableSpecs[id].member {
			return id, true
		}
	}
	return 0, false
}

// identifyTable matches a table against the specs by its field names, for the
// scan fallback where the member name is not available. The match must be
// exact: IOADIR and IOAFILE share three field names, so a subset test would
// confuse them.
func identifyTable(t *dbf.Table) (tableID, bool) {
	for id := range numTables {
		want := tableSpecs[id].fields
		if len(t.Fields) != len(want) {
			continue
		}
		if t.HasFields(want...) {
			return id, true
		}
	}
	return 0, false
}

// catalog is the decoded contents of the seven tables.
type catalog struct {
	disks      []DiskInfo
	dirs       []dirRow
	files      []File
	chunks     []Chunk
	job        Job
	selections []Selection
	sessions   []Session
}

type dirRow struct {
	serial   int
	diskSer  int
	parent   int
	name     string
	nameSeen bool // false when the name field was blank, which marks a root
}

// maxRowDiags bounds how many per-row problems one table reports. A table
// over a bad region fails one row per unrecovered sector, and thousands of
// identical lines would crowd out every other finding; a tally after them
// gives the total.
const maxRowDiags = 10

// rows walks a table's data records, skipping the control record at index 0
// and any record dBase has flagged deleted. A record that cannot be read is
// reported and the walk continues, so a bad sector costs its own rows only.
func rows(t *dbf.Table, id tableID, diag func(DiagnosticKind, string, ...any), fn func(dbf.Record) error) {
	if declared, err := controlCount(t); err == nil && declared != t.Len() {
		diag(DiagTableDamaged, "%s: control record says %d rows, table holds %d", id, declared, t.Len())
	}
	if t.DeclaredLen() != t.Len() {
		diag(DiagTableDamaged, "%s: header says %d rows, only %d fit in the member", id, t.DeclaredLen(), t.Len())
	}
	var bad int
	report := func(format string, args ...any) {
		bad++
		if bad <= maxRowDiags {
			diag(DiagTableDamaged, format, args...)
		}
	}
	for i := 1; i < t.Len(); i++ {
		r, err := t.Record(i)
		if err != nil {
			report("%s: row %d unreadable: %s", id, i, err)
			continue
		}
		if r.Deleted() {
			continue
		}
		if err := fn(r); err != nil {
			report("%s: row %d: %s", id, i, err)
		}
	}
	if bad > maxRowDiags {
		diag(DiagTableDamaged, "%s: and %d more bad rows", id, bad-maxRowDiags)
	}
}

// controlCount reads the row count out of a table's control record, which is
// its second field. The rest of that record's numeric fields are -1.
func controlCount(t *dbf.Table) (int, error) {
	if len(t.Fields) < 2 {
		return 0, fmt.Errorf("onestep: table has %d fields", len(t.Fields))
	}
	r, err := t.Record(0)
	if err != nil {
		return 0, err
	}
	n, err := r.Int(t.Fields[1].Name)
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// readCatalog decodes the tables listed in tables, which maps each table to its
// location. Missing tables are reported. Only the chunk table is fatal: without
// it nothing says where any data is, while a file missing from the file table
// is restored under a made-up name.
func readCatalog(tables map[tableID]*dbf.Table, diag func(DiagnosticKind, string, ...any)) (*catalog, error) {
	c := &catalog{}
	for id := range numTables {
		t, ok := tables[id]
		if !ok {
			diag(DiagTableMissing, "%s is missing from the catalog", id)
			continue
		}
		switch id {
		case tblDisk:
			c.readDisks(t, diag)
		case tblDir:
			c.readDirs(t, diag)
		case tblFile:
			c.readFiles(t, diag)
		case tblChunk:
			c.readChunks(t, diag)
		case tblJob:
			c.readJob(t, diag)
		case tblText:
			c.readSelections(t, diag)
		case tblSession:
			c.readSessions(t, diag)
		}
	}
	if _, ok := tables[tblChunk]; !ok {
		return nil, fmt.Errorf("onestep: catalog has no %s table", tblChunk)
	}
	return c, nil
}

func (c *catalog) readDisks(t *dbf.Table, diag func(DiagnosticKind, string, ...any)) {
	rows(t, tblDisk, diag, func(r dbf.Record) error {
		n := numbers{r: r}
		serial, err := r.Int("SERIAL")
		if err != nil {
			return err
		}
		label, _ := r.String("LABEL")
		letter, _ := r.String("DRV_LTR")
		stamp, _ := r.String("DATETIME")
		c.disks = append(c.disks, DiskInfo{
			Serial:   int(serial),
			Label:    label,
			Letter:   letter,
			Used:     n.pair("USED_HI", "USED_LO"),
			Free:     n.pair("FREE_HI", "FREE_LO"),
			Modified: parseStamp(stamp),
		})
		return n.err()
	})
}

func (c *catalog) readDirs(t *dbf.Table, diag func(DiagnosticKind, string, ...any)) {
	rows(t, tblDir, diag, func(r dbf.Record) error {
		n := numbers{r: r}
		serial, err := r.Int("SERIAL")
		if err != nil {
			return err
		}
		diskSer := n.get("DISKSER")
		parent := n.get("DIRSER")
		name, _ := r.String("NAME")
		c.dirs = append(c.dirs, dirRow{
			serial:   int(serial),
			diskSer:  int(diskSer),
			parent:   int(parent),
			name:     name,
			nameSeen: name != "",
		})
		return n.err()
	})
}

func (c *catalog) readFiles(t *dbf.Table, diag func(DiagnosticKind, string, ...any)) {
	rows(t, tblFile, diag, func(r dbf.Record) error {
		n := numbers{r: r}
		serial, err := r.Int("SERIAL")
		if err != nil {
			return err
		}
		name, _ := r.String("NAME")
		stamp, _ := r.String("DATETIME")
		dirSer := n.get("DIRSER")
		attrib := n.get("ATTRIB")
		status := n.get("STATUS")
		c.files = append(c.files, File{
			Serial:     int(serial),
			Name:       name,
			Size:       n.pair("SIZE_HI", "SIZE_LO"),
			Modified:   parseStamp(stamp),
			Attributes: uint32(attrib), //nolint:gosec // a DOS attribute word is 16 bits
			Status:     int(status),
			dirSer:     int(dirSer),
			sizeLost:   n.failed("SIZE_HI", "SIZE_LO"),
		})
		return n.err()
	})
}

// seqLost is the Sequence of a chunk whose row has no readable one. Real ones
// count from 1.
const seqLost = 0

func (c *catalog) readChunks(t *dbf.Table, diag func(DiagnosticKind, string, ...any)) {
	rows(t, tblChunk, diag, func(r dbf.Record) error {
		n := numbers{r: r}
		serial, err := r.Int("SERIAL")
		if err != nil {
			return err
		}
		file := n.get("ORGSER")
		seq := n.get("SEQUENCE")
		orig := n.get("ORGSIZE")
		comp := n.get("COMPSIZE")
		sum := n.get("CHK_SUM")
		level := n.get("COMP_LVL")
		last := n.get("IS_LAST")
		offset := n.pair("OFFS_HI", "OFFS_LO")
		if n.failed("ORGSER", "ORGSIZE") || orig < 0 {
			// The chunk cannot be put in a file, or would shift what follows it
			// there. Without the row it is a gap in its file's sequence.
			return cmp.Or(n.err(), fmt.Errorf("chunk %d has a size of %d", serial, orig))
		}
		if n.failed("SEQUENCE") {
			seq = seqLost
		}
		lost := n.failed("COMPSIZE", "COMP_LVL", "OFFS_HI", "OFFS_LO")
		if lost && orig > 0 {
			level = LevelStored // 0 would say the chunk is empty
		}
		c.chunks = append(c.chunks, Chunk{
			Serial:   int(serial),
			File:     int(file),
			Sequence: int(seq),
			OrigSize: orig,
			CompSize: comp,
			Offset:   offset,
			Checksum: uint32(int32(sum)), //nolint:gosec // stored as a signed decimal; the bits are the checksum
			Level:    int(level),
			Last:     last != 0,
			lost:     lost,
			diskIdx:  -1,
		})
		return n.err()
	})
}

func (c *catalog) readJob(t *dbf.Table, diag func(DiagnosticKind, string, ...any)) {
	var found bool
	rows(t, tblJob, diag, func(r dbf.Record) error {
		n := numbers{r: r}
		if found {
			diag(DiagTableDamaged, "%s holds more than one job record; using the first", tblJob)
			return nil
		}
		found = true
		number := n.get("JOBNUM")
		disks := n.get("NUMDISKS")
		compressed := n.get("ISCOMP")
		password := n.get("HASPSW")
		stamp, _ := r.String("CUSTDATE")
		descr, _ := r.String("DESCR")
		c.job = Job{
			Number:      int(number),
			Disks:       int(disks),
			Compressed:  compressed != 0,
			HasPassword: password != 0,
			Created:     parseStamp(stamp),
			Description: descr,
		}
		return n.err()
	})
	if !found {
		diag(DiagTableMissing, "%s holds no job record", tblJob)
	}
}

func (c *catalog) readSelections(t *dbf.Table, diag func(DiagnosticKind, string, ...any)) {
	rows(t, tblText, diag, func(r dbf.Record) error {
		n := numbers{r: r}
		kind := n.get("DATATYPE")
		text, _ := r.String("DATATEXT")
		if text == "" {
			return n.err()
		}
		c.selections = append(c.selections, Selection{Path: text, IsFile: kind == 2})
		return n.err()
	})
}

func (c *catalog) readSessions(t *dbf.Table, diag func(DiagnosticKind, string, ...any)) {
	rows(t, tblSession, diag, func(r dbf.Record) error {
		n := numbers{r: r}
		disk := n.get("DISKNUM")
		from := n.get("SESSFROM")
		to := n.get("SESSTO")
		stamp, _ := r.String("SESSDATE")
		c.sessions = append(c.sessions, Session{
			Disk:       int(disk),
			FirstChunk: int(from),
			LastChunk:  int(to),
			Date:       parseStamp(stamp),
		})
		return n.err()
	})
}

// numbers reads a row's numeric fields, remembering the ones that hold no
// number. They read as 0, which is a meaningful value for most of them, so err
// has to be reported for the row.
type numbers struct {
	r   dbf.Record
	bad []string
}

func (n *numbers) get(name string) int64 {
	v, err := n.r.Int(name)
	if err != nil {
		n.bad = append(n.bad, name)
	}
	return v
}

// pair joins a value split across a high and a low field. Every such pair in
// the samples has a zero high half, but the fields exist because the format
// allows a file larger than 4 GiB.
func (n *numbers) pair(hi, lo string) int64 {
	h, l := n.get(hi), n.get(lo)
	if h == 0 {
		return l
	}
	return h<<32 | l&0xffffffff
}

// failed reports whether any of the fields held no number.
func (n *numbers) failed(names ...string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return slices.Contains(n.bad, name) })
}

func (n *numbers) err() error {
	if len(n.bad) == 0 {
		return nil
	}
	return fmt.Errorf("no readable number in %s", strings.Join(n.bad, ", "))
}

// parseStamp decodes the catalog's 14-character timestamps. They carry no zone,
// having been written by a machine in its own local time, so they are read as
// local.
func parseStamp(s string) time.Time {
	s = strings.TrimSpace(s)
	if len(s) < 14 {
		return time.Time{}
	}
	t, err := time.ParseInLocation("20060102150405", s[:14], time.Local)
	if err != nil {
		return time.Time{}
	}
	return t
}
