//go:build unix

package helperserve

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// planTracked returns root argv templates for allowlisted managers.
// Package names must already be policy-intersected; they are still checked
// for shell metacharacters.
func planTracked(manager string, packages []string) ([][]string, error) {
	if len(packages) == 0 {
		return nil, fmt.Errorf("packages required")
	}
	for _, p := range packages {
		if err := safePkg(p); err != nil {
			return nil, err
		}
	}
	switch manager {
	case "pacman":
		args := []string{"pacman", "-S", "--needed", "--noconfirm"}
		return [][]string{append(args, packages...)}, nil
	case "apt":
		args := []string{"apt-get", "install", "--only-upgrade", "-y"}
		return [][]string{append(args, packages...)}, nil
	case "dnf":
		args := []string{"dnf", "upgrade", "-y"}
		return [][]string{append(args, packages...)}, nil
	default:
		return nil, fmt.Errorf("manager %q is not privileged", manager)
	}
}

// planSystem picks the OS vendor upgrade argv. The policy never names a command.
func planSystem(goos string, lookPath func(string) (string, error)) ([][]string, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	switch goos {
	case "darwin":
		if _, err := lookPath("softwareupdate"); err != nil {
			return nil, fmt.Errorf("softwareupdate not found")
		}
		return [][]string{{"softwareupdate", "-i", "-a"}}, nil
	case "linux":
		if _, err := lookPath("pacman"); err == nil {
			return [][]string{{"pacman", "-Syu", "--noconfirm"}}, nil
		}
		if _, err := lookPath("apt-get"); err == nil {
			return [][]string{
				{"apt-get", "update"},
				{"apt-get", "upgrade", "-y"},
			}, nil
		}
		if _, err := lookPath("dnf"); err == nil {
			return [][]string{{"dnf", "upgrade", "-y"}}, nil
		}
		return nil, fmt.Errorf("no supported system package manager found")
	default:
		return nil, fmt.Errorf("system updates are not supported on %s", goos)
	}
}

func safePkg(name string) error {
	if name == "" || len(name) > 256 {
		return fmt.Errorf("invalid package name")
	}
	if strings.ContainsAny(name, " \t\n\r\"'`$;&|<>(){}[]\\") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid package name")
	}
	if filepath.IsAbs(name) || strings.Contains(name, "/") {
		return fmt.Errorf("invalid package name")
	}
	return nil
}

func safeService(name string) error {
	if name == "" || len(name) > 256 {
		return fmt.Errorf("invalid service name")
	}
	if strings.ContainsAny(name, " \t\n\r\"'`$;&|<>(){}[]\\/") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid service name")
	}
	return nil
}
