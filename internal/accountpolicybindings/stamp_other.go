//go:build !linux

package accountpolicybindings

import "os"

type fileStamp struct{}

// stampOf disables the snapshot: every access reloads the file.
func stampOf(os.FileInfo) (fileStamp, bool) { return fileStamp{}, false }

func (fileStamp) renamedFrom(fileStamp) bool { return false }
