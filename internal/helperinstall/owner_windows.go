//go:build windows

package helperinstall

import "os"

func ownerUID(os.FileInfo) uint32 { return 0 }
func ownerGID(os.FileInfo) uint32 { return 0 }
