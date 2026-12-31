package xio

import (
	"fmt"
	"os"

	"samuelks.com/datarescue/ddrescue"
)

// MapSuffix is appended to a file's name to form the name of its rescue map.
const MapSuffix = ".map"

// CreateWithMap is Create for an output that a rescue map may sit beside.
//
// Every tool here applies a sidecar map it finds beside a file, so one left
// from an earlier run would mark good bytes of the new file as lost. Without
// force an existing sidecar is refused like an existing output. With force, one
// this toolkit wrote is removed once the output has been created. A map from
// ddrescue itself is never removed, so it is refused.
func CreateWithMap(path string, force bool, inputs ...string) (*os.File, error) {
	if err := CheckInputs(path, inputs); err != nil {
		return nil, err
	}
	sidecar := path + MapSuffix
	var stale bool
	if _, err := os.Lstat(sidecar); err == nil {
		if err := CheckInputs(sidecar, inputs); err != nil {
			return nil, err
		}
		if !force {
			return nil, fmt.Errorf("%s: %w (use -f to overwrite)", sidecar, ErrExists)
		}
		stale = ddrescue.IsOwnMap(sidecar)
		if !stale {
			if blocks, err := ddrescue.ParseMap(sidecar); err == nil && len(blocks) > 0 {
				return nil, fmt.Errorf("%s is a ddrescue map and would be applied to the new %s; move it first", sidecar, path)
			}
		}
	}
	f, err := Create(path, force)
	if err != nil {
		return nil, err
	}
	if stale {
		if err := os.Remove(sidecar); err != nil {
			_ = f.Close() // the stale map is the error worth reporting
			return nil, fmt.Errorf("removing the stale map: %w", err)
		}
	}
	return f, nil
}
