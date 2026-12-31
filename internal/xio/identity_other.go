//go:build !unix

package xio

import (
	"os"
	"path/filepath"
	"strings"
)

// identity is the case-folded path, since the filesystems of the remaining
// platforms ignore case.
func identity(path string, _ os.FileInfo) any {
	return strings.ToLower(filepath.Clean(path))
}
