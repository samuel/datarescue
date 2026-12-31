package fat

import (
	"errors"
	"fmt"
)

// OrphanChain describes a cluster chain allocated in the FAT but not reachable
// from any directory entry in the directory tree.
type OrphanChain struct {
	StartCluster uint32
	Clusters     []uint32
	// Size is the raw on-disk byte count, len(Clusters) × ClusterSize.
	Size int64
	// Cut is why the chain has no proper end, or nil when it does. Clusters
	// then holds only the part that is known.
	Cut error
	// LooksLikeDir is true when the chain begins with a directory's "." entry;
	// Entries is then populated.
	LooksLikeDir bool
	Entries      []*DirectoryEntry
	// Named is true when a directory that is itself an orphan names the chain.
	Named bool
}

// FindOrphans returns the cluster chains that are allocated in the FAT but not
// reachable from the root directory. Orphans that parse as directories are
// followed, so chains reachable only from another orphan are also returned.
func (f *FAT) FindOrphans() ([]*OrphanChain, error) {
	t, err := f.MergedTable()
	if err != nil {
		return nil, err
	}
	reachable, err := f.buildReachableSet(t)
	if err != nil {
		return nil, err
	}

	// The entries past the last real cluster are the table's own slack, not
	// clusters: a chain running into them has no data region to read, and
	// counting them inflates the orphan's size with bytes the volume does not
	// have. AllocationSummary is bounded the same way, so the two agree on
	// what "orphaned" adds up to.
	last := f.lastDataCluster()

	// allocated reports whether the table is known to give c to some chain.
	allocated := func(c uint32) bool {
		if c < 2 || int64(c) >= int64(t.Len()) || int64(c) > last || !t.Readable(c) {
			return false
		}
		e := t.Entries[c]
		return e != TableEntryFree && e != TableEntryBadSector
	}

	// A cluster some entry points at is in the middle of a chain. Entries 0
	// and 1 are reserved and hold the media descriptor and volume flags, so
	// their values are not cluster pointers.
	pointed := make(map[uint32]struct{}, t.Len())
	for i, e := range t.Entries {
		if i >= 2 && e >= 2 && e <= 0x0FFFFFEF {
			pointed[uint32(e)] = struct{}{}
		}
	}

	byCluster := make(map[uint32]*OrphanChain) // every orphaned cluster, by the first chain holding it
	var orphans []*OrphanChain
	free := func(c uint32) bool {
		_, reached := reachable[c]
		_, taken := byCluster[c]
		return !reached && !taken && allocated(c)
	}
	add := func(start uint32) {
		clusters, final, cut := t.Cluster(start)
		if cut == nil {
			cut = chainEnd(start, final)
		}
		for i, c := range clusters {
			if int64(c) > last {
				clusters = clusters[:i]
				cut = fmt.Errorf("fat: chain starting at %d leaves the volume at cluster %d", start, c)
				break
			}
		}
		o := &OrphanChain{
			StartCluster: start,
			Clusters:     clusters,
			Size:         int64(len(clusters)) * int64(f.ClusterSize),
			Cut:          cut,
		}
		for _, c := range clusters {
			if _, ok := byCluster[c]; !ok {
				byCluster[c] = o
			}
		}
		orphans = append(orphans, o)
	}

	end := min(int64(t.Len())-1, last)
	for i := int64(2); i <= end; i++ {
		c := uint32(i) //nolint:gosec // bounded by the table's length
		if _, ok := pointed[c]; !ok && free(c) {
			add(c)
		}
	}
	// What is left has no head: each cluster is pointed at by another, so the
	// chain is a loop. It is read from its lowest cluster.
	for i := int64(2); i <= end; i++ {
		if c := uint32(i); free(c) { //nolint:gosec // bounded by the table's length
			add(c)
		}
	}

	// Follow the orphans that are directories. The list grows as they name
	// chains nothing else led to.
	for i := 0; i < len(orphans); i++ {
		o := orphans[i]
		if !f.startsDirectory(o.Clusters[0]) {
			continue
		}
		o.LooksLikeDir = true
		raw, lost, _ := f.readDirClusters(o.Clusters) // what did not read is in lost
		o.Entries = f.processRawDirectory(decodeRawEntries(raw), lost, true)
		for _, e := range o.Entries {
			if e.Name == "." || e.Name == ".." || e.FirstCluster == o.StartCluster {
				continue
			}
			if free(e.FirstCluster) {
				add(e.FirstCluster)
			}
			if named, ok := byCluster[e.FirstCluster]; ok && named.StartCluster == e.FirstCluster {
				named.Named = true
			}
		}
	}
	return orphans, nil
}

// startsDirectory reports whether the cluster begins with the "." entry every
// subdirectory has first.
func (f *FAT) startsDirectory(cluster uint32) bool {
	off, err := f.ClusterOffset(cluster)
	if err != nil {
		return false
	}
	var raw [DirEntrySize]byte
	if _, err := f.readAt(off, raw[:]); err != nil {
		return false
	}
	return string(raw[:11]) == ".          " && raw[11]&DirectoryEntryAttributeSubdirectory != 0
}

// OpenOrphan returns a Reader over an orphan's clusters. The FAT does not record
// how much of the last cluster was the file's, so the whole of it is returned,
// and a chain that was cut ends with an error.
func (f *FAT) OpenOrphan(o *OrphanChain) (*Reader, error) {
	if len(o.Clusters) == 0 {
		return nil, errors.New("fat: the chain has no clusters")
	}
	r := f.newReader(o.Clusters, o.Size, o.Cut)
	r.openEnded = true
	return r, nil
}

// WalkOrphanDir is Walk for the directory at the head of an orphan chain.
func (f *FAT) WalkOrphanDir(o *OrphanChain, fn WalkFunc) ([]WalkIssue, error) {
	w := &walker{f: f, fn: fn, visited: make(map[uint32]struct{})}
	err := w.walk("", o.StartCluster)
	return w.issues, err
}

// buildReachableSet returns every cluster reachable from the root directory.
func (f *FAT) buildReachableSet(t Table) (map[uint32]struct{}, error) {
	reachable := make(map[uint32]struct{})
	if f.Type == TypeFAT32 {
		markChainReachable(t, reachable, f.RootCluster)
	}
	_, err := f.Walk(func(_ string, e *DirectoryEntry) error {
		markChainReachable(t, reachable, e.FirstCluster)
		return nil
	})
	return reachable, err
}

// markChainReachable adds every cluster of startCluster's chain to reachable.
func markChainReachable(t Table, reachable map[uint32]struct{}, startCluster uint32) {
	if startCluster < 2 {
		return
	}
	for c := startCluster; ; {
		if _, ok := reachable[c]; ok {
			return
		}
		reachable[c] = struct{}{}
		if int64(c) >= int64(t.Len()) || !t.Readable(c) {
			return
		}
		e := t.Entries[c]
		if e < 2 || e > 0x0FFFFFEF {
			return
		}
		c = uint32(e)
	}
}
