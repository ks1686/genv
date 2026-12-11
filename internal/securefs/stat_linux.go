//go:build linux

package securefs

import "golang.org/x/sys/unix"

func devOf(st *unix.Stat_t) uint64  { return st.Dev }
func modeOf(st *unix.Stat_t) uint32 { return st.Mode }
