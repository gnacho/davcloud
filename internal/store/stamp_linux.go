package store

import (
	"os"
	"syscall"
)

// fileStamp returns the stamp of a file, or false if it cannot be told.
func fileStamp(fi os.FileInfo) (stamp, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return stamp{}, false
	}
	return stamp{
		ino:   st.Ino,
		dev:   uint64(st.Dev), //nolint:unconvert // not uint64 on every architecture
		size:  fi.Size(),
		mtime: fi.ModTime().UnixNano(),
		ctime: st.Ctim.Nano(),
	}, true
}
