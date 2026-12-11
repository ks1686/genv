package helperinstall

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ks1686/genv/internal/helperpolicy"
)

// Action is one planned filesystem change.
type Action string

const (
	ActionCreate    Action = "create"
	ActionReplace   Action = "replace"
	ActionUnchanged Action = "unchanged"
)

// State is the installed helper's overall condition.
type State string

const (
	StateAbsent   State = "absent"
	StateInactive State = "inactive"
	StateActive   State = "active"
	StatePartial  State = "partial"
	StateDrifted  State = "drifted"
	StateInsecure State = "insecure"
)

// Step is one install action.
type Step struct {
	Name   string
	Action Action
	Path   string
	Detail string
}

// Report is the result of install or uninstall.
type Report struct {
	Steps        []Step
	State        State
	Warnings     []string
	Kept         []string
	Notes        []string
	BinarySHA256 string
}

// WarningsText joins warning lines.
func (r Report) WarningsText() string { return strings.Join(r.Warnings, "\n") }

// DetailText joins step lines.
func (r Report) DetailText() string {
	var b strings.Builder
	for _, s := range r.Steps {
		fmt.Fprintf(&b, "%s %s %s\n", s.Name, s.Action, s.Detail)
	}
	return b.String()
}

// SupervisorState is the read-only supervisor view.
type SupervisorState struct {
	Loaded, Enabled, Active bool
}

// Supervisor talks to systemd or launchd with a fixed argv and a cleared environment.
type Supervisor interface {
	Kind() string
	Available(ctx context.Context) error
	Inspect(ctx context.Context) (SupervisorState, error)
	ReloadUnits(ctx context.Context) error
	DeactivateAndForget(ctx context.Context) error
	// Enable activates the helper unit/plist (systemctl enable --now / launchctl enable+bootstrap).
	Enable(ctx context.Context) error
	// Disable stops and disables the helper (systemctl disable --now / launchctl bootout+disable).
	Disable(ctx context.Context) error
}

// Component is one installed file in a status report.
type Component struct {
	Name, Path string
	Present    bool
	OK         bool
	Problem    string
}

// Status is the read-only view of the helper files.
type Status struct {
	OS                      string
	Supervisor              string
	State                   State
	Components              []Component
	Policy                  *helperpolicy.Summary
	PolicyIssues            []helperpolicy.Issue
	PolicySHA256            string
	BinarySHA256            string
	BinaryMatchesRunning    bool
	InstalledVersion        string
	RunningVersion          string
	VersionRelation         string
	Loaded, Enabled, Active bool
}

// ExitCode maps a status to the CLI exit code.
func (s Status) ExitCode() int {
	if s.State == StateInsecure {
		return 4
	}
	if len(s.PolicyIssues) > 0 && s.State != StateAbsent {
		return 3
	}
	switch s.State {
	case StateDrifted, StatePartial:
		return 4
	default:
		return 0
	}
}

// RunConfig is the install/status/uninstall request. Tests set the root and
// the trusted uid; production uses euid 0 and uid 0.
type RunConfig struct {
	Layout         Layout
	Host           helperpolicy.Host
	Supervisor     Supervisor
	EUID           int
	InvokingUID    uint32
	TrustedUID     uint32
	TrustedGID     uint32
	GOOS           string
	RunningVersion string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Interactive    bool
	OpenExe        func() (*os.File, error)
	PolicyPath     string
	PolicyPin      string
	BinaryPin      string
	// Answer is test-only. A production caller must leave it empty so install
	// reads the TTY prompt. Setting it to "y" skips that prompt.
	Answer string
	EOF    bool
	// WarnInvoking asks install to note when InvokingUID is not the policy caller.
	WarnInvoking bool
}

func (c RunConfig) out() io.Writer {
	if c.Stdout != nil {
		return c.Stdout
	}
	return io.Discard
}

func (c RunConfig) err() io.Writer {
	if c.Stderr != nil {
		return c.Stderr
	}
	return io.Discard
}
