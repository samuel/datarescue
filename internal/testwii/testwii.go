// Package testwii builds the leading bytes of a Nintendo Wii disc image for
// tests. The toolkit only recognizes the header, so writing the header and
// zeros after it is enough to exercise detection: nothing here tries to model
// an encrypted partition.
package testwii

import "encoding/binary"

const (
	// GameID is the disc ID a built image carries unless Options says
	// otherwise.
	GameID = "R1ME01"
	// Title is the disc title a built image carries unless Options says
	// otherwise.
	Title = "Super Cool Game"
	// Size is how long a built image is unless Options says otherwise. It is
	// large enough to hold the volume descriptors every filesystem probe reads,
	// so a test exercises "this is not a filesystem" rather than "the image is
	// too short".
	Size = 1 << 16
)

// Options describes the image to build.
type Options struct {
	// GameID is the six-character disc ID; empty uses GameID.
	GameID string
	// Title is the disc title; empty uses Title.
	Title string
	// Size is the image length; zero or too small uses Size.
	Size int
}

// Build returns an image carrying the Wii header and zeros elsewhere.
func Build(opts Options) []byte {
	if opts.GameID == "" {
		opts.GameID = GameID
	}
	if opts.Title == "" {
		opts.Title = Title
	}
	if opts.Size < 0x60 {
		opts.Size = Size
	}
	img := make([]byte, opts.Size)
	copy(img[0x00:0x06], opts.GameID)
	binary.BigEndian.PutUint32(img[0x18:], 0x5D1C9EA3)
	copy(img[0x20:0x60], opts.Title)
	return img
}
