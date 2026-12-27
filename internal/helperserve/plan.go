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
		// Arch does not support partial upgrades: a refreshed database plus an
		// upgrade of a few packages can leave the rest linked against missing
		// libraries. applyTracked requires system.enabled for this plan.
		return [][]string{{"pacman", "-Syu", "--noconfirm"}}, nil
	case "apt":
		install := append([]string{"apt-get", "install", "--only-upgrade", "-y"}, append(keepConfig(), packages...)...)
		return [][]string{
			{"apt-get", "update"},
			install,
		}, nil
	case "dnf":
		args := []string{"dnf", "upgrade", "--refresh", "-y"}
		return [][]string{append(args, packages...)}, nil
	default:
		return nil, fmt.Errorf("manager %q is not privileged", manager)
	}
}

// keepConfig makes dpkg keep a changed configuration file. Its question cannot be
// answered, and would leave the package half installed.
func keepConfig() []string {
	return []string{"-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}
}

// planRefresh returns the index refresh argv for one manager.
func planRefresh(manager string) ([]string, error) {
	switch manager {
	case "apt":
		return []string{"apt-get", "update"}, nil
	default:
		// pacman: a refresh without a full upgrade sets up a partial upgrade.
		// dnf: the caller reads its own cache and can refresh it without root.
		return nil, fmt.Errorf("manager %q has no root index refresh", manager)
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
		// Prefer the native manager. A host that merely has pacman on PATH
		// (e.g. Debian with pacman installed) must not run pacman -Syu.
		if _, err := lookPath("apt-get"); err == nil {
			return [][]string{
				{"apt-get", "update"},
				append([]string{"apt-get", "upgrade", "-y"}, keepConfig()...),
			}, nil
		}
		if _, err := lookPath("dnf"); err == nil {
			return [][]string{{"dnf", "upgrade", "--refresh", "-y"}}, nil
		}
		if _, err := lookPath("pacman"); err == nil {
			return [][]string{{"pacman", "-Syu", "--noconfirm"}}, nil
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
	// Backslash is allowed: helperpolicy permits systemd-escaped unit names
	// such as worker@foo\x2dbar.service. Slash and shell metacharacters are not.
	if strings.ContainsAny(name, " \t\n\r\"'`$;&|<>(){}[]/") || strings.Contains(name, "..") {
		return fmt.Errorf("invalid service name")
	}
	return nil
}
