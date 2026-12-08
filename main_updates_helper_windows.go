//go:build windows

package main

import "os"

func updatesHelperCmd(args []string) int {
	_ = args
	fprintf(os.Stderr, "genv updates helper: not supported on this platform\n")
	return exitLogic
}
