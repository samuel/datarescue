# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `fstool` recognizes Nintendo Wii disc images from their header and reports
  them as unsupported. Their partitions are AES-encrypted and hold Nintendo's
  FST filesystem, so this is detection only and reading is not supported.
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
- `extfs.FS.Diagnostics` returns `[]extfs.Diagnostic`.

### Fixed

- 86F: a sector with a CRC error could be returned as good data.
- 1-Step: a lost or damaged catalog row moved the rest of its file. It now leaves
  a recorded hole, and unreadable numbers in the catalog are reported.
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
- A ddrescue map listing no blocks is no longer treated as no map.
