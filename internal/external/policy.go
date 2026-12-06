package external

import (
	"fmt"

	"github.com/ks1686/genv/internal/schema"
)

// ExecutionMode distinguishes an interactive command from --yes and scheduler runs.
type ExecutionMode uint8

const (
	ExecutionInteractive ExecutionMode = iota
	ExecutionAssumeYes
	ExecutionUnattended
)

// PolicyInput describes the risk properties of one external action.
type PolicyInput struct {
	Verified          bool
	Script            bool
	InsecureTransport bool
	BackgroundAllowed bool
	Mode              ExecutionMode
}

// CheckExecutionPolicy rejects external actions that cannot run in the requested mode.
func CheckExecutionPolicy(input PolicyInput) error {
	if input.Mode != ExecutionInteractive && !input.Verified {
		return fmt.Errorf("unverified external packages require interactive acknowledgement")
	}
	if input.Mode != ExecutionInteractive && input.InsecureTransport {
		return fmt.Errorf("external packages using insecure HTTP cannot run unattended")
	}
	if input.Mode != ExecutionInteractive && input.Script && !input.BackgroundAllowed {
		return fmt.Errorf("external installer scripts require allowBackgroundExecution for unattended execution")
	}
	return nil
}

// StaticBackground is the unattended decision that can be made without
// downloading an artifact or contacting a release host.
//
// Deferred is set when the worker would refuse the recipe before elevation
// is considered (an installer script without allowBackgroundExecution).
// NeedsElevation is set for install.scope system. Unknown is set when no
// single platform recipe matches the host. Artifact verification and the
// transport scheme need the downloaded URL, so RuntimeNote names those
// checks and the caller leaves them for execution time.
type StaticBackground struct {
	Deferred       bool
	NeedsElevation bool
	Unknown        bool
	Reason         string
	RuntimeNote    string
}

// BackgroundPolicy classifies one external recipe for an unattended run.
// It does not download, resolve a release, or touch the network.
func BackgroundPolicy(pkg schema.Package, host Host) StaticBackground {
	if pkg.External == nil {
		return StaticBackground{Unknown: true, Reason: "external recipe is missing"}
	}
	platform, err := SelectPlatform(pkg.External.Platforms, host)
	if err != nil {
		return StaticBackground{Unknown: true, Reason: err.Error()}
	}
	install := platform.Install
	if install.Type == "script" && !pkg.External.AllowBackgroundExecution {
		return StaticBackground{
			Deferred: true,
			Reason:   "external installer scripts require allowBackgroundExecution for unattended execution",
		}
	}
	note := "artifact verification and transport are checked at run time"
	if install.Scope == "system" {
		return StaticBackground{
			NeedsElevation: true,
			Reason:         "system-scope external install needs elevation",
			RuntimeNote:    note,
		}
	}
	return StaticBackground{RuntimeNote: note}
}
