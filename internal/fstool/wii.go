package fstool

import (
	"errors"
	"fmt"
	"io"
	"os"

	"samuelks.com/datarescue/diskimage"
	"samuelks.com/datarescue/internal/wii"
)

// wiiDiscError reports a recognized Wii disc as unsupported. Its partitions are
// AES-encrypted and hold Nintendo's FST filesystem, neither of which this tool
// reads, so the useful answer is what the image is rather than "no filesystem
// found" — which sends an operator looking for damage or a wrong flag.
//
// The cause is kept so a caller can still reach the diskimage.NotFoundError and
// report the rescue map, which is the case the map exists for.
type wiiDiscError struct {
	path   string
	header wii.Header
	cause  error
}

func (e *wiiDiscError) Error() string {
	name := "Nintendo Wii disc image"
	if d := e.header.Describe(); d != "" {
		name += " " + d
	}
	return fmt.Sprintf("%s: %s: not supported; Wii partitions are AES-encrypted and use Nintendo's FST filesystem, which this tool does not read",
		e.path, name)
}

func (e *wiiDiscError) Unwrap() error { return e.cause }

// sniffWii reports the Wii header at the start of the image, if it has one.
//
// Only the leading bytes are read, and only to name the format. Like
// compressedHint, this runs once detection has found nothing, and the error it
// leads to still carries the rescue map. The bytes are not decoded as
// structure, so a header read through a hole cannot become a volume the tool
// trusts.
//
// An 86F image is decoded track by track and cannot be a Wii disc.
func sniffWii(path string) (wii.Header, bool) {
	if Is86F(path) {
		return wii.Header{}, false
	}
	f, err := os.Open(path) //nolint:gosec // the image path is the tool's argument
	if err != nil {
		return wii.Header{}, false
	}
	defer f.Close() //nolint:errcheck // read-only

	b := make([]byte, wii.HeaderSize)
	n, _ := io.ReadFull(f, b)
	return wii.Identify(b[:n])
}

// unsupportedWii returns a wiiDiscError when cause is a failure to locate a
// volume and the image is a Wii disc, and nil otherwise. Only "found nothing"
// is overridden: an image that could not be read, or a map that could not be
// parsed, has its own answer and keeps it.
func unsupportedWii(path string, cause error) error {
	if !errors.Is(cause, diskimage.ErrNotFound) {
		return nil
	}
	h, ok := sniffWii(path)
	if !ok {
		return nil
	}
	return &wiiDiscError{path: path, header: h, cause: cause}
}
