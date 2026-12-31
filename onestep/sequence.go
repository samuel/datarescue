package onestep

import (
	"cmp"
	"slices"
)

// orderChunks puts a file's chunks in file order, with a stand-in wherever the
// catalog has no usable row, so that a lost row leaves a hole instead of moving
// everything after it.
//
// A file's chunks are numbered from 1 and written one after another, so
// SEQUENCE and SERIAL advance together. The offset between them that most rows
// agree on supplies a sequence number that would not read and exposes one that
// is wrong.
func (a *Archive) orderChunks(f *File, rows []Chunk) []Chunk {
	// Until chunks supply a lost size, nothing says how long the file is.
	f.cut = f.sizeLost
	if len(rows) == 0 {
		return nil
	}
	slices.SortStableFunc(rows, func(x, y Chunk) int { return cmp.Compare(x.Serial, y.Serial) })

	var sum int64
	for _, c := range rows {
		sum += c.OrigSize
	}
	shift, ok := sequenceShift(rows)
	if !ok {
		if f.sizeLost || sum != f.Size {
			a.diags.add(DiagChunkCountMismatch,
				"%s: none of its %d chunks has a readable sequence number and some are missing, so none can be placed", f.Path, len(rows))
			return []Chunk{missingChunks(-1)}
		}
		shift = 1 - rows[0].Serial // they are all here, so the first is the first
	}

	out := make([]Chunk, 0, len(rows))
	var gaps []int // indexes in out
	var prev int
	var found, between int64
	for _, c := range rows {
		seq := c.Serial + shift
		switch {
		case c.Sequence == seqLost && seq > prev:
			c.Sequence = seq
		case c.Sequence != seq || seq <= prev:
			a.diags.add(DiagChunkCountMismatch,
				"%s: chunk %d is recorded as number %d of the file, which its neighbors contradict, so it is not used", f.Path, c.Serial, c.Sequence)
			continue
		}
		if n := int64(seq - prev - 1); n > 0 {
			// Every chunk but a file's last is full.
			gaps = append(gaps, len(out))
			out = append(out, missingChunks(n*ChunkSize))
			between += n * ChunkSize
		}
		out = append(out, c)
		found += c.OrigSize
		prev = seq
	}
	return a.closeGaps(f, out, gaps, found, between)
}

// closeGaps checks the size of the holes against the file's own size, and adds
// the hole at the end when the last chunk is among the missing.
func (a *Archive) closeGaps(f *File, chunks []Chunk, gaps []int, found, between int64) []Chunk {
	whole := len(chunks) > 0 && chunks[len(chunks)-1].Last
	if f.sizeLost {
		f.Size, f.cut = found+between, !whole
		if !f.NameLost {
			a.diags.add(DiagChunkCountMismatch, "%s: its size is unreadable; its chunks hold %d bytes", f.Path, f.Size)
		}
		return chunks
	}
	missing := f.Size - found
	if !whole && missing > between {
		gaps = append(gaps, len(chunks))
		chunks = append(chunks, missingChunks(missing-between))
		between = missing
	}
	if len(gaps) == 0 {
		return chunks
	}
	if between != missing {
		// The sizes disagree. One hole must still be what the file lacks; how
		// several share it is unknown, so the read stops at the first.
		size := int64(-1)
		if len(gaps) == 1 && missing > 0 {
			size = missing
		}
		for _, i := range gaps {
			chunks[i].OrigSize = size
		}
	}
	a.diags.add(DiagChunkCountMismatch,
		"%s: the catalog has no usable row for some of its chunks, which held %d of its %d bytes", f.Path, max(missing, 0), f.Size)
	return chunks
}

// missingChunks stands in for chunks holding size bytes between them, or an
// unknown number when size is -1.
func missingChunks(size int64) Chunk {
	return Chunk{OrigSize: size, Level: LevelStored, Missing: true, diskIdx: -1}
}

// sequenceShift is the difference between SEQUENCE and SERIAL that most rows
// agree on, the earliest where there is a tie. It reports false when no row
// has a sequence number.
func sequenceShift(rows []Chunk) (int, bool) {
	votes := make(map[int]int)
	var best int
	for _, c := range rows {
		if c.Sequence != seqLost {
			votes[c.Sequence-c.Serial]++
		}
	}
	for _, c := range rows {
		if s := c.Sequence - c.Serial; c.Sequence != seqLost && votes[s] > votes[best] {
			best = s
		}
	}
	return best, len(votes) > 0
}
