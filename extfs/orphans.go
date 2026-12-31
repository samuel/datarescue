package extfs

import (
	"fmt"
	"slices"
)

// firstFileInode is the first inode number an ordinary file can have. Those
// below it are reserved for the root directory, the journal and the like.
const firstFileInode = 11

// WalkOrphans calls fn for every inode in use that no directory in the tree
// names, which is where files end up when the directory holding them is lost.
// includeFree adds the inodes marked free, whose blocks may have been given to
// other files since they were deleted.
//
// A path is made up from the inode number. The contents of an orphaned directory
// are reported under it with the names it gives them. The entry passed to fn
// holds the inode number and, for a name that came from a directory, the name.
func (fs *FS) WalkOrphans(includeFree bool, fn WalkFunc) ([]WalkIssue, error) {
	reached := make(map[uint32]struct{})
	if _, err := fs.Walk(func(_ string, e *DirEntry, _ *Inode) error {
		reached[e.Inode] = struct{}{}
		return nil
	}); err != nil {
		return nil, err
	}

	w := &orphanWalker{fs: fs, fn: fn, inodes: make(map[uint32]*Inode)}
	var order []uint32
	found, err := fs.WalkInodes(includeFree, func(num uint32, ino *Inode) error {
		_, ok := reached[num]
		if ok || num < firstFileInode || slices.Contains(fs.sb.hidden[:], num) || ino.Flags&InodeFlagEAInode != 0 ||
			ino.fileType() == FileTypeUnknown || ino.Size == 0 {
			return nil
		}
		w.inodes[num] = ino
		order = append(order, num)
		return nil
	})
	for _, is := range found {
		w.issues = append(w.issues, WalkIssue{Err: fmt.Errorf("extfs: %s", is.Detail)})
	}
	if err != nil {
		return w.issues, err
	}

	// An orphan another orphan names is reported under that one. The second
	// pass takes what the first leaves, which is directories naming each other.
	named := make(map[uint32]struct{})
	for _, num := range order {
		if ino := w.inodes[num]; ino.IsDir() {
			entries, _ := fs.ReadDir(ino, false) // the error is reported when the directory is walked
			for _, e := range entries {
				if e.Name != "." && e.Name != ".." && e.Inode != num {
					named[e.Inode] = struct{}{}
				}
			}
		}
	}
	for _, all := range []bool{false, true} {
		for _, num := range order {
			if _, ok := named[num]; ok && !all {
				continue
			}
			ino, ok := w.inodes[num]
			if !ok {
				continue
			}
			path := fmt.Sprintf("inode-%08d", num)
			if ino.IsRegular() {
				path += ".bin"
			}
			if err := w.walk(path, &DirEntry{Inode: num, FileType: ino.fileType()}); err != nil {
				return w.issues, err
			}
		}
	}
	return w.issues, nil
}

type orphanWalker struct {
	fs *FS
	fn WalkFunc
	// inodes holds the orphans not reported yet.
	inodes map[uint32]*Inode
	issues []WalkIssue
}

func (w *orphanWalker) walk(path string, e *DirEntry) error {
	ino, ok := w.inodes[e.Inode]
	if !ok {
		return nil
	}
	delete(w.inodes, e.Inode)
	if err := w.fn(path, e, ino); err != nil {
		return err
	}
	if !ino.IsDir() {
		return nil
	}
	entries, err := w.fs.ReadDir(ino, false)
	if err != nil {
		w.issues = append(w.issues, WalkIssue{Path: path, Err: err})
	}
	for _, c := range entries {
		if c.Name == "." || c.Name == ".." {
			continue
		}
		if err := w.walk(path+"/"+c.Name, c); err != nil {
			return err
		}
	}
	return nil
}
