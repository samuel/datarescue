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
- A ddrescue map listing no blocks is no longer treated as no map.
