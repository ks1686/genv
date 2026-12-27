package helperinstall

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Layout is the on-disk shape of the privileged helper. Root is empty in
// production and a private directory in tests. Paths stay the production
// absolute paths; Path joins Root for real filesystem access.
type Layout struct {
	OS         string
	Root       string
	PolicyDir  string
	PolicyFile string
	BinaryDir  string
	BinaryFile string
	UnitDir    string
	UnitFile   string
	Label      string
	RuntimeDir string
	SocketName string
	LockFile   string
	// CreatedFile is the manifest of directories this install created.
	// Uninstall removes a directory only when it is listed there and empty.
	CreatedFile string
	AuditLog    string
	// StderrLog is where launchd writes the helper's stderr. Empty on linux,
	// where the journal has it.
	StderrLog string
}

// LayoutFor returns the production layout for linux or darwin.
func LayoutFor(goos string) (Layout, error) {
	switch goos {
	case "linux":
		return Layout{
			OS:          "linux",
			PolicyDir:   "/etc/genv",
			PolicyFile:  "updates-policy.json",
			BinaryDir:   "/usr/local/libexec",
			BinaryFile:  "genv-updates-helper",
			UnitDir:     "/etc/systemd/system",
			UnitFile:    "genv-updates-helper.service",
			Label:       "genv-updates-helper.service",
			RuntimeDir:  "/run/genv-updates-helper",
			SocketName:  "sock",
			LockFile:    "/run/genv-updates-helper.lock",
			CreatedFile: "created-dirs",
			AuditLog:    "/var/log/genv/updates-helper.jsonl",
		}, nil
	case "darwin":
		// The lock and the PR 2 socket directory live under the root-owned
		// genv directory. /private/var/run is group-writable on stock macOS,
		// so the helper does not use it.
		return Layout{
			OS:          "darwin",
			PolicyDir:   "/Library/Application Support/genv",
			PolicyFile:  "updates-policy.json",
			BinaryDir:   "/Library/PrivilegedHelperTools",
			BinaryFile:  "genv-updates-helper",
			UnitDir:     "/Library/LaunchDaemons",
			UnitFile:    "genv.updates-helper.plist",
			Label:       "genv.updates-helper",
			RuntimeDir:  "/Library/Application Support/genv/run",
			SocketName:  "sock",
			LockFile:    "/Library/Application Support/genv/updates-helper.lock",
			CreatedFile: "created-dirs",
			AuditLog:    "/var/log/genv/updates-helper.jsonl",
			StderrLog:   "/var/log/genv/updates-helper.stderr.log",
		}, nil
	default:
		return Layout{}, fmt.Errorf("helper install is not supported on %s", goos)
	}
}

// Path returns the filesystem path of dir joined with name, under Root in tests.
func (l Layout) Path(dir, name string) string {
	p := dir
	if name != "" {
		p = filepath.Join(dir, name)
	}
	return l.abs(p)
}

// FSRoot is the securefs root ("/" in production, a private tree in tests).
func (l Layout) FSRoot() string { return l.fsRoot() }

// Rel returns path relative to FSRoot for securefs walks.
func (l Layout) Rel(path string) string { return l.rel(path) }

// Abs returns the absolute filesystem path for a production-style absolute path.
func (l Layout) Abs(path string) string { return l.abs(path) }

func (l Layout) abs(p string) string {
	if l.Root == "" || l.Root == "/" {
		return p
	}
	return filepath.Join(l.Root, strings.TrimPrefix(filepath.ToSlash(p), "/"))
}

func (l Layout) rel(p string) string {
	p = filepath.ToSlash(p)
	if l.Root == "" || l.Root == "/" {
		return p
	}
	return strings.TrimPrefix(p, "/")
}

func (l Layout) fsRoot() string {
	if l.Root == "" || l.Root == "/" {
		return "/"
	}
	return l.Root
}
