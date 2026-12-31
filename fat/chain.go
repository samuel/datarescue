package fat

import (
	"errors"
	"fmt"
	"slices"
)

// walkChain follows the chain starting at first through a table of n entries,
// asking next for each cluster's entry. The clusters reached before an error
// are returned with it: they are the part of the chain that is known.
func walkChain(first uint32, n int, next func(uint32) (TableEntry, error)) ([]uint32, TableEntry, error) {
	if first < 2 {
		return nil, 0, fmt.Errorf("fat: cluster %d is reserved", first)
	}
	var ents []uint32
	seen := make(map[uint32]struct{})
	c := first
	for {
		if _, sn := seen[c]; sn {
			return ents, 0, fmt.Errorf("fat: cluster %d in chain starting at %d loops", c, first)
		}
		seen[c] = struct{}{}
		if int64(c) >= int64(n) {
			// Not counted as one of the chain's clusters: a number past the
			// table is not a cluster of this volume, and appending it makes
			// every size derived from the chain one cluster too large.
			return ents, TableEntry(c), fmt.Errorf("fat: cluster %d in chain starting at %d past end of table", c, first)
		}
		ents = append(ents, c)
		e, err := next(c)
		if err != nil {
			return ents, 0, fmt.Errorf("fat: cluster %d in chain starting at %d %w", c, first, err)
		}
		if e < 0x00000002 || e > 0x0FFFFFEF {
			return ents, e, nil
		}
		c = uint32(e)
	}
}

var (
	errEntryUnreadable = errors.New("lies in an unreadable region of the FAT")
	errCopiesDisagree  = errors.New("has different entries in the two FAT copies, a mismatched fat; " +
		"a -fat-policy override can pick a copy")
)

// Cluster returns the clusters of the chain starting at firstCluster and the
// entry that ended it. On an error the clusters are the part that is known.
func (t Table) Cluster(firstCluster uint32) ([]uint32, TableEntry, error) {
	return walkChain(firstCluster, len(t.Entries), func(c uint32) (TableEntry, error) {
		if !t.Readable(c) {
			return 0, errEntryUnreadable
		}
		return t.Entries[c], nil
	})
}

// endOfChain reports whether the entry marks the last cluster of a chain. Any
// of eight values does.
func (e TableEntry) endOfChain() bool { return e >= TableEntryEOC8 }

// sameEntry reports whether two entries mean the same thing.
func sameEntry(a, b TableEntry) bool {
	return a == b || a.endOfChain() && b.endOfChain()
}

// chainEnd is the error for a chain that ended with something other than an
// end-of-chain marker, or nil.
func chainEnd(first uint32, final TableEntry) error {
	switch {
	case final.endOfChain():
		return nil
	case final == TableEntryBadSector:
		return fmt.Errorf("fat: cluster chain starting at %d has bad sectors", first)
	case final == TableEntryFree:
		return fmt.Errorf("fat: cluster chain starting at %d runs into a cluster marked free", first)
	}
	return fmt.Errorf("fat: cluster chain starting at %d has invalid endpoint %08x", first, uint32(final))
}

// MergedTable reconciles the FAT copies into one best-effort table, entry by
// entry. A copy whose sector was unreadable has no say. Where the readable
// copies disagree and one side is free the other side wins, and the earlier
// copy wins the irreconcilable rest. An entry is unknown only when every copy
// lost it. The result is cached.
func (f *FAT) MergedTable() (Table, error) {
	// merged is declared under mu; nothing this function calls takes it.
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.merged != nil {
		return *f.merged, nil
	}
	if len(f.Tables) == 0 {
		return Table{}, errors.New("fat: no FAT tables loaded")
	}
	if len(f.Tables) == 1 {
		f.merged = &f.Tables[0]
		return *f.merged, nil
	}
	merged := Table{Entries: slices.Clone(f.Tables[0].Entries)}
	for i := range merged.Entries {
		c := uint32(i) //nolint:gosec // a table has at most 2^28 entries
		var known bool
		var val TableEntry
		for _, t := range f.Tables {
			if i >= t.Len() || !t.Readable(c) {
				continue
			}
			if !known || val == TableEntryFree {
				val = t.Entries[i]
			}
			known = true
		}
		merged.Entries[i] = val
		if known {
			continue
		}
		if n := len(merged.Unreadable); n > 0 && merged.Unreadable[n-1].End == c {
			merged.Unreadable[n-1].End = c + 1
			continue
		}
		merged.Unreadable = append(merged.Unreadable, EntryRange{Start: c, End: c + 1})
	}
	f.merged = &merged
	return merged, nil
}

// resolveClusterChain returns the ordered cluster list for a chain, using the
// FAT copy that ChainPolicy selects. When the chain is broken it returns the
// clusters known to belong to it along with the error.
func (f *FAT) resolveClusterChain(cluster uint32) ([]uint32, error) {
	if len(f.Tables) == 0 {
		return nil, errors.New("fat: no FAT tables loaded")
	}
	clusters, final, err := f.chainByPolicy(cluster)
	if err != nil {
		return clusters, err
	}
	return clusters, chainEnd(cluster, final)
}

func (f *FAT) chainByPolicy(cluster uint32) ([]uint32, TableEntry, error) {
	switch f.ChainPolicy {
	case ChainPolicyCopy0:
		return f.copyChain(0, cluster)
	case ChainPolicyCopy1:
		return f.copyChain(1, cluster)
	case ChainPolicyBestEffort:
		t, err := f.MergedTable()
		if err != nil {
			return nil, 0, err
		}
		return t.Cluster(cluster)
	default:
		return f.strictChain(cluster)
	}
}

// copyChain follows the chain through one copy, numbered as it is on the disk.
func (f *FAT) copyChain(n int, cluster uint32) ([]uint32, TableEntry, error) {
	i := slices.Index(f.TableCopies, n)
	if i < 0 {
		return nil, 0, fmt.Errorf("fat: FAT copy %d was not read", n)
	}
	return f.Tables[i].Cluster(cluster)
}

// strictChain follows the chain through both copies at once and requires them
// to agree. An entry only one copy could supply is taken from that copy, and so
// is one the other copy has as free. Where both hold a value, a copy whose
// chain reaches a valid end is used over one whose chain does not. When both
// do, the disagreement is real and the chain is known only up to that point;
// another ChainPolicy can override it.
func (f *FAT) strictChain(cluster uint32) ([]uint32, TableEntry, error) {
	if len(f.Tables) < 2 {
		return f.Tables[0].Cluster(cluster)
	}
	t := f.Tables[:2]
	n := min(t[0].Len(), t[1].Len())
	only := -1 // the copy that supplies the rest of the chain, once one is chosen
	var noted bool
	use := func(copyIndex int, c uint32, why string) TableEntry {
		if !noted {
			noted = true
			f.diag(DiagChainCopyFallback, "fat: chain starting at %d: at cluster %d table %d %s, using table %d",
				cluster, c, f.TableCopies[1-copyIndex], why, f.TableCopies[copyIndex])
		}
		return t[copyIndex].Entries[c]
	}
	return walkChain(cluster, n, func(c uint32) (TableEntry, error) {
		read0, read1 := t[0].Readable(c), t[1].Readable(c)
		switch {
		case !read0 && !read1:
			return 0, errEntryUnreadable
		case !read0:
			return use(1, c, "is unreadable"), nil
		case !read1:
			return use(0, c, "is unreadable"), nil
		}
		e0, e1 := t[0].Entries[c], t[1].Entries[c]
		switch {
		case sameEntry(e0, e1):
			return e0, nil
		case only >= 0:
			return t[only].Entries[c], nil
		case e0 == TableEntryFree:
			return use(1, c, "marks it free"), nil
		case e1 == TableEntryFree:
			return use(0, c, "marks it free"), nil
		}
		ends0, ends1 := t[0].endsFrom(e0), t[1].endsFrom(e1)
		if ends0 == ends1 {
			return 0, errCopiesDisagree
		}
		only = 0
		if ends1 {
			only = 1
		}
		return use(only, c, "has an invalid chain"), nil
	})
}

// endsFrom reports whether following e through this copy reaches an
// end-of-chain marker.
func (t Table) endsFrom(e TableEntry) bool {
	if e < 2 || e > 0x0FFFFFEF {
		return e.endOfChain()
	}
	_, final, err := t.Cluster(uint32(e))
	return err == nil && final.endOfChain()
}
