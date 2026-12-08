//go:build unix

package helperinstall

import (
	"os"
	"syscall"
)

func ownerUID(fi os.FileInfo) uint32 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0
	}
	return st.Uid
}

func ownerGID(fi os.FileInfo) uint32 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0
	}
	return st.Gid
}
