package helperpolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Parse checks syntax and shape only. Semantic rules live in Validate.
func Parse(data []byte) (Policy, []Issue) {
	if len(data) == 0 || len(bytes.TrimSpace(data)) == 0 {
		return Policy{}, []Issue{{Field: "file", Message: "empty file"}}
	}
	if len(data) > MaxPolicyBytes {
		return Policy{}, []Issue{{Field: "file", Message: "exceeds 64 KiB"}}
	}
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		return Policy{}, []Issue{{Field: "file", Message: "BOM is not allowed"}}
	}
	if !utf8.Valid(data) {
		return Policy{}, []Issue{{Field: "file", Message: "invalid UTF-8: " + capToken(asciiSnippet(data))}}
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	val, err := decodeValue(dec)
	if err != nil {
		return Policy{}, []Issue{jsonIssue(err)}
	}
	var extra any
	err = dec.Decode(&extra)
	if !errors.Is(err, io.EOF) {
		return Policy{}, []Issue{{Field: "file", Message: "trailing data"}}
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return Policy{}, []Issue{{Field: "file", Message: "policy must be a JSON object"}}
	}
	return buildPolicy(obj)
}

func jsonIssue(err error) Issue {
	var dup *dupKeyError
	if errors.As(err, &dup) {
		tok := capToken(dup.key)
		return Issue{Field: tok, Message: "duplicate key " + tok}
	}
	// encoding/json errors can quote input. Do not pass them through.
	return Issue{Field: "file", Message: "invalid JSON"}
}

type dupKeyError struct{ key string }

func (e *dupKeyError) Error() string { return "duplicate key" }

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			return decodeObject(dec)
		case '[':
			return decodeArray(dec)
		default:
			return nil, fmt.Errorf("unexpected delimiter")
		}
	default:
		return tok, nil
	}
}

func decodeObject(dec *json.Decoder) (map[string]any, error) {
	obj := make(map[string]any)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("object key")
		}
		if _, exists := obj[key]; exists {
			return nil, &dupKeyError{key: key}
		}
		val, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		obj[key] = val
	}
	end, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if end != json.Delim('}') {
		return nil, fmt.Errorf("object end")
	}
	return obj, nil
}

func decodeArray(dec *json.Decoder) ([]any, error) {
	var arr []any
	for dec.More() {
		val, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		arr = append(arr, val)
	}
	end, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if end != json.Delim(']') {
		return nil, fmt.Errorf("array end")
	}
	return arr, nil
}

var policyKeys = map[string]bool{
	"schemaVersion": true,
	"description":   true,
	"caller":        true,
	"tracked":       true,
	"system":        true,
	"windows":       true,
	"restart":       true,
}

func buildPolicy(obj map[string]any) (Policy, []Issue) {
	var issues []Issue
	for k := range obj {
		if policyKeys[k] {
			continue
		}
		issues = append(issues, unknownField(k))
	}
	if len(issues) > 0 {
		return Policy{}, issues[:1]
	}

	var p Policy
	rawVer, ok := obj["schemaVersion"]
	if !ok {
		return Policy{}, []Issue{{Field: "schemaVersion", Message: "required"}}
	}
	ver, ok := rawVer.(string)
	if !ok {
		return Policy{}, []Issue{{Field: "schemaVersion", Message: "must be a string"}}
	}
	p.SchemaVersion = ver

	if raw, ok := obj["description"]; ok {
		s, ok := raw.(string)
		if !ok {
			return Policy{}, []Issue{{Field: "description", Message: "must be a string"}}
		}
		p.Description = s
		p.descriptionSet = true
	}

	rawCaller, ok := obj["caller"]
	if !ok {
		return Policy{}, []Issue{{Field: "caller", Message: "required"}}
	}
	caller, iss := buildCaller(rawCaller)
	if iss != nil {
		return Policy{}, []Issue{*iss}
	}
	p.Caller = caller

	rawTracked, ok := obj["tracked"]
	if !ok {
		return Policy{}, []Issue{{Field: "tracked", Message: "required"}}
	}
	tracked, managersSet, packagesSet, iss := buildTracked(rawTracked)
	if iss != nil {
		return Policy{}, []Issue{*iss}
	}
	p.Tracked = tracked
	p.trackedManagersSet = managersSet
	p.trackedPackagesSet = packagesSet

	if raw, ok := obj["system"]; ok {
		sys, set, iss := buildSystem(raw)
		if iss != nil {
			return Policy{}, []Issue{*iss}
		}
		p.System = sys
		p.systemEnabledSet = set
	}

	if raw, ok := obj["windows"]; ok {
		wins, iss := buildWindows(raw)
		if iss != nil {
			return Policy{}, []Issue{*iss}
		}
		p.Windows = wins
	}

	rawRestart, ok := obj["restart"]
	if !ok {
		return Policy{}, []Issue{{Field: "restart", Message: "required"}}
	}
	restart, servicesSet, iss := buildRestart(rawRestart)
	if iss != nil {
		return Policy{}, []Issue{*iss}
	}
	p.Restart = restart
	p.restartServicesSet = servicesSet
	return p, nil
}

func unknownField(key string) Issue {
	tok := capToken(key)
	if key == "reboot" {
		return Issue{Field: tok, Message: "reboot is not supported"}
	}
	return Issue{Field: tok, Message: "unknown field " + tok}
}

func buildCaller(raw any) (Caller, *Issue) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return Caller{}, &Issue{Field: "caller", Message: "must be an object"}
	}
	for k := range obj {
		if k != "uid" && k != "user" {
			iss := unknownField(k)
			iss.Field = "caller." + iss.Field
			return Caller{}, &iss
		}
	}
	uidRaw, ok := obj["uid"]
	if !ok {
		return Caller{}, &Issue{Field: "caller.uid", Message: "required"}
	}
	uid, iss := parseUID(uidRaw)
	if iss != nil {
		return Caller{}, iss
	}
	userRaw, ok := obj["user"]
	if !ok {
		return Caller{}, &Issue{Field: "caller.user", Message: "required"}
	}
	user, ok := userRaw.(string)
	if !ok {
		return Caller{}, &Issue{Field: "caller.user", Message: "must be a string"}
	}
	return Caller{UID: uid, User: user}, nil
}

func parseUID(raw any) (uint32, *Issue) {
	num, ok := raw.(json.Number)
	if !ok {
		return 0, &Issue{Field: "caller.uid", Message: "must be an integer"}
	}
	s := num.String()
	if s == "" || strings.ContainsAny(s, ".eE+-") {
		return 0, &Issue{Field: "caller.uid", Message: "must be an integer"}
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, &Issue{Field: "caller.uid", Message: "must be an integer"}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n > 4294967294 {
		return 0, &Issue{Field: "caller.uid", Message: "must be an integer"}
	}
	return uint32(n), nil
}

func buildTracked(raw any) (TrackedScope, bool, bool, *Issue) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return TrackedScope{}, false, false, &Issue{Field: "tracked", Message: "must be an object"}
	}
	for k := range obj {
		if k != "enabled" && k != "managers" && k != "packages" {
			iss := unknownField(k)
			iss.Field = "tracked." + iss.Field
			return TrackedScope{}, false, false, &iss
		}
	}
	enRaw, ok := obj["enabled"]
	if !ok {
		return TrackedScope{}, false, false, &Issue{Field: "tracked.enabled", Message: "required"}
	}
	en, ok := enRaw.(bool)
	if !ok {
		return TrackedScope{}, false, false, &Issue{Field: "tracked.enabled", Message: "must be a bool"}
	}
	var managers, packages []string
	var managersSet, packagesSet bool
	if raw, ok := obj["managers"]; ok {
		managersSet = true
		list, iss := stringList(raw, "tracked.managers")
		if iss != nil {
			return TrackedScope{}, false, false, iss
		}
		managers = list
	}
	if raw, ok := obj["packages"]; ok {
		packagesSet = true
		list, iss := stringList(raw, "tracked.packages")
		if iss != nil {
			return TrackedScope{}, false, false, iss
		}
		packages = list
	}
	return TrackedScope{Enabled: en, Managers: managers, Packages: packages}, managersSet, packagesSet, nil
}

func buildSystem(raw any) (SystemScope, bool, *Issue) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return SystemScope{}, false, &Issue{Field: "system", Message: "must be an object"}
	}
	for k := range obj {
		if k != "enabled" {
			iss := unknownField(k)
			iss.Field = "system." + iss.Field
			return SystemScope{}, false, &iss
		}
	}
	rawEn, ok := obj["enabled"]
	if !ok {
		return SystemScope{}, false, nil
	}
	en, ok := rawEn.(bool)
	if !ok {
		return SystemScope{}, false, &Issue{Field: "system.enabled", Message: "must be a bool"}
	}
	return SystemScope{Enabled: en}, true, nil
}

func buildWindows(raw any) ([]Window, *Issue) {
	arr, ok := raw.([]any)
	if !ok {
		return nil, &Issue{Field: "windows", Message: "must be an array"}
	}
	out := make([]Window, 0, len(arr))
	for i, el := range arr {
		obj, ok := el.(map[string]any)
		if !ok {
			return nil, &Issue{Field: fmt.Sprintf("windows[%d]", i), Message: "must be an object"}
		}
		for k := range obj {
			if k != "days" && k != "start" && k != "end" && k != "timeZone" {
				iss := unknownField(k)
				iss.Field = fmt.Sprintf("windows[%d].%s", i, iss.Field)
				return nil, &iss
			}
		}
		daysRaw, ok := obj["days"]
		if !ok {
			return nil, &Issue{Field: fmt.Sprintf("windows[%d].days", i), Message: "required"}
		}
		days, iss := stringList(daysRaw, fmt.Sprintf("windows[%d].days", i))
		if iss != nil {
			return nil, iss
		}
		start, iss := needString(obj, "start", fmt.Sprintf("windows[%d].start", i))
		if iss != nil {
			return nil, iss
		}
		end, iss := needString(obj, "end", fmt.Sprintf("windows[%d].end", i))
		if iss != nil {
			return nil, iss
		}
		tz, iss := needString(obj, "timeZone", fmt.Sprintf("windows[%d].timeZone", i))
		if iss != nil {
			return nil, iss
		}
		out = append(out, Window{Days: days, Start: start, End: end, TimeZone: tz})
	}
	return out, nil
}

func buildRestart(raw any) (Restart, bool, *Issue) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return Restart{}, false, &Issue{Field: "restart", Message: "must be an object"}
	}
	for k := range obj {
		if k != "mode" && k != "services" {
			iss := unknownField(k)
			iss.Field = "restart." + iss.Field
			return Restart{}, false, &iss
		}
	}
	mode, iss := needString(obj, "mode", "restart.mode")
	if iss != nil {
		return Restart{}, false, iss
	}
	var services []string
	var set bool
	if raw, ok := obj["services"]; ok {
		set = true
		list, iss := stringList(raw, "restart.services")
		if iss != nil {
			return Restart{}, false, iss
		}
		services = list
	}
	return Restart{Mode: mode, Services: services}, set, nil
}

func needString(obj map[string]any, key, field string) (string, *Issue) {
	raw, ok := obj[key]
	if !ok {
		return "", &Issue{Field: field, Message: "required"}
	}
	s, ok := raw.(string)
	if !ok {
		return "", &Issue{Field: field, Message: "must be a string"}
	}
	return s, nil
}

func stringList(raw any, field string) ([]string, *Issue) {
	arr, ok := raw.([]any)
	if !ok {
		return nil, &Issue{Field: field, Message: "must be an array"}
	}
	out := make([]string, 0, len(arr))
	for i, el := range arr {
		s, ok := el.(string)
		if !ok {
			return nil, &Issue{Field: fmt.Sprintf("%s[%d]", field, i), Message: "must be a string"}
		}
		out = append(out, s)
	}
	return out, nil
}

func capToken(s string) string {
	if len(s) <= 64 {
		return s
	}
	return s[:64]
}

func asciiSnippet(data []byte) string {
	n := 64
	if len(data) < n {
		n = len(data)
	}
	var b strings.Builder
	for _, c := range data[:n] {
		if c >= 32 && c < 127 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "\\x%02x", c)
		}
	}
	s := b.String()
	if len(s) > 64 {
		return s[:64]
	}
	return s
}
