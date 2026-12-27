// Package output provides stable JSON envelope types for machine-readable
// genv output. The Envelope type is the top-level wrapper emitted to stdout
// when a command is run with --json. Inner Data types are stable across
// patch releases; new optional fields may be added in minor releases.
package output

import (
	"encoding/json"
	"io"
)

// SchemaVersion is the version of the JSON output envelope schema.
// Consumers should check this field to detect incompatible schema changes.
// The schema version follows the same major-version policy as genv itself:
// breaking changes bump the major version; new optional fields are additive.
const SchemaVersion = "1"

// Envelope is the top-level JSON wrapper emitted for every --json response.
type Envelope struct {
	Version string      `json:"version"`
	Command string      `json:"command"`
	OK      bool        `json:"ok"`
	Data    interface{} `json:"data,omitempty"`
	Errors  []string    `json:"errors,omitempty"`
}

// PlanPackage is a single entry in a PlanResult list.
type PlanPackage struct {
	ID       string           `json:"id"`
	Manager  string           `json:"manager,omitempty"`
	Cmd      string           `json:"cmd,omitempty"`
	External *ExternalDetails `json:"external,omitempty"`
}

// ExternalDetails describes a managed external release without exposing credentials.
type ExternalDetails struct {
	SourceType               string   `json:"sourceType"`
	Repository               string   `json:"repository,omitempty"`
	Version                  string   `json:"version,omitempty"`
	Verification             []string `json:"verification,omitempty"`
	InstallType              string   `json:"installType,omitempty"`
	Scope                    string   `json:"scope,omitempty"`
	AllowBackgroundExecution bool     `json:"allowBackgroundExecution,omitempty"`
}

// FilePlanEntry is one planned filesystem change in an apply plan.
type FilePlanEntry struct {
	Source string `json:"source,omitempty"`
	Target string `json:"target"`
	Mode   string `json:"mode"`
	Kind   string `json:"kind"`
}

// StatePaths names the lock and env/shell fragment files an apply will use.
type StatePaths struct {
	Dir   string `json:"dir"`
	Lock  string `json:"lock"`
	Env   string `json:"env,omitempty"`
	Shell string `json:"shell,omitempty"`
}

// PlanResult is the Data payload for `genv apply [--dry-run] --json`.
type PlanResult struct {
	ToInstall       []PlanPackage   `json:"toInstall"`
	ToRemove        []PlanPackage   `json:"toRemove"`
	Unchanged       []PlanPackage   `json:"unchanged"`
	Adopted         []PlanPackage   `json:"adopted,omitempty"`
	Unresolved      int             `json:"unresolved"`
	ServicesToStart []string        `json:"servicesToStart,omitempty"`
	ServicesToStop  []string        `json:"servicesToStop,omitempty"`
	Files           []FilePlanEntry `json:"files,omitempty"`
	FailedHooks     []string        `json:"failedHooks,omitempty"`
	State           *StatePaths     `json:"state,omitempty"`
}

// StatusEntry is a single package entry in a StatusResult.
type StatusEntry struct {
	ID               string           `json:"id"`
	Manager          string           `json:"manager,omitempty"`
	Kind             string           `json:"kind"` // "ok" | "drift" | "missing" | "present" | "extra"
	SpecVersion      string           `json:"specVersion,omitempty"`
	InstalledVersion string           `json:"installedVersion,omitempty"`
	External         *ExternalDetails `json:"external,omitempty"`
}

// StatusResult is the Data payload for `genv status --json`.
type StatusResult struct {
	ActiveProfile  string               `json:"activeProfile,omitempty"`
	Entries        []StatusEntry        `json:"entries"`
	EnvEntries     []EnvStatusEntry     `json:"envEntries,omitempty"`
	ShellEntries   []ShellStatusEntry   `json:"shellEntries,omitempty"`
	ServiceEntries []ServiceStatusEntry `json:"serviceEntries,omitempty"`
	FileEntries    []FilePlanEntry      `json:"fileEntries,omitempty"`
	FailedHooks    []string             `json:"failedHooks,omitempty"`
}

// ScanResult is the Data payload for `genv scan --json`.
type ScanResult struct {
	Added    int      `json:"added"`
	Skipped  int      `json:"skipped"`
	DryRun   bool     `json:"dryRun,omitempty"`
	Packages []string `json:"packages,omitempty"`
	// Unreadable names the managers whose inventory could not be read. It is
	// reported even when the rest of the scan succeeds, so a partial inventory
	// is not mistaken for a complete one.
	Unreadable []string `json:"unreadableManagers,omitempty"`
}

// ApplyResult is the Data payload for `genv apply --json` (non-dry-run).
type ApplyResult struct {
	Installed       []string `json:"installed"`
	Uninstalled     []string `json:"uninstalled"`
	EnvApplied      []string `json:"envApplied,omitempty"`
	EnvRemoved      []string `json:"envRemoved,omitempty"`
	ShellApplied    []string `json:"shellApplied,omitempty"`
	ShellRemoved    []string `json:"shellRemoved,omitempty"`
	ServicesApplied []string `json:"servicesApplied,omitempty"`
	ServicesRemoved []string `json:"servicesRemoved,omitempty"`
	FilesApplied    []string `json:"filesApplied,omitempty"`
	FilesUpdated    []string `json:"filesUpdated,omitempty"`
	FailedHooks     []string `json:"failedHooks,omitempty"`
	// Services reports the dependency-aware restart phase, so `apply --json`
	// acts the same as `apply` and says so. An output flag must never change
	// what a command does.
	Services []UpgradeServiceRestart `json:"services,omitempty"`
}

// EnvStatusEntry is a single env variable entry in an EnvStatusResult.
type EnvStatusEntry struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"` // "ok" | "modified" | "missing" | "extra"
	SpecValue string `json:"specValue,omitempty"`
	LockValue string `json:"lockValue,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

// EnvStatusResult is the Data payload for `genv env list --json` and the env
// section of `genv status --json`.
type EnvStatusResult struct {
	Entries []EnvStatusEntry `json:"entries"`
}

// ShellStatusEntry is a single shell config entry in a ShellStatusResult.
type ShellStatusEntry struct {
	Kind      string `json:"kind"`      // "ok" | "modified" | "missing" | "extra"
	EntryType string `json:"entryType"` // "alias" | "function" | "source"
	Name      string `json:"name"`
	SpecValue string `json:"specValue,omitempty"`
	LockValue string `json:"lockValue,omitempty"`
}

// ShellStatusResult is the Data payload for `genv shell status --json`.
type ShellStatusResult struct {
	Entries []ShellStatusEntry `json:"entries"`
}

// ServiceStatusEntry is a single service entry in a ServiceStatusResult.
type ServiceStatusEntry struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"` // "ok" | "modified" | "missing" | "extra"
	Running bool   `json:"running"`
}

// ServiceStatusResult is the Data payload for `genv service status --json`
// and the service section of `genv status --json`.
type ServiceStatusResult struct {
	Entries []ServiceStatusEntry `json:"entries"`
}

// PreflightIdentity is who would run the scheduled worker.
type PreflightIdentity struct {
	User       string `json:"user"`
	Euid       string `json:"euid"`
	Supervisor string `json:"supervisor"`
}

// PreflightScheduler is the registered timer and the spec's updates block.
// Mode is "check-only" or "autoApply". A check-only timer does not upgrade.
type PreflightScheduler struct {
	Registered bool   `json:"registered"`
	Enabled    bool   `json:"enabled"`
	Executing  bool   `json:"executing"`
	Interval   string `json:"interval,omitempty"`
	Mode       string `json:"mode"`
	Notify     bool   `json:"notify"`
	Detail     string `json:"detail,omitempty"`
}

// PreflightRowOut is one tracked package in a preflight report.
// Update is always "not checked": preflight does not ask whether a newer
// version exists.
type PreflightRowOut struct {
	ID       string `json:"id"`
	Manager  string `json:"manager"`
	Scope    string `json:"scope"`
	Verdict  string `json:"verdict"`
	Update   string `json:"update"`
	Reason   string `json:"reason"`
	NextStep string `json:"nextStep,omitempty"`
}

// PreflightRefresh is an index refresh the worker would run or skip.
type PreflightRefresh struct {
	Manager string `json:"manager"`
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
}

// PreflightSummary counts rows by verdict.
type PreflightSummary struct {
	Eligible int `json:"eligible"`
	Deferred int `json:"deferred"`
	Excluded int `json:"excluded"`
	Unknown  int `json:"unknown"`
}

// PreflightHelper is a read-only probe of the privileged updates helper.
// Reachable does not expand user authority; root policy still gates packages.
type PreflightHelper struct {
	Reachable bool   `json:"reachable"`
	Socket    string `json:"socket,omitempty"`
	Note      string `json:"note,omitempty"`
}

// PreflightResult is the Data payload for `genv updates preflight --json`.
type PreflightResult struct {
	SpecPath  string             `json:"specPath"`
	LockPath  string             `json:"lockPath,omitempty"`
	Target    string             `json:"target,omitempty"`
	Identity  PreflightIdentity  `json:"identity"`
	Scheduler PreflightScheduler `json:"scheduler"`
	Filters   UpgradeFilters     `json:"filters"`
	Scope     string             `json:"scope"`
	ScopeNote string             `json:"scopeNote"`
	Update    string             `json:"update"`
	Privilege string             `json:"privilege"`
	Helper    *PreflightHelper   `json:"helper,omitempty"`
	Note      string             `json:"note"`
	Rows      []PreflightRowOut  `json:"rows"`
	Refresh   []PreflightRefresh `json:"refresh"`
	Summary   PreflightSummary   `json:"summary"`
	Warnings  []string           `json:"warnings,omitempty"`
	Errors    []string           `json:"errors,omitempty"`
}

// Write serializes env to w as a single JSON line followed by a newline.
func Write(w io.Writer, env Envelope) error {
	return json.NewEncoder(w).Encode(env)
}

// UpgradeFilters summarizes which filters were applied to the upgrade plan.
type UpgradeFilters struct {
	Only         []string `json:"only,omitempty"`
	Skip         []string `json:"skip,omitempty"`
	OnlyManager  []string `json:"onlyManager,omitempty"`
	SkipManager  []string `json:"skipManager,omitempty"`
	HooksSkipped bool     `json:"hooksSkipped,omitempty"`
	All          bool     `json:"all,omitempty"`
}

// UpgradeBatch represents a single batched command in the upgrade plan.
type UpgradeBatch struct {
	Manager  string           `json:"manager"`
	IDs      []string         `json:"ids"`
	PkgNames []string         `json:"pkgNames"`
	Cmd      string           `json:"cmd"`
	Status   string           `json:"status"`
	Error    string           `json:"error,omitempty"`
	External *ExternalDetails `json:"external,omitempty"`
}

// UpgradeSkipped represents a package skipped during upgrade planning.
type UpgradeSkipped struct {
	ID      string `json:"id"`
	Manager string `json:"manager"`
	Reason  string `json:"reason"`
}

// UpgradePackage represents a package whose version was updated.
type UpgradePackage struct {
	ID         string `json:"id"`
	Manager    string `json:"manager"`
	NewVersion string `json:"newVersion"`
}

// UpgradeHookResult represents a failed hook execution.
type UpgradeHookResult struct {
	Phase string `json:"phase"`
	Error string `json:"error"`
}

// UpgradeStep is one named upgrade-runner step (system, firmware, later extras).
// Tracked packages stay in Batches for compatibility.
type UpgradeStep struct {
	Name     string   `json:"name"`
	Status   string   `json:"status"`
	Reason   string   `json:"reason,omitempty"`
	Commands []string `json:"commands,omitempty"`
}

// UpgradeResult is the Data payload for `genv upgrade [--dry-run] --json`.
type UpgradeResult struct {
	DryRun      bool                `json:"dryRun"`
	Refresh     []UpgradeBatch      `json:"refresh,omitempty"`
	Batches     []UpgradeBatch      `json:"batches"`
	Steps       []UpgradeStep       `json:"steps,omitempty"`
	Updated     []UpgradePackage    `json:"updated,omitempty"`
	Skipped     []UpgradeSkipped    `json:"skipped,omitempty"`
	Warnings    []string            `json:"warnings,omitempty"`
	FailedHooks []UpgradeHookResult `json:"failedHooks,omitempty"`
	// Services reports what the dependency-aware restart phase decided for each
	// service. Without it, `--json` would leave the same machine in a different
	// state than the text path while reporting nothing about it.
	Services []UpgradeServiceRestart `json:"services,omitempty"`
	Filters  UpgradeFilters          `json:"filters"`
}

// UpgradeServiceRestart is one service's restart outcome.
//
// Action is what was done: "restarted", "started", "skipped", "deferred".
// ReadinessError is set when the service started but never reported ready,
// which is a different failure from the restart itself failing.
type UpgradeServiceRestart struct {
	Service        string `json:"service"`
	Action         string `json:"action"`
	Reason         string `json:"reason,omitempty"`
	PendingCleared bool   `json:"pendingCleared,omitempty"`
	// PendingError is set when the in-flight record could not be written, so an
	// interruption during the restart would leave nothing to recover from.
	PendingError   string `json:"pendingError,omitempty"`
	ReadinessError string `json:"readinessError,omitempty"`
	Error          string `json:"error,omitempty"`
}
