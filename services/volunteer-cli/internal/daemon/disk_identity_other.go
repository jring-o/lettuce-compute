//go:build !linux && !darwin && !windows

package daemon

import "io/fs"

// On systems without a supported file identity, conservatively count each path.
func linkedFileID(_ string, _ fs.FileInfo) ([2]uint64, bool) {
	return [2]uint64{}, false
}
