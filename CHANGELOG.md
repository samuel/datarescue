# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.2.0] - 2026-12-31

### Added

- `fstool` recognizes Nintendo Wii disc images from their header and reports
  them as unsupported. Their partitions are AES-encrypted and hold Nintendo's
  FST filesystem, so this is detection only and reading is not supported.
- `fstool` and `cuetool verify` read HFS+ and HFSX volumes, including one inside
  an HFS wrapper. Files stored compressed are reported and not read.
- `fstool` reads UDF volumes, revisions 1.02 to 2.50. A disc with both UDF and ISO
  9660 is now read through UDF; `-fs iso` picks the other.
- `fstool info` names every filesystem in an image that has more than one, with
  the flags that open each. `cuetool verify` checks all of them, UDF included; its
  JSON report has a `filesystems` list in place of `filesystem`.
- `fstool` finds HFS volumes and partition tables in an image of 2352- or 2336-byte
  CD sectors, so the Mac side of a hybrid disc can be read from a raw rip.
- An MBR beside an Apple partition map is read when the map leads to nothing.
- `fstool` reads ext4 volumes: extent trees, 64-bit block numbers, files stored in
  their inode and all layouts of the group metadata. Metadata checksums are used
  to find damage that a read did not report. An encrypted volume is named and
  refused.
- `fstool` reads GUID partition tables, using the copy at the end of the disk for
  what the first has lost.
- `fstool` opens a FAT32 volume from its backup boot sector, an HFS volume from
  its spare master directory block, and an ISO 9660 disc from its Joliet
  descriptor when the first copy is lost.
- `fstool extract -orphans` writes the data no directory entry names, on FAT and
  ext2/ext3 volumes. `fstool orphans` now also answers for ext2/ext3, and
  `-unallocated` includes inodes marked free.
- `fstool -names` picks which names an ISO 9660 disc is read with, and the long
  names of ISO 9660:1999 are read.
- The `hfs` package has `OpenFileAt` and `OpenForkAt` for reading at any offset,
  and `Volume.FS` for use with `io/fs`.
- `1steptool` restores files whose catalog row was lost, as `file-NNNNNNNN.bin`,
  and uses a disk whose header is damaged.
- CD-ROM XA (Mode 2) discs: `fstool` and `cuetool` read their filesystems,
  `cuetool verify` checks the EDC of Form 1 and Form 2 sectors, and `cuetool
  export` writes a Form 1 track as an ordinary ISO. Form 2 files, as on a Video
  CD, are extracted in full.
- `fstool` opens an image of 2336-byte sectors.
- `fstool` opens FAT floppies from before DOS 4.0, whose boot sector has no
  extended signature.
- `fstool ls -l` shows the targets of ext2/ext3 symlinks.
- `disctool rip` stops cleanly on an interrupt, writing the map and cue sheet
  for the sectors it read.

### Changed

- No tool overwrites a file it is reading from, or one it already wrote in the
  same run, even with `-f`.
- An existing `.map` beside an output needs `-f`, which removes it.
- A map whose name is taken by a recovered file is written as
  `<name>.rescue.map`.
- `fstool extract -contiguous` reports the files it reads that way and exits 1.
- `1steptool` does not use a disk of another backup, and `extract` exits 3 when
  given one.
- `ddrescue.NewReader` returns an error for overlapping blocks.
- Damage noticed while opening a volume or archive, or while reading a file, now
  counts in `verify` and `extract`, which exit 1 for it.
- A path that is not found exits 3 when the whole index could be read and 1 when
  part of it was lost, in every tool.
- `qictool extract` and `verify` take paths as arguments, and the commands that
  take none refuse them.
- Bad `-fat-policy`, `-tz`, `-sector-size` and `qictool -volume` values, and an
  `-offset` past the end of the image, exit 2.
- `cuetool export -tracks` exits 3 when a named track does not exist.
- `cuetool verify -json` has `partial_last_sector`, `missing_sectors` and
  `notes`.
- `diskimage.Options.Accept` is given the size a volume can cover and returns a
  `Match`, which ranks a volume known only by a spare header below any other.
- `mbr.Partitions` returns `ErrChain` with the partitions it found when an
  extended partition's chain is broken.
- `qictool extract` and `verify` report the range of a file that comes from a
  segment whose compressed data is damaged, and count the file as unsound.
- `disctool rip -format iso` rips only data: it ends at the audio track after it,
  and `-session N` no longer starts at an audio track.
- `disctool rip` writes a Mode 2 disc as BIN/CUE unless told otherwise.
- `cuetool` refuses a cue sheet whose file is not `BINARY`, and leaves a data
  track's in-file pregap out of its ISO.
- `iso.OpenReaderWithSectorSize` accepts 2336. `iso.Geometries` replaces
  `iso.DataOffset` and `iso.ReadUserData`, and `iso.Extent` has `Form2`.
- `fstool cat` refuses symlinks, devices, pipes and sockets, and exits 3.
- `fstool ls` and `orphans` escape control characters in names.
- `-fat-policy copy0` and `copy1` name the copy on the disk, and fail when that
  copy could not be read.
- `fat.FAT.ReadClusterChain` is removed; use `OpenClusterChain`. `fat.FAT` has
  `VolumeID`, and `extfs.FS` has `ReadLink`.
- `extfs.FS.Diagnostics` returns `[]extfs.Diagnostic`.
- FAT short names are decoded as code page 437.
- `fat.Table.Cluster`, `fat.FAT.OpenClusterChain` and `fat.FAT.ChainExtents`
  return the known part of a broken chain. `fat.AllocationSummary` has `Unknown`.

### Fixed

- `disctool rip` on macOS hung at the data track of a Mode 2 disc when ripping to
  BIN/CUE.
- `cuetool verify` did not look for a filesystem in a later session, so an enhanced
  music CD was reported as having none. `fstool` could not list the ISO 9660 files
  of an ISO made from such a session.
- `disctool rip -cooked-fallback` on macOS failed for every sector of a CD with an
  audio track, or could read from the wrong place on the disc.
- 86F: a sector with a CRC error could be returned as good data.
- `fstool info` read a FAT32 volume's label, serial number and system ID from the
  wrong place.
- FAT: an impossible date was turned into a different one.
- ext2/ext3: a directory loop was skipped without a word, one through the root
  was listed twice, and a volume larger than its image was not reported.
- ext2/ext3: a corrupt directory size in a volume with a corrupt block count could
  keep a walk busy for minutes.
- ISO 9660: a Joliet name lost everything after a semicolon, and identifiers could
  keep their padding.
- AppleDouble: an unknown date was written as 2000-01-01, and one before 1931 as a
  date in the future.
- 86F: sectors not aligned to the image's bytes, or lying across the index hole,
  were not found; a bad copy of a sector could hide a good one; and a track
  shorter than the nominal length was an error.
- `disctool`: the gap between two sessions was read sector by sector and counted
  as bad, and recordable discs could report tracks that do not exist.
- `cuetool verify` blamed a fragmented file for damage to the files between its
  parts, reported silence as repeated sectors, and took sectors the rip had
  zero-filled for a sign of a stale map.
- 1-Step: a lost or damaged catalog row moved the rest of its file. It now leaves
  a recorded hole, and unreadable numbers in the catalog are reported.
- 1-Step: a file whose size and chunk rows were all unusable came back as a whole,
  empty file.
- QIC: scanning past an unreadable segment lost files after it and merged others,
  and `-volume` returned the first volume's data.
- ext2/ext3 and HFS: a block or extent past the end of the volume returned the
  next partition's bytes.
- ISO 9660: extended attributes were returned as file data, and a corrupt size
  could write gigabytes of zeros. Interleaved files and volumes with logical
  blocks other than 2048 bytes are reported as unsupported.
- FAT32: the reserved top bits of a cluster number are ignored.
- `disctool`: unreadable data sectors before an audio track, and unreadable
  pregap sectors, were recorded as recovered; audio track boundaries in the cue
  sheet were wrong; on macOS a short read counted as a whole sector.
- ext2/ext3: a backup superblock left by an older filesystem, or belonging to a
  partition further on, was opened as a volume.
- `fstool -offset` and `-partition` stopped at the first format that could not be
  ruled out.
- A lost extended boot record hid every partition on the disk, and a second
  extended partition was ignored.
- Apple partition map: losing the first entry doubled every partition's offset,
  and an unreadable block 0 made the map unusable.
- ISO 9660: one unreadable volume descriptor lost the Joliet names after it.
- FAT: a corrupt boot sector could ask for gigabytes of memory.
- `fstool verify` did not read resource forks.
- `fstool`: damage to an Apple partition map was not shown, a partition whose map
  entry was lost was reported as a usage error, and `-fs` hid that a volume
  descriptor was never recovered.
- ISO 9660, HFS and ext2/ext3: a damaged directory sector, a catalog chain cut
  short, and an entry whose inode was emptied were not reported.
- `cuetool verify`: a truncated BIN was reported clean, one damaged sector header
  marked its whole track, every Apple disc exited 1 for its driver partitions,
  and what kept a filesystem from being found was not printed.
- `1steptool catalog` and `qictool decompress -o -` exit 1 for damage, not 3.
- A path given twice to `fstool extract` failed the run.
- FAT: a file or directory with a broken cluster chain recovered nothing. The
  clusters before the break are now used, and `extract` fills the rest.
- FAT: table copies that lost different sectors are combined, and two different
  end-of-chain markers are no longer a conflict.
- `fstool ls -deleted` did nothing, and long names of deleted files were cut to 13
  characters.
- FAT: accented short names were written as `_`, so two files could collide.
  Long names with characters outside the basic plane, or with a part missing, were
  wrong.
- FAT: `orphans` missed chains that loop.
- ext2/ext3: one unreadable directory block lost every name after it, and a
  zeroed group descriptor table was used instead of its backup.
- HFS: a lost catalog header lost the volume, and a damaged extents overflow node
  lost the records after it.
- HFS: volumes with allocation blocks over 64 KiB were refused, and part of the
  data before a bad sector was dropped.
- ISO 9660: Rock Ridge names and symlink targets continued in another area were
  lost, and symlink targets could have extra or missing slashes.
- ISO 9660: a lost directory sector hid every directory under it, and an
  unreadable Joliet root lost the disc.
- ISO 9660: a raw sector missing only its error correction data counted as lost.
- QIC: an end-of-data segment cost the data segment before it, a file that had
  lost its end cost the catalog, and one bad sector in the catalog could cost
  every file. The scan and the rest of the catalog now complete each other.
- QIC: a damaged segment header cost its segment, and a damaged medium record made
  a Windows 98 archive read as a Windows 95 one.
- QIC and 1-Step: one bad sector cost a whole segment or stored chunk.
- 1-Step: one bad sector in the catalog or in a disk header made the set
  unopenable, a corrupt catalog offset hid the catalog, and a corrupt chunk serial
  could hang.
- 1-Step: a chunk running past the end of a disk's data returned catalog bytes,
  and a file with no chunk rows read as empty.
- Corrupt FAT and ext2/ext3 directory and group sizes could ask for gigabytes of
  memory.
- A ddrescue map listing no blocks is no longer treated as no map.

## [0.1.1] - 2026-10-22

### Fixed

- ISO 9660: a disc whose Rock Ridge records carry no names is read with its Joliet
  names instead of the short ones.

## [0.1.0] - 2026-10-22

First release.

[Unreleased]: https://github.com/samuel/datarescue/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/samuel/datarescue/compare/v0.1.1...v0.2.0
[0.1.1]: https://github.com/samuel/datarescue/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/samuel/datarescue/releases/tag/v0.1.0
