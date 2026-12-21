//go:build linux || darwin

package daemon

import (
	"io/fs"
	"syscall"
)

// WalkDir's metadata already identifies an inode and its filesystem.
func linkedFileID(_ string, info fs.FileInfo) ([2]uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink < 2 || st.Ino == 0 {
		return [2]uint64{}, false
	}
	return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, true
}
