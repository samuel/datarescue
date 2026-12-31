package fstool

import (
	"fmt"
	"io"

	"samuelks.com/datarescue/diskimage"
)

// printOthers lists the filesystems in the image other than the one that is
// open, with the flags that open each. A hybrid disc has several, and reading
// one says nothing about the rest.
func printOthers(w io.Writer, c *Context) error {
	if c.common == nil || c.Image.Offset != 0 && c.Image.Partition == 0 {
		return nil // the operator said where to look
	}
	type place struct {
		driver string
		offset int64
	}
	seen := map[place]bool{{c.Driver.Name(), c.Image.Offset}: true}
	// The format alone finds the first volume of that format.
	first := map[string]bool{c.Driver.Name(): true}
	return diskimage.Survey(c.Path, c.common.options(), func(im *diskimage.Image) {
		for _, d := range c.drivers {
			at := place{d.Name(), im.Offset}
			if seen[at] {
				continue
			}
			if v := d.Probe(im.Reader, im.Offset, im.Size-im.Offset); v.Kind != Yes && v.Kind != Spare {
				continue
			}
			seen[at] = true
			flags := "-fs " + d.Name()
			if first[d.Name()] {
				if im.Partition > 0 {
					flags += fmt.Sprintf(" -partition %d", im.Partition)
				} else {
					flags += fmt.Sprintf(" -offset %d", im.Offset)
				}
			}
			first[d.Name()] = true
			fmt.Fprintf(w, "Also holds:  %s at %s; use %s\n", d.Summary(), im.Source, flags) //nolint:errcheck // report output
		}
	})
}
