//go:build windows

package main

import (
	"strings"
	"testing"
)

func TestHelperUnsupportedOnWindows(t *testing.T) {
	cases := [][]string{
		{"helper", "status"},
		{"helper", "install", "--policy", "x"},
		{"helper", "uninstall"},
		{"helper", "policy", "check", "x"},
	}
	for _, args := range cases {
		err := captureStderr(t, func() {
			if code := updatesCmd(args); code != exitLogic {
				t.Fatalf("%v = %d", args, code)
			}
		})
		if !strings.Contains(err, "not supported on this platform") {
			t.Fatalf("%v stderr %q", args, err)
		}
	}
}
