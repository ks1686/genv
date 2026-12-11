//go:build darwin

package securefs

import "golang.org/x/sys/unix"

func devOf(st *unix.Stat_t) uint64  { return uint64(st.Dev) }
func modeOf(st *unix.Stat_t) uint32 { return uint32(st.Mode) }
