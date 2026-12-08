// Package helperpolicy parses and validates the privileged update helper
// policy. It is pure: it does not read the clock, the user database, or the
// filesystem. Callers inject a Host.
package helperpolicy

import "time"

const (
	// SchemaVersion is the only policy schema this package accepts.
	SchemaVersion = "1"
	// MaxPolicyBytes is the largest policy file that will be parsed.
	MaxPolicyBytes = 64 << 10
	// MaxPackages is the tracked package cap.
	MaxPackages = 1024
	// MaxServices is the restart.services cap.
	MaxServices = 64
	// MaxWindows is the maintenance-window cap.
	MaxWindows = 14
	// MaxDescriptionRunes is the description cap. The text is never executed.
	MaxDescriptionRunes = 256
)

// Policy is a parsed policy. Load is the only constructor that has also
// passed semantic validation; Parse can return a Policy with issues.
type Policy struct {
	SchemaVersion string
	Description   string
	Caller        Caller
	Tracked       TrackedScope
	System        SystemScope
	Windows       []Window
	Restart       Restart

	// systemEnabledSet is true when the JSON contained system.enabled.
	// A missing key stays false so the zero value cannot enable system scope.
	systemEnabledSet   bool
	trackedManagersSet bool
	trackedPackagesSet bool
	restartServicesSet bool
	descriptionSet     bool
}

// Caller names the one uid allowed to talk to the helper.
type Caller struct {
	UID  uint32 `json:"uid"`
	User string `json:"user"`
}

// TrackedScope is the per-package allowlist. Managers and packages must be
// absent when Enabled is false.
type TrackedScope struct {
	Enabled  bool
	Managers []string
	Packages []string
}

// SystemScope is the whole-system opt-in. The command is chosen by the
// helper from the OS, never by the policy. A missing enabled key is false.
type SystemScope struct {
	Enabled bool `json:"enabled"`
}

// Window is one maintenance interval. End < Start wraps past midnight.
type Window struct {
	Days     []string `json:"days"`
	Start    string   `json:"start"`
	End      string   `json:"end"`
	TimeZone string   `json:"timeZone"`
}

// Restart limits what may be restarted after a successful operation.
type Restart struct {
	Mode     string
	Services []string
}

// Host is everything Validate needs from the machine.
type Host struct {
	OS           string
	MinCallerUID uint32
	LookupUser   func(name string) (uid uint32, err error)
	LookupUID    func(uid uint32) (name string, err error)
	LoadLocation func(name string) (*time.Location, error)
}

// Issue is one parse or validation failure. Message never echoes more than
// 64 bytes of an offending token.
type Issue struct {
	Field   string
	Message string
	Line    int
	Col     int
}

// Validated is a policy that passed Parse and Validate. The bytes it stores
// are the exact bytes that were hashed.
type Validated struct {
	policy Policy
	raw    []byte
	sum    [32]byte
}
