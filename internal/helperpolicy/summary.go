package helperpolicy

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Summary is the stable view printed by policy check and status.
// System.Enabled is always present, including when the key was omitted.
type Summary struct {
	SchemaVersion string         `json:"schemaVersion"`
	Description   string         `json:"description,omitempty"`
	Caller        Caller         `json:"caller"`
	Tracked       TrackedSummary `json:"tracked"`
	System        SystemScope    `json:"system"`
	Windows       []Window       `json:"windows,omitempty"`
	Restart       RestartSummary `json:"restart"`
	SHA256        string         `json:"sha256"`
}

// TrackedSummary is the tracked section of a summary.
type TrackedSummary struct {
	Enabled  bool     `json:"enabled"`
	Managers []string `json:"managers,omitempty"`
	Packages []string `json:"packages,omitempty"`
}

// RestartSummary is the restart section of a summary.
type RestartSummary struct {
	Mode     string   `json:"mode"`
	Services []string `json:"services,omitempty"`
}

func summarize(p Policy, sum string) Summary {
	s := Summary{
		SchemaVersion: p.SchemaVersion,
		Description:   p.Description,
		Caller:        p.Caller,
		Tracked: TrackedSummary{
			Enabled:  p.Tracked.Enabled,
			Managers: p.Tracked.Managers,
			Packages: p.Tracked.Packages,
		},
		System: p.System,
		Restart: RestartSummary{
			Mode:     p.Restart.Mode,
			Services: p.Restart.Services,
		},
		SHA256: sum,
	}
	if len(p.Windows) > 0 {
		s.Windows = p.Windows
	}
	return s
}

// Human renders the summary as stable lines. system is always explicit.
func (s Summary) Human() string {
	var b strings.Builder
	fmt.Fprintf(&b, "schemaVersion: %s\n", s.SchemaVersion)
	if s.Description != "" {
		fmt.Fprintf(&b, "description: %s\n", s.Description)
	}
	fmt.Fprintf(&b, "caller: %s (uid %d)\n", s.Caller.User, s.Caller.UID)
	if s.Tracked.Enabled {
		fmt.Fprintf(&b, "tracked: enabled\n")
		if len(s.Tracked.Managers) > 0 {
			fmt.Fprintf(&b, "managers: %s\n", strings.Join(s.Tracked.Managers, ", "))
		}
		if len(s.Tracked.Packages) > 0 {
			fmt.Fprintf(&b, "packages: %s\n", strings.Join(s.Tracked.Packages, ", "))
		}
	} else {
		fmt.Fprintf(&b, "tracked: disabled\n")
	}
	if s.System.Enabled {
		fmt.Fprintf(&b, "system: enabled\n")
	} else {
		fmt.Fprintf(&b, "system: disabled\n")
	}
	if len(s.Windows) > 0 {
		b.WriteString("windows:\n")
		for _, w := range s.Windows {
			fmt.Fprintf(&b, "- %s %s-%s %s\n", strings.Join(w.Days, ","), w.Start, w.End, w.TimeZone)
		}
	}
	if s.Restart.Mode == "services" {
		fmt.Fprintf(&b, "restart: services\n")
		if len(s.Restart.Services) > 0 {
			fmt.Fprintf(&b, "services: %s\n", strings.Join(s.Restart.Services, ", "))
		}
	} else {
		fmt.Fprintf(&b, "restart: %s\n", s.Restart.Mode)
	}
	fmt.Fprintf(&b, "sha256: %s\n", s.SHA256)
	return b.String()
}

// Canonical returns schema JSON with no fields outside the policy schema.
// It is used to prove an accepted policy re-marshals inside the schema.
func (p Policy) Canonical() []byte {
	dto := struct {
		SchemaVersion string           `json:"schemaVersion"`
		Description   string           `json:"description,omitempty"`
		Caller        Caller           `json:"caller"`
		Tracked       canonicalTracked `json:"tracked"`
		System        SystemScope      `json:"system"`
		Windows       []Window         `json:"windows,omitempty"`
		Restart       canonicalRestart `json:"restart"`
	}{
		SchemaVersion: p.SchemaVersion,
		Description:   p.Description,
		Caller:        p.Caller,
		Tracked: canonicalTracked{
			Enabled:  p.Tracked.Enabled,
			Managers: p.Tracked.Managers,
			Packages: p.Tracked.Packages,
		},
		System: p.System,
		Restart: canonicalRestart{
			Mode:     p.Restart.Mode,
			Services: p.Restart.Services,
		},
	}
	if len(p.Windows) > 0 {
		dto.Windows = p.Windows
	}
	out, err := json.Marshal(dto)
	if err != nil {
		return []byte("{}")
	}
	return out
}

type canonicalTracked struct {
	Enabled  bool     `json:"enabled"`
	Managers []string `json:"managers,omitempty"`
	Packages []string `json:"packages,omitempty"`
}

type canonicalRestart struct {
	Mode     string   `json:"mode"`
	Services []string `json:"services,omitempty"`
}
