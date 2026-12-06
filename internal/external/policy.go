package external

import (
	"fmt"
	"net/url"
	"os"
	"strings"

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

// RejectInstall is the refusal Engine.Install applies before it writes a
// managed external package: the destination must stay inside the declared
// scope, then CheckExecutionPolicy. Preflight calls it with the facts that
// are knowable without a download.
func RejectInstall(install schema.ExternalInstall, home string, policy PolicyInput) error {
	if err := validateInstallScope(install, home); err != nil {
		return err
	}
	return CheckExecutionPolicy(policy)
}

// StaticBackground is the unattended decision that can be made without
// downloading an artifact or contacting a release host.
//
// Deferred is set when the worker would refuse the recipe before any write
// (an installer script without allowBackgroundExecution). Unknown is set when
// no single platform recipe matches the host. SystemDestinations are direct
// or archive writes. An unattended run never sudoes those writes, so the
// caller checks directory writability instead of a sudo probe. Artifact
// verification and the transport scheme need the downloaded URL, so
// RuntimeNote names those checks and the caller leaves them for execution time.
type StaticBackground struct {
	Deferred           bool
	Unknown            bool
	SystemDestinations []string
	Reason             string
	RuntimeNote        string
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
	note := "artifact verification and transport are checked at run time"
	out := StaticBackground{RuntimeNote: note}
	if install.Scope == "system" && install.Type != "script" {
		out.SystemDestinations = systemWriteDestinations(install)
		out.Reason = "system-scope external install writes without sudo when unattended"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return StaticBackground{Unknown: true, Reason: "home directory is unavailable"}
	}
	// Empty verify is unverified once Install runs. A non-empty verify list
	// is only known after the artifact is fetched, so it is not a static refusal.
	if err := RejectInstall(install, home, PolicyInput{
		Mode:              ExecutionUnattended,
		Verified:          len(pkg.External.Verify) > 0,
		Script:            install.Type == "script",
		InsecureTransport: literalHTTP(platform.ArtifactURL),
		BackgroundAllowed: pkg.External.AllowBackgroundExecution,
	}); err != nil {
		out.Deferred = true
		out.Reason = err.Error()
		return out
	}
	return out
}

func literalHTTP(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Scheme == "http"
}

func systemWriteDestinations(install schema.ExternalInstall) []string {
	var dests []string
	if install.Destination != "" {
		dests = append(dests, install.Destination)
	}
	for _, file := range install.Files {
		if file.To != "" {
			dests = append(dests, file.To)
		}
	}
	return dests
}

// SystemWriteNeedsElevation reports whether an unattended system-scope file
// write to destination would be refused. The scheduler never sudoes that
// write. The check only stats directories.
func SystemWriteNeedsElevation(destination string) (bool, error) {
	expanded, err := expandDestination(destination)
	if err != nil {
		return false, err
	}
	return destinationRequiresElevation(expanded), nil
}
