package adapter

import (
	"context"
	"strings"
)

// Yay is the adapter for yay (Yet Another Yogurt), an AUR helper for Arch Linux.
// yay wraps pacman and handles AUR packages; it manages privilege escalation
// internally so no sudo prefix is needed.
type Yay struct{}

func (Yay) Name() string { return "yay" }

func (Yay) Available() bool {
	_, err := lookPath("yay")
	return err == nil
}

func (Yay) NormalizeID(id string, managers map[string]string) (string, bool) {
	return normalizeID("yay", id, managers)
}

func (Yay) PlanInstall(pkgName string) []string {
	return []string{"yay", "-S", "--noconfirm", pkgName}
}

func (Yay) PlanUninstall(pkgName string) []string {
	return []string{"yay", "-Rns", "--noconfirm", pkgName}
}

// PlanUpgrade upgrades one package. It runs after PlanFullSync.
func (p Yay) PlanUpgrade(pkgName string) []string {
	return p.PlanUpgradeBatch([]string{pkgName})
}

// PlanUpgradeBatch upgrades multiple packages in one yay invocation.
func (Yay) PlanUpgradeBatch(pkgNames []string) []string {
	args := []string{"yay", "-S", "--needed", "--noconfirm"}
	return append(args, pkgNames...)
}

// PlanFullSync upgrades the system first, without the untracked AUR packages
// that yay -Syu would rebuild. There is no PlanRefresh: -Sy alone sets up a
// partial upgrade.
func (Yay) PlanFullSync() []string {
	return []string{"sudo", "pacman", "-Syu", "--noconfirm"}
}

func (Yay) PlanClean() [][]string {
	return [][]string{{"yay", "-Sc", "--noconfirm"}}
}

func (Yay) Query(pkgName string) (bool, error) { return runQuery("yay", "-Qi", pkgName) }

// Search returns package names from pacman/AUR repos whose name contains query.
func (Yay) Search(query string) ([]string, error) {
	return Yay{}.SearchContext(context.Background(), query)
}

func (Yay) SearchContext(ctx context.Context, query string) ([]string, error) {
	lines, err := runListOutputContext(ctx, "yay", "-Ss", query)
	if err != nil || len(lines) == 0 {
		return lines, err
	}
	return parsePacmanSearch(lines, query), nil
}

// ListNames returns all installable packages from pacman and AUR repos.
func (Yay) ListNames() ([]string, error) {
	return Yay{}.ListNamesContext(context.Background())
}

func (Yay) ListNamesContext(ctx context.Context) ([]string, error) {
	return runListOutputContext(ctx, "yay", "-Slq")
}

// ListInstalled delegates to pacman since yay manages the same pacman DB.
func (Yay) ListInstalled() ([]string, error) {
	return runListOutput("pacman", "-Qqe")
}

// ListInstalledVersions returns installed versions from the pacman database,
// which paru/yay share. This satisfies VersionLister for batch upgrade version
// refresh.
func (Yay) ListInstalledVersions() (map[string]string, error) {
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

func (Yay) QueryVersion(pkgName string) (string, error) {
	out, err := runVersionOutput("yay", "-Q", pkgName)
	if err != nil || out == "" {
		return out, err
	}
	return parseMgrQueryVersion(out), nil
}

// ListOutdated reports installed packages with a newer version available via
// yay, keyed by package name -> target version, intersected with pkgNames.
func (Yay) ListOutdated(pkgNames []string) (map[string]string, error) {
	return listAUROutdated("yay", pkgNames)
}
