package xio

import "os"

// Claims is the set of files one run has written, so a second output that
// reaches the same file is caught. Two names can be one file on a filesystem
// that ignores case or normalizes Unicode.
type Claims struct{ files map[any]struct{} }

// Has reports whether path is a file already claimed.
func (c *Claims) Has(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	_, ok := c.files[identity(path, info)]
	return ok
}

// Add claims the existing file at path.
func (c *Claims) Add(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if c.files == nil {
		c.files = make(map[any]struct{})
	}
	c.files[identity(path, info)] = struct{}{}
	return nil
}

// Remove drops the claim on path. It must be called before the file is
// deleted, since its identity can then be given to another file.
func (c *Claims) Remove(path string) {
	if info, err := os.Stat(path); err == nil {
		delete(c.files, identity(path, info))
	}
}
