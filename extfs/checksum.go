package extfs

import (
	"encoding/binary"
	"hash/crc32"
)

// ext4 stores CRC-32C sums of its metadata, without the final inversion the
// hash/crc32 package applies.

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func crc32c(crc uint32, data []byte) uint32 {
	return ^crc32.Update(^crc, castagnoli, data)
}

func crc32cUint32(crc, v uint32) uint32 {
	return crc32c(crc, binary.LittleEndian.AppendUint32(nil, v))
}

// crc16 is the sum the uninit_bg feature uses for group descriptors.
func crc16(crc uint16, data []byte) uint16 {
	for _, b := range data {
		crc ^= uint16(b)
		for range 8 {
			if crc&1 != 0 {
				crc = crc>>1 ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// hasChecksums reports whether the volume's metadata carries CRC-32C sums.
func (sb *Superblock) hasChecksums() bool {
	return sb.FeatureROCompat&FeatureROCompatMetadataChecksum != 0
}

// descriptorOK checks a group descriptor against its own sum. It reports true
// when the volume records none.
func (sb *Superblock) descriptorOK(group int, raw []byte) bool {
	const sumOffset = 30
	if len(raw) < groupDescriptorSize {
		return false
	}
	stored := binary.LittleEndian.Uint16(raw[sumOffset:])
	num := binary.LittleEndian.AppendUint32(nil, uint32(group)) //nolint:gosec // a group number fits in 32 bits on disk
	switch {
	case sb.hasChecksums():
		sum := crc32c(crc32c(sb.checksumSeed, num), raw[:sumOffset])
		sum = crc32c(crc32c(sum, []byte{0, 0}), raw[sumOffset+2:])
		return uint16(sum) == stored //nolint:gosec // the low half is what is stored
	case sb.FeatureROCompat&FeatureROCompatGDTChecksum != 0:
		sum := crc16(crc16(crc16(0xFFFF, sb.UUID[:]), num), raw[:sumOffset])
		return crc16(sum, raw[sumOffset+2:]) == stored
	}
	return true
}

// inodeSeed starts the sum of everything that belongs to one inode.
func (sb *Superblock) inodeSeed(num, generation uint32) uint32 {
	return crc32cUint32(crc32cUint32(sb.checksumSeed, num), generation)
}

// inodeOK checks an inode against its own sum. An inode that was never written
// is all zeros and has none.
func (sb *Superblock) inodeOK(num uint32, raw []byte) bool {
	const lo, hi = 0x7C, 0x82
	if !sb.hasChecksums() || allZero(raw) {
		return true
	}
	seed := sb.inodeSeed(num, binary.LittleEndian.Uint32(raw[100:]))
	zero := []byte{0, 0}
	sum := crc32c(crc32c(seed, raw[:lo]), zero)
	stored := uint32(binary.LittleEndian.Uint16(raw[lo:]))
	if extraSize(raw) < hi+2-inodeRawMinSize {
		sum = crc32c(sum, raw[lo+2:])
		return sum&0xFFFF == stored
	}
	sum = crc32c(crc32c(crc32c(sum, raw[lo+2:hi]), zero), raw[hi+2:])
	return sum == stored|uint32(binary.LittleEndian.Uint16(raw[hi:]))<<16
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
