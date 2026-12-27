package resolver

import (
	"slices"
	"strings"

	"github.com/ks1686/genv/internal/genvfile"
)

// UnattendedElevationReason is the skip text the scheduler logs when a
// command needs privileges and this process cannot provide them without a
// prompt. Preflight reuses it so the two reports stay identical.
const UnattendedElevationReason = "requires elevation (unattended)"

// canElevateWithoutPrompt reports whether this process can already perform
// privileged package actions without a GUI/UAC/sudo password prompt.
// It is the only function that runs `sudo -n true`. Tests replace it.
var canElevateWithoutPrompt = defaultCanElevateWithoutPrompt

// ProcessElevated reports whether this process already holds the privileges
// unattended package actions need: euid 0 on Unix, an elevated token on Windows.
func ProcessElevated() bool {
	return processElevated()
}

const fullSystemReason = " (Arch needs a full system upgrade; run genv upgrade)"

// FullSystemUpgrade reports whether argv upgrades all of Arch. An unattended run
// is for tracked packages only, so it leaves that to the opt-in helper.
func FullSystemUpgrade(argv []string) bool {
	return slices.Contains(argv, "pacman") && slices.Contains(argv, "-Syu")
}

// PrivilegeProbe is the scheduler's non-interactive elevation check.
// The default calls canElevateWithoutPrompt. Tests replace this function.
// Callers that must not run sudo leave it untouched.
var PrivilegeProbe = func() bool { return canElevateWithoutPrompt() }

// RequiresElevationUnattended reports whether an unattended run would need
// privileges for argv. It rewrites a leading sudo to `sudo -n` and uses the
// same command switch as the scheduler. It does not probe and does not run sudo.
func RequiresElevationUnattended(argv []string) bool {
	return commandNeedsElevation(withNoninteractiveSudo(argv))
}

func defaultCanElevateWithoutPrompt() bool {
	if processElevated() {
		return true
	}
	return sudoNoninteractiveOK()
}

// withNoninteractiveSudo inserts `sudo -n` so a scheduled run cannot wait on a password.
func withNoninteractiveSudo(argv []string) []string {
	if len(argv) == 0 || argv[0] != "sudo" {
		return argv
	}
	for _, arg := range argv[1:] {
		if arg == "-n" || arg == "--non-interactive" {
			return argv
		}
		if arg == "--" {
			break
		}
	}
	out := make([]string, 0, len(argv)+1)
	out = append(out, "sudo", "-n")
	out = append(out, argv[1:]...)
	return out
}

func commandNeedsElevation(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	switch argv[0] {
	case "sudo":
		return true
	case "choco":
		return chocoMutating(argv)
	case "winget":
		return wingetMutating(argv)
	case "paru", "yay":
		return true
	default:
		return false
	}
}

func wingetMutating(argv []string) bool {
	for _, arg := range argv[1:] {
		switch arg {
		case "upgrade", "install", "uninstall":
			return true
		case "source", "list", "search", "show", "export":
			return false
		}
	}
	return false
}

func chocoMutating(argv []string) bool {
	for _, arg := range argv[1:] {
		switch arg {
		case "upgrade", "install", "uninstall", "update":
			return true
		}
	}
	return false
}

func skipUnattendedElevation(unattended bool, argv []string) bool {
	if !unattended {
		return false
	}
	argv = withNoninteractiveSudo(argv)
	return commandNeedsElevation(argv) && !canElevateWithoutPrompt()
}

func skippedElevation(lps []genvfile.LockedPackage, argv []string) []SkippedPackage {
	reason := UnattendedElevationReason
	if len(argv) > 0 {
		reason = UnattendedElevationReason + ": " + argv[0]
	}
	out := make([]SkippedPackage, 0, len(lps))
	for _, lp := range lps {
		manager := lp.Manager
		if manager == "" && len(argv) > 0 {
			manager = argv[0]
		}
		out = append(out, SkippedPackage{ID: lp.ID, Manager: manager, Reason: reason})
	}
	if len(out) == 0 && len(argv) > 0 {
		out = append(out, SkippedPackage{Manager: argv[0], Reason: reason})
	}
	return out
}

func refreshSkipWarning(managers []string) string {
	return "skipping refresh for " + strings.Join(managers, ",") + ": " + UnattendedElevationReason
}
