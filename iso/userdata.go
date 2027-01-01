package iso

import (
	"fmt"
	"io"
)

// UserData is an io.ReaderAt over the user data of an image's sectors, end to
// end, for a parser that reads by byte offset.
type UserData struct {
	Image    io.ReaderAt
	Geometry Geometry
}

// Offset is where the image has the byte at off.
func (u UserData) Offset(off int64) int64 {
	return off/UserDataSize*int64(u.Geometry.SectorSize) + int64(u.Geometry.DataOffset) + off%UserDataSize
}

// Size is how much user data the whole sectors of an image of imageSize bytes
// hold.
func (u UserData) Size(imageSize int64) int64 {
	return imageSize / int64(u.Geometry.SectorSize) * UserDataSize
}

// ReadAt fails with ErrSectorForm at a Form 2 sector, which holds more than
// UserDataSize bytes. A subheader that will not read says nothing about the
// data after it.
func (u UserData) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("iso: negative offset %d", off)
	}
	var total int
	for total < len(p) {
		in := off % UserDataSize
		n := min(len(p)-total, int(UserDataSize-in))
		at := u.Offset(off)
		if u.Geometry.XA {
			var sub [subheaderSize]byte
			if got, _ := u.Image.ReadAt(sub[:], at-in-subheaderSize); got == len(sub) {
				if err := checkForm(sub[:], false); err != nil {
					return total, err
				}
			}
		}
		got, err := u.Image.ReadAt(p[total:total+n], at)
		total += got
		if got < n {
			return total, err
		}
		off += int64(n)
	}
	return total, nil
}
