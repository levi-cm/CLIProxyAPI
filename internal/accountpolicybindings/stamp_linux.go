package accountpolicybindings

import (
	"os"
	"syscall"
)

// fileStamp identifies one unchanged version of the state file.
type fileStamp struct {
	dev, ino     uint64
	size         int64
	mtime, ctime syscall.Timespec
}

func stampOf(info os.FileInfo) (fileStamp, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStamp{}, false
	}
	return fileStamp{dev: uint64(st.Dev), ino: st.Ino, size: st.Size, mtime: st.Mtim, ctime: st.Ctim}, true
}

// renamedFrom allows for the new ctime that a rename gives the file.
func (s fileStamp) renamedFrom(before fileStamp) bool {
	before.ctime = s.ctime
	return s == before
}
