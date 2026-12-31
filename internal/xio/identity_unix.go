//go:build unix

package xio

import (
	"os"
	"syscall"
)

// identity is a file's device and inode, which is the same whatever spelling
// of the name reached it.
func identity(_ string, info os.FileInfo) any {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return [2]uint64{uint64(st.Dev), st.Ino} //nolint:gosec,unconvert,nolintlint // Dev's type differs by platform; only equality matters
}
