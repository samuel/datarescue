// Package wii recognizes a Nintendo Wii disc image from the header at the
// start of the file, so a tool handed one can say what it is instead of
// reporting that it found nothing it knows.
//
// It does not read the disc. Wii partitions are AES-encrypted and carry
// Nintendo's own FST filesystem rather than one of the formats this toolkit
// reads, so recognition is where support ends.
package wii

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"unicode"
)

const (
	// HeaderSize is how many leading bytes Identify reads: the game ID, the
	// magic word and the title.
	HeaderSize = 0x60

	gameIDOffset = 0x00
	gameIDLength = 6
	titleOffset  = 0x20
	titleLength  = 0x40
	magicOffset  = 0x18

	magic = 0x5D1C9EA3
)

// Header is the part of a Wii disc header this package reads.
type Header struct {
	// GameID is the six-character disc ID, such as "R1ME01".
	GameID string
	// Title is the disc title.
	Title string
}

// Describe names the disc for a message, or returns "" when the header carries
// neither an ID nor a title.
func (h Header) Describe() string {
	switch {
	case h.Title != "" && h.GameID != "":
		return fmt.Sprintf("%q (%s)", h.Title, h.GameID)
	case h.Title != "":
		return fmt.Sprintf("%q", h.Title)
	case h.GameID != "":
		return h.GameID
	}
	return ""
}

// Identify reads a Wii disc header from the start of b. ok is false when b is
// too short to hold one or does not carry the Wii magic word.
func Identify(b []byte) (h Header, ok bool) {
	if len(b) < HeaderSize {
		return Header{}, false
	}
	if binary.BigEndian.Uint32(b[magicOffset:]) != magic {
		return Header{}, false
	}
	return Header{
		GameID: field(b[gameIDOffset : gameIDOffset+gameIDLength]),
		Title:  field(b[titleOffset : titleOffset+titleLength]),
	}, true
}

// field trims a fixed-width, NUL-padded header field and drops the control
// characters a corrupt header could otherwise send to the terminal.
func field(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, string(b)))
}
