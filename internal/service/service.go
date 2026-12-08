package service

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/ks1686/genv/internal/genvfile"
	"github.com/ks1686/genv/internal/resolver"
	"github.com/ks1686/genv/internal/schema"
)

// systemdUnitName returns the systemd unit name for a genv-managed service.
func systemdUnitName(name string) string {
	return "genv-" + serviceUnitSlug(name) + ".service"
}

// launchdPlistName returns the launchd plist filename for a genv-managed service.
func launchdPlistName(name string) string {
	return "genv." + serviceUnitSlug(name) + ".plist"
}

// SystemdLogsHint returns the journalctl command users should run to view logs for name.
func SystemdLogsHint(name string) string {
	return "journalctl --user -u " + systemdUnitName(name)
}

// ServiceStatusKind classifies a service's state vs the lock.
type ServiceStatusKind string

const (
	// ServiceStatusOK means the service is in both spec and lock with the same config.
	ServiceStatusOK ServiceStatusKind = "ok"

	// ServiceStatusModified means the service is in both spec and lock but the config differs.
	ServiceStatusModified ServiceStatusKind = "modified"

	// ServiceStatusMissing means the service is in the spec but has no lock entry.
	ServiceStatusMissing ServiceStatusKind = "missing"

	// ServiceStatusExtra means the service is in the lock but not in the spec.
	ServiceStatusExtra ServiceStatusKind = "extra"
)

// ServiceStatusEntry is one row in the service status report.
type ServiceStatusEntry struct {
	Name    string
	Kind    ServiceStatusKind
	Running bool // true if the service's status command exits 0
}

// ServiceStatus computes the two-way diff between the spec services block and
// the lock services entries. When probe is true, each in-spec service is also
// checked for liveness (brew, launchd, systemd, or a custom status command).
// When probe is false, Running is always false and no subprocesses are spawned.
// sourceRoot resolves relative launchd/systemd template paths.
func ServiceStatus(specServices map[string]schema.Service, lockServices []genvfile.LockedService, probe bool, sourceRoot string) []ServiceStatusEntry {
	lockByName := make(map[string]genvfile.LockedService, len(lockServices))
	for _, ls := range lockServices {
		lockByName[ls.Name] = ls
	}

	// Collect all names and sort for deterministic output.
	nameSet := make(map[string]bool)
	for name := range specServices {
		nameSet[name] = true
	}
	for name := range lockByName {
		nameSet[name] = true
	}
	var names []string
	for name := range nameSet {
		names = append(names, name)
	}
	sort.Strings(names)

	var entries []ServiceStatusEntry
	for _, name := range names {
		svc, inSpec := specServices[name]
		ls, inLock := lockByName[name]

		var kind ServiceStatusKind
		switch {
		case inSpec && !inLock:
			kind = ServiceStatusMissing
		case !inSpec && inLock:
			kind = ServiceStatusExtra
		case inSpec && inLock && !compareServices(svc, ls):
			kind = ServiceStatusModified
		default:
			kind = ServiceStatusOK
		}

		running := false
		if probe && inSpec {
			if err := resolver.RunTimed(func() error {
				if ProbeRunning(context.Background(), name, svc, sourceRoot) {
					return nil
				}
				return fmt.Errorf("not running")
			}, resolver.DefaultLiveListTimeout); err == nil {
				running = true
			}
		}

		entries = append(entries, ServiceStatusEntry{
			Name:    name,
			Kind:    kind,
			Running: running,
		})
	}

	return entries
}

func compareServices(s schema.Service, l genvfile.LockedService) bool {
	launchdPlist, systemdUnit := "", ""
	if s.Launchd != nil {
		launchdPlist = s.Launchd.Plist
	}
	if s.Systemd != nil {
		systemdUnit = s.Systemd.Unit
	}
	return strings.Join(s.Start, " ") == strings.Join(l.Start, " ") &&
		strings.Join(s.Stop, " ") == strings.Join(l.Stop, " ") &&
		strings.Join(s.Restart, " ") == strings.Join(l.Restart, " ") &&
		strings.Join(s.Status, " ") == strings.Join(l.Status, " ") &&
		s.BrewFormula == l.BrewFormula &&
		launchdPlist == l.LaunchdPlist &&
		systemdUnit == l.SystemdUnit &&
		schema.ScheduledTaskFingerprint(s.ScheduledTask) == l.ScheduledTaskFingerprint
}

// ApplyServices reconciles the system state with the desired services.
// It starts missing/modified services, re-renders supervisor templates, and
// stops extra services. sourceRoot resolves relative template paths.
func ApplyServices(ctx context.Context, specServices map[string]schema.Service, lockServices []genvfile.LockedService, verbose bool, sourceRoot string) (applied, removed []string, errs []error) {
	statusEntries := ServiceStatus(specServices, lockServices, true, sourceRoot)

	for _, e := range statusEntries {
		switch e.Kind {
		case ServiceStatusMissing, ServiceStatusModified, ServiceStatusOK:
			svc, inSpec := specServices[e.Name]
			if !inSpec {
				continue
			}
			if e.Kind == ServiceStatusOK && !svc.DeclaresLaunchd() && !svc.DeclaresSystemd() && !svc.DeclaresScheduledTask() {
				continue
			}
			changed, err := applyDeclared(ctx, e.Name, svc, sourceRoot, verbose)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if changed {
				applied = append(applied, e.Name)
			}
		case ServiceStatusExtra:
			var ls genvfile.LockedService
			for _, l := range lockServices {
				if l.Name == e.Name {
					ls = l
					break
				}
			}
			if err := removeLocked(ctx, e.Name, ls, verbose); err != nil {
				errs = append(errs, err)
			} else {
				removed = append(removed, e.Name)
			}
		}
	}
	return applied, removed, errs
}

// SpecToLock converts spec services map to a slice of locked services.
// sourceRoot is used to resolve and parse supervisor templates when present.
func SpecToLock(spec map[string]schema.Service, sourceRoot string) []genvfile.LockedService {
	if len(spec) == 0 {
		return nil
	}
	var lock []genvfile.LockedService
	for name, svc := range spec {
		ls := genvfile.LockedService{
			Name:        name,
			Start:       svc.Start,
			Stop:        svc.Stop,
			BrewFormula: svc.BrewFormula,
			Restart:     svc.Restart,
			Status:      svc.Status,
		}
		if svc.DeclaresLaunchd() {
			ls.LaunchdPlist = svc.Launchd.Plist
			if label, err := launchdLabelFor(svc, sourceRoot); err == nil {
				ls.LaunchdLabel = label
			}
		}
		if svc.DeclaresSystemd() {
			ls.SystemdUnit = svc.Systemd.Unit
			if unitBase, err := systemdNameFor(name, svc); err == nil {
				ls.SystemdName = unitBase
			}
		}
		if svc.DeclaresScheduledTask() {
			ls.ScheduledTaskFingerprint = schema.ScheduledTaskFingerprint(svc.ScheduledTask)
			ls.ScheduledTaskName = schtasksServiceTaskName(name)
		}
		lock = append(lock, ls)
	}
	sort.Slice(lock, func(i, j int) bool {
		return lock[i].Name < lock[j].Name
	})
	return lock
}

// systemdProbeTimeout bounds the read-only systemctl probe so a stalled
// supervisor cannot hang preflight. Tests shorten it.
var systemdProbeTimeout = 5 * time.Second

// IsSystemdAvailable reports whether systemctl is available on the path.
func IsSystemdAvailable() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return false
	}
	// Ensure systemd is actually running for the user. Bound the call so a
	// hung systemctl cannot stall a read-only preflight.
	ctx, cancel := context.WithTimeout(context.Background(), systemdProbeTimeout)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Run() == nil
}

// IsLaunchdAvailable reports whether launchctl is available on the path.
func IsLaunchdAvailable() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	_, err := exec.LookPath("launchctl")
	return err == nil
}

// IsSchtasksAvailable reports whether Windows Task Scheduler (schtasks) can
// register per-user jobs. GOOS-gated so a stray schtasks binary on Unix PATH
// cannot claim Windows support.
func IsSchtasksAvailable() bool {
	if runtime.GOOS != "windows" {
		return false
	}
	_, err := exec.LookPath("schtasks")
	return err == nil
}

// SystemdUnitContent returns the systemd unit file content for the given service.
func SystemdUnitContent(name string, svc schema.Service) string {
	name = stripLineBreaks(name)
	content := fmt.Sprintf(`[Unit]
Description=genv managed service: %s

[Service]
ExecStart=%s
`, name, renderSystemdCommand(svc.Start))

	if len(svc.Stop) > 0 {
		content += fmt.Sprintf("ExecStop=%s\n", renderSystemdCommand(svc.Stop))
	}
	if len(svc.Restart) > 0 {
		content += fmt.Sprintf("ExecReload=%s\n", renderSystemdCommand(svc.Restart))
	}

	content += `
[Install]
WantedBy=default.target
`
	return content
}

// LaunchdPlistContent returns the launchd plist file content for the given service.
func LaunchdPlistContent(name string, svc schema.Service) string {
	name = stripLineBreaks(name)
	var b strings.Builder
	for _, arg := range svc.Start {
		fmt.Fprintf(&b, "        <string>%s</string>\n", xmlEscape(stripLineBreaks(arg)))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>genv.%s</string>
    <key>ProgramArguments</key>
    <array>
%s    </array>
    <key>RunAtLoad</key>
    <true/>
</dict>
</plist>
`, xmlEscape(name), b.String())
}

func renderSystemdCommand(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, systemdQuoteArg(stripLineBreaks(arg)))
	}
	return strings.Join(quoted, " ")
}

// systemdQuoteArg quotes a single ExecStart/ExecStop argument. systemd expands
// % specifiers inside quoted values too, and "%%" is the escape, so a literal
// % (e.g. a `date +%s` format) must be doubled or systemd rewrites it before
// the process sees it.
func systemdQuoteArg(arg string) string {
	if arg == "" {
		return `""`
	}
	arg = strings.ReplaceAll(arg, `\`, `\\`)
	arg = strings.ReplaceAll(arg, `"`, `\"`)
	arg = escapeSystemdSpecifiers(arg)
	return `"` + arg + `"`
}

// escapeSystemdSpecifiers doubles "%" so systemd passes it through literally.
func escapeSystemdSpecifiers(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

func stripLineBreaks(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(s, "\n", " ")
}

func xmlEscape(s string) string {
	var b strings.Builder
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return s
	}
	return b.String()
}

func homeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	if home == "" {
		return "", fmt.Errorf("cannot determine home directory")
	}
	return home, nil
}

func applySystemd(ctx context.Context, name string, svc schema.Service, verbose bool) error {
	home, err := homeDir()
	if err != nil {
		return err
	}
	unitDir := filepath.Join(home, ".config/systemd/user")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return fmt.Errorf("creating systemd unit directory: %w", err)
	}

	unitName := systemdUnitName(name)
	unitPath := filepath.Join(unitDir, unitName)

	if err := os.WriteFile(unitPath, []byte(SystemdUnitContent(name, svc)), 0o644); err != nil {
		return fmt.Errorf("writing systemd unit file %q: %w", unitPath, err)
	}

	if verbose {
		_, _ = fmt.Fprintf(os.Stdout, "  service: starting %s via systemd\n", name)
	}

	// reload daemon, enable and start service
	_ = systemctlRun(ctx, "--user", "daemon-reload")
	if err := systemctlRun(ctx, "--user", "enable", "--now", unitName); err != nil {
		return fmt.Errorf("enabling systemd service %q: %w\nTip: to view logs run: %s", unitName, err, SystemdLogsHint(name))
	}

	return nil
}

func removeSystemd(ctx context.Context, name string, verbose bool) error {
	home, err := homeDir()
	if err != nil {
		return err
	}
	unitName := systemdUnitName(name)
	unitPath := filepath.Join(home, ".config/systemd/user", unitName)

	if verbose {
		_, _ = fmt.Fprintf(os.Stdout, "  service: stopping and removing %s via systemd\n", name)
	}

	_ = systemctlRun(ctx, "--user", "stop", unitName)
	_ = systemctlRun(ctx, "--user", "disable", unitName)

	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing systemd unit file %q: %w", unitPath, err)
	}

	_ = systemctlRun(ctx, "--user", "daemon-reload")
	return nil
}

func applyLaunchd(ctx context.Context, name string, svc schema.Service, verbose bool) error {
	home, err := homeDir()
	if err != nil {
		return err
	}
	agentDir := filepath.Join(home, "Library/LaunchAgents")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		return fmt.Errorf("creating launchd agent directory: %w", err)
	}

	plistName := launchdPlistName(name)
	plistPath := filepath.Join(agentDir, plistName)

	if err := os.WriteFile(plistPath, []byte(LaunchdPlistContent(name, svc)), 0o644); err != nil {
		return fmt.Errorf("writing launchd plist file %q: %w", plistPath, err)
	}

	if verbose {
		_, _ = fmt.Fprintf(os.Stdout, "  service: starting %s via launchd\n", name)
	}

	label := strings.TrimSuffix(plistName, ".plist")
	_ = bootoutLaunchd(ctx, label)
	if err := bootstrapLaunchd(ctx, plistPath); err != nil {
		return fmt.Errorf("loading launchd service %q: %w\nTip: to view logs run: log show --predicate 'subsystem == \"genv\"' --last 1h", name, err)
	}

	return nil
}

func removeLaunchd(ctx context.Context, name string, verbose bool) error {
	home, err := homeDir()
	if err != nil {
		return err
	}
	plistName := launchdPlistName(name)
	plistPath := filepath.Join(home, "Library/LaunchAgents", plistName)

	if verbose {
		_, _ = fmt.Fprintf(os.Stdout, "  service: stopping and removing %s via launchd\n", name)
	}

	_ = bootoutLaunchd(ctx, strings.TrimSuffix(plistName, ".plist"))

	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("removing launchd plist file %q: %w", plistPath, err)
	}

	return nil
}
