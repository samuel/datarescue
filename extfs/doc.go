// Package extfs reads ext2, ext3 and ext4 filesystems, read-only and aimed at
// recovery from a damaged image.
//
// The superblock and group descriptor table both fall back to their backup
// copies at the sparse-super groups, and a backup is accepted only when its own
// fields agree with the geometry that located it. Directory data is parsed one
// block at a time, since entries never span a block in ext2 and a corrupt
// rec_len should therefore cost only its own block. Reading an inode's data
// tolerates unreadable indirect pointer blocks by reporting the gap instead of
// abandoning the file.
//
// Where an ext4 volume records checksums of its metadata they are verified, and
// what does not match is treated as damage. The journal is not replayed, and an
// encrypted volume is refused.
//
// Format references:
//
//	https://www.nongnu.org/ext2-doc/ext2.html
//	https://www.kernel.org/doc/html/latest/filesystems/ext4/globals.html
package extfs
