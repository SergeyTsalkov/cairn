//go:build unix

package tail

import (
	"os"
	"syscall"
)

// idOf identifies a file by device and inode, which survive renames. (On
// Windows the equivalent is the volume serial number and file index.)
func idOf(fi os.FileInfo) fileID {
	st := fi.Sys().(*syscall.Stat_t)
	return fileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}
}
