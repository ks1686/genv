package adapter

import (
	"context"
	"errors"
	"maps"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Pacman is the adapter for pacman, the Arch Linux official-repository package
// manager. It supports only packages from Arch official repositories; AUR
// packages are handled by the Paru and Yay adapters.
//
// Unlike paru/yay (which self-elevate), pacman has no built-in privilege
// escalation, so mutating commands are prefixed with sudo — the same
// approach used by Snap.
type Pacman struct{}

func (Pacman) Name() string { return "pacman" }

func (Pacman) Available() bool {
	_, err := lookPath("pacman")
	return err == nil
}

func (Pacman) NormalizeID(id string, managers map[string]string) (string, bool) {
	return normalizeID("pacman", id, managers)
}

func (Pacman) PlanInstall(pkgName string) []string {
	return []string{"sudo", "pacman", "-S", "--needed", "--noconfirm", pkgName}
}

func (Pacman) PlanUninstall(pkgName string) []string {
	return []string{"sudo", "pacman", "-Rs", "--noconfirm", pkgName}
}

// PlanUpgrade is a full system upgrade that also names the tracked package.
func (p Pacman) PlanUpgrade(pkgName string) []string {
	return p.PlanUpgradeBatch([]string{pkgName})
}

// PlanUpgradeBatch upgrades the system in one transaction. A plain -S after -Sy
// would be a partial upgrade, which Arch does not support.
func (Pacman) PlanUpgradeBatch(pkgNames []string) []string {
	args := []string{"sudo", "pacman", "-Syu", "--needed", "--noconfirm"}
	return append(args, pkgNames...)
}

// PlanFullSync is nil: PlanUpgrade is the full upgrade. pacman has no
// PlanRefresh, because -Sy alone sets up a partial upgrade.
func (Pacman) PlanFullSync() []string { return nil }

func (Pacman) PlanClean() [][]string {
	return [][]string{{"sudo", "pacman", "-Sc", "--noconfirm"}}
}

func (Pacman) Query(pkgName string) (bool, error) { return runQuery("pacman", "-Qi", pkgName) }

// Search returns package names from official pacman repos whose name contains query.
func (Pacman) Search(query string) ([]string, error) {
	return Pacman{}.SearchContext(context.Background(), query)
}

func (Pacman) SearchContext(ctx context.Context, query string) ([]string, error) {
	lines, err := runListOutputContext(ctx, "pacman", "-Ss", query)
	if err != nil || len(lines) == 0 {
		return lines, err
	}
	return parsePacmanSearch(lines, query), nil
}

// ListNames returns all installable packages from official pacman repos.
func (Pacman) ListNames() ([]string, error) {
	return Pacman{}.ListNamesContext(context.Background())
}

func (Pacman) ListNamesContext(ctx context.Context) ([]string, error) {
	return runListOutputContext(ctx, "pacman", "-Slq")
}

func (Pacman) ListInstalled() ([]string, error) {
	return runListOutput("pacman", "-Qq")
}

// ListForScan returns only explicitly installed packages, so `genv scan`
// proposes what the user chose rather than the whole dependency tree. On the
// reporter's host the full inventory produced 767 of 771 proposals, mostly
// libraries like glibc and glib2. --all/--deps keeps ListInstalled's full set,
// the same split brew leaves provides (#214).
//
// paru and yay already list -Qqe directly, since they manage the same database.
func (Pacman) ListForScan() ([]string, error) {
	return runListOutput("pacman", "-Qqe")
}

// ListInstalledVersions returns the installed version of every package in the
// pacman database. This satisfies the optional VersionLister interface so the
// resolver can refresh lock versions with one command after a batch upgrade.
func (Pacman) ListInstalledVersions() (map[string]string, error) {
	lines, err := runListOutput("pacman", "-Q")
	if err != nil {
		return nil, err
	}
	versions := make(map[string]string, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			versions[fields[0]] = fields[1]
		}
	}
	return versions, nil
}

func (Pacman) QueryVersion(pkgName string) (string, error) {
	out, err := runVersionOutput("pacman", "-Q", pkgName)
	if err != nil || out == "" {
		return out, err
	}
	return parseMgrQueryVersion(out), nil
}

// ListOutdated reports installed pacman packages with a newer version in the
// repos, keyed by package name -> target version, intersected with pkgNames.
func (Pacman) ListOutdated(pkgNames []string) (map[string]string, error) {
	out, err := listRepoOutdated("pacman")
	if err != nil {
		return nil, err
	}
	return intersectNameMap(out, pkgNames), nil
}

// SystemBehindDatabase reports whether the pacman database already lists newer
// versions than the installed ones, for example after a failed full upgrade.
// Installing a package then is a partial upgrade.
func SystemBehindDatabase() (bool, error) {
	out, err := runProbe("pacman", "-Qu")
	if err != nil {
		// Exit code 1 means "nothing", but also "the database cannot be read".
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || len(out) > 0 || len(exitErr.Stderr) > 0 {
			return false, err
		}
	}
	for _, line := range trimmedNonEmptyLines(string(out)) {
		if !strings.HasSuffix(line, "[ignored]") {
			return true, nil
		}
	}
	return false, nil
}

// HasCheckupdates reports whether pacman-contrib's checkupdates is installed.
func HasCheckupdates() bool {
	_, err := lookPath("checkupdates")
	return err == nil
}

// listRepoOutdated asks checkupdates, which looks at current repositories in its
// own copy of the database and leaves the system's alone. Without it, only what
// was known at the last full upgrade can be reported.
func listRepoOutdated(cmd string) (map[string]string, error) {
	if !HasCheckupdates() {
		lines, err := runPacmanQuOutput(cmd, "-Qu")
		return parsePacmanQuLines(lines), err
	}
	return Checkupdates(context.Background())
}

var checkupdatesCache struct {
	sync.Mutex
	path string
	at   time.Time
	out  map[string]string
	err  error
}

// Checkupdates lists newer repository versions by package name. The answer is
// kept for a minute, because one run asks for pacman, paru, yay and the helper.
func Checkupdates(ctx context.Context) (map[string]string, error) {
	path, err := lookPath("checkupdates")
	if err != nil {
		return nil, err
	}
	c := &checkupdatesCache
	c.Lock()
	defer c.Unlock()
	if c.path == path && time.Since(c.at) < time.Minute {
		return maps.Clone(c.out), c.err
	}
	out, err := runProbeContext(ctx, "checkupdates")
	var exitErr *exec.ExitError
	if err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() != 2) { // 2: nothing to update
		// Kept too: asking a slow mirror again could use up the timer's time.
		c.path, c.at, c.out, c.err = path, time.Now(), nil, err
		return nil, err
	}
	c.path, c.at, c.err = path, time.Now(), nil
	c.out = parsePacmanQuLines(trimmedNonEmptyLines(string(out)))
	return maps.Clone(c.out), nil
}

// listAUROutdated adds what the AUR helper cmd knows to the repository updates.
func listAUROutdated(cmd string, pkgNames []string) (map[string]string, error) {
	out, err := listRepoOutdated(cmd)
	if err != nil {
		return nil, err
	}
	if HasCheckupdates() {
		lines, err := runPacmanQuOutput(cmd, "-Qua")
		if err != nil {
			return nil, err
		}
		for name, v := range parsePacmanQuLines(lines) {
			out[name] = v
		}
	}
	return intersectNameMap(out, pkgNames), nil
}

// parsePacmanQuLines parses `pacman -Qu` / `paru -Qu` / `yay -Qu` lines such as
// "git 2.47.0 -> 2.48.0" or "somepkg 1.2.3".
func parsePacmanQuLines(lines []string) map[string]string {
	out := map[string]string{}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		latest := "outdated"
		if len(fields) >= 2 {
			latest = fields[len(fields)-1]
		}
		out[name] = latest
	}
	return out
}

// runPacmanQuOutput runs cmd with a -Qu query. Exit code 1 means the system is up to date.
func runPacmanQuOutput(cmd, query string) ([]string, error) {
	out, err := runProbe(cmd, query)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, err
	}
	return trimmedNonEmptyLines(string(out)), nil
}
