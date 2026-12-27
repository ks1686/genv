package helperpolicy

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var (
	packageNameRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._@-]{0,127}$`)
	linuxServiceRE = regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]{1,200}\.service$`)
	darwinLabelRE  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,200}$`)
	clockRE        = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
)

var linuxManagers = map[string]bool{"pacman": true, "apt": true, "dnf": true}

var weekdays = map[string]bool{
	"mon": true, "tue": true, "wed": true, "thu": true, "fri": true, "sat": true, "sun": true,
}

// Load parses data and validates it against h. On success the returned value
// holds the original bytes.
func Load(data []byte, h Host) (Validated, []Issue) {
	p, issues := Parse(data)
	if len(issues) > 0 {
		return Validated{}, issues
	}
	issues = p.Validate(h)
	if len(issues) > 0 {
		return Validated{}, issues
	}
	sum := sha256.Sum256(data)
	return Validated{
		policy: p,
		raw:    append([]byte(nil), data...),
		sum:    sum,
	}, nil
}

// Policy returns a copy of the validated policy.
func (v Validated) Policy() Policy { return v.policy }

// Bytes returns a copy of the exact bytes that were validated and hashed.
func (v Validated) Bytes() []byte { return append([]byte(nil), v.raw...) }

// SHA256 returns the lowercase hex digest of Bytes.
func (v Validated) SHA256() string { return fmt.Sprintf("%x", v.sum[:]) }

// Summary returns the human and JSON view of the policy.
func (v Validated) Summary() Summary { return summarize(v.policy, v.SHA256()) }

// Validate applies semantic rules. h.OS selects the manager and service enums.
func (p Policy) Validate(h Host) []Issue {
	var issues []Issue
	if p.SchemaVersion != SchemaVersion {
		issues = append(issues, Issue{Field: "schemaVersion", Message: "unsupported version " + capToken(p.SchemaVersion)})
	}
	if p.descriptionSet {
		if msg := checkDescription(p.Description); msg != "" {
			issues = append(issues, Issue{Field: "description", Message: msg})
		}
	}
	issues = append(issues, checkCaller(p.Caller, h)...)
	issues = append(issues, checkTracked(p, h.OS)...)
	issues = append(issues, checkWindows(p, h)...)
	issues = append(issues, checkRestart(p, h.OS)...)
	return issues
}

func checkDescription(s string) string {
	runes := []rune(s)
	if len(runes) > MaxDescriptionRunes {
		return "must be at most 256 printable runes: " + capToken(s)
	}
	for _, r := range runes {
		if !unicode.IsPrint(r) {
			return "must be printable: " + capToken(s)
		}
	}
	return ""
}

func checkCaller(c Caller, h Host) []Issue {
	var issues []Issue
	switch {
	case c.UID == 0 || c.UID < h.MinCallerUID:
		issues = append(issues, Issue{Field: "caller.uid", Message: "below minimum / root"})
	case c.UID == 65534:
		issues = append(issues, Issue{Field: "caller.uid", Message: "system account"})
	}
	if h.LookupUser == nil || h.LookupUID == nil {
		issues = append(issues, Issue{Field: "caller.user", Message: "does not match uid on this host"})
		return issues
	}
	uid, err := h.LookupUser(c.User)
	name, err2 := h.LookupUID(c.UID)
	if err != nil || err2 != nil || uid != c.UID || name != c.User {
		issues = append(issues, Issue{Field: "caller.user", Message: "does not match uid on this host"})
	}
	return issues
}

func checkTracked(p Policy, osName string) []Issue {
	t := p.Tracked
	if !t.Enabled {
		var issues []Issue
		if p.trackedPackagesSet {
			issues = append(issues, Issue{Field: "tracked.packages", Message: "must be absent when disabled"})
		}
		if p.trackedManagersSet {
			issues = append(issues, Issue{Field: "tracked.managers", Message: "must be absent when disabled"})
		}
		return issues
	}
	var issues []Issue
	if !p.trackedManagersSet || len(t.Managers) == 0 {
		return append(issues, Issue{Field: "tracked.managers", Message: "required when tracked.enabled"})
	}
	enum := map[string]bool{}
	if osName == "linux" {
		enum = linuxManagers
	}
	seenM := map[string]bool{}
	for i, m := range t.Managers {
		field := fmt.Sprintf("tracked.managers[%d]", i)
		if seenM[m] {
			issues = append(issues, Issue{Field: field, Message: "duplicate " + capToken(m)})
			continue
		}
		seenM[m] = true
		if !enum[m] {
			issues = append(issues, Issue{Field: field, Message: "not a supported privileged manager on this OS: " + capToken(m)})
		}
	}
	if len(issues) > 0 {
		return issues
	}
	if !p.trackedPackagesSet || len(t.Packages) == 0 {
		return append(issues, Issue{Field: "tracked.packages", Message: "required when tracked.enabled"})
	}
	if len(t.Packages) > MaxPackages {
		return append(issues, Issue{Field: "tracked.packages", Message: "too many packages"})
	}
	seen := map[string]bool{}
	for i, name := range t.Packages {
		field := fmt.Sprintf("tracked.packages[%d]", i)
		if seen[name] {
			issues = append(issues, Issue{Field: field, Message: "duplicate " + capToken(name)})
			continue
		}
		seen[name] = true
		if strings.HasSuffix(name, "-") || !packageNameRE.MatchString(name) { // apt removes "name-"
			issues = append(issues, Issue{Field: field, Message: "invalid package name " + capToken(name)})
		}
	}
	return issues
}

func checkWindows(p Policy, h Host) []Issue {
	var issues []Issue
	if p.System.Enabled && len(p.Windows) == 0 {
		return []Issue{{Field: "windows", Message: "required when system.enabled"}}
	}
	if len(p.Windows) > MaxWindows {
		return []Issue{{Field: "windows", Message: "too many windows"}}
	}
	for i, w := range p.Windows {
		issues = append(issues, checkOneWindow(i, w, h)...)
	}
	return issues
}

func checkOneWindow(i int, w Window, h Host) []Issue {
	var issues []Issue
	prefix := fmt.Sprintf("windows[%d]", i)
	if len(w.Days) == 0 {
		issues = append(issues, Issue{Field: prefix + ".days", Message: "required"})
	}
	seen := map[string]bool{}
	for di, d := range w.Days {
		if seen[d] {
			issues = append(issues, Issue{Field: fmt.Sprintf("%s.days[%d]", prefix, di), Message: "duplicate " + capToken(d)})
			continue
		}
		seen[d] = true
		if !weekdays[d] {
			issues = append(issues, Issue{Field: fmt.Sprintf("%s.days[%d]", prefix, di), Message: "invalid day " + capToken(d)})
		}
	}
	if !clockRE.MatchString(w.Start) {
		issues = append(issues, Issue{Field: prefix + ".start", Message: "must be HH:MM " + capToken(w.Start)})
	}
	if !clockRE.MatchString(w.End) {
		issues = append(issues, Issue{Field: prefix + ".end", Message: "must be HH:MM " + capToken(w.End)})
	}
	if clockRE.MatchString(w.Start) && clockRE.MatchString(w.End) && w.Start == w.End {
		issues = append(issues, Issue{Field: prefix + ".end", Message: "must differ from start"})
	}
	switch w.TimeZone {
	case "":
		issues = append(issues, Issue{Field: prefix + ".timeZone", Message: "required"})
	case "Local":
		issues = append(issues, Issue{Field: prefix + ".timeZone", Message: "Local is not allowed"})
	default:
		load := h.LoadLocation
		if load == nil {
			load = time.LoadLocation
		}
		if _, err := load(w.TimeZone); err != nil {
			issues = append(issues, Issue{Field: prefix + ".timeZone", Message: "unknown time zone " + capToken(w.TimeZone)})
		}
	}
	return issues
}

func checkRestart(p Policy, osName string) []Issue {
	r := p.Restart
	switch r.Mode {
	case "none":
		if p.restartServicesSet {
			return []Issue{{Field: "restart.services", Message: "not allowed when mode is none"}}
		}
		return nil
	case "services":
		if !p.restartServicesSet || len(r.Services) == 0 {
			return []Issue{{Field: "restart.services", Message: "required when mode is services"}}
		}
		if len(r.Services) > MaxServices {
			return []Issue{{Field: "restart.services", Message: "too many services"}}
		}
		var issues []Issue
		seen := map[string]bool{}
		re := linuxServiceRE
		if osName == "darwin" {
			re = darwinLabelRE
		}
		for i, name := range r.Services {
			field := fmt.Sprintf("restart.services[%d]", i)
			if seen[name] {
				issues = append(issues, Issue{Field: field, Message: "duplicate " + capToken(name)})
				continue
			}
			seen[name] = true
			if strings.HasPrefix(name, "-") || !re.MatchString(name) || emptyInstance(name) {
				issues = append(issues, Issue{Field: field, Message: "invalid service name " + capToken(name)})
				continue
			}
			// The helper waits for its restarts before it stops, so restarting
			// itself would wait forever.
			if n := strings.TrimSuffix(name, ".service"); n == "genv-updates-helper" || n == "genv.updates-helper" {
				issues = append(issues, Issue{Field: field, Message: "the helper cannot restart itself"})
			}
		}
		return issues
	default:
		return []Issue{{Field: "restart.mode", Message: "must be none or services"}}
	}
}

func emptyInstance(name string) bool {
	base := strings.TrimSuffix(name, ".service")
	i := strings.LastIndex(base, "@")
	if i < 0 {
		return false
	}
	return base[i+1:] == ""
}
