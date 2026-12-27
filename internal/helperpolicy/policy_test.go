package helperpolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// R3, R5, and the message cap used by R13. CLI surfaces for R4 and R13 are
// covered in the install and command tests. These tests are the parser contract.

func linuxHost() Host {
	return hostWith(map[string]uint32{
		"karim":  1000,
		"root":   0,
		"nobody": 65534,
		"low":    999,
	}, "linux", 1000)
}

func darwinHost() Host {
	return hostWith(map[string]uint32{
		"karim":  501,
		"root":   0,
		"nobody": 65534,
	}, "darwin", 501)
}

func hostWith(users map[string]uint32, osName string, min uint32) Host {
	return Host{
		OS:           osName,
		MinCallerUID: min,
		LookupUser: func(name string) (uint32, error) {
			uid, ok := users[name]
			if !ok {
				return 0, errors.New("not found")
			}
			return uid, nil
		},
		LookupUID: func(uid uint32) (string, error) {
			for name, id := range users {
				if id == uid {
					return name, nil
				}
			}
			return "", errors.New("not found")
		},
		LoadLocation: time.LoadLocation,
	}
}

func validTracked() string {
	return `{
	  "schemaVersion": "1",
	  "description": "arch app server, tracked packages only",
	  "caller": { "uid": 1000, "user": "karim" },
	  "tracked": {
	    "enabled": true,
	    "managers": ["pacman"],
	    "packages": ["nginx", "openssl", "postgresql"]
	  },
	  "system": { "enabled": false },
	  "windows": [
	    { "days": ["sun"], "start": "02:00", "end": "04:00", "timeZone": "America/New_York" }
	  ],
	  "restart": { "mode": "services", "services": ["nginx.service"] }
	}`
}

func TestR3RejectionTable(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
		msg   string
	}{
		{"uid root", replaceCaller(`{"uid": 0, "user": "root"}`), "caller.uid", "below minimum"},
		{"uid name mismatch", replaceCaller(`{"uid": 1000, "user": "someoneelse"}`), "caller.user", "does not match"},
		{"uid string", replaceCaller(`{"uid": "1000", "user": "karim"}`), "caller.uid", "integer"},
		{"uid float", replaceCaller(`{"uid": 1000.5, "user": "karim"}`), "caller.uid", "integer"},
		{"uid negative", replaceCaller(`{"uid": -1, "user": "karim"}`), "caller.uid", "integer"},
		{"duplicate tracked", duplicateTracked(), "tracked", "duplicate"},
		{"hooks", insertKey(`"hooks": ["x"]`), "hooks", "unknown field"},
		{"command", insertKey(`"command": "pacman -Syu"`), "command", "unknown field"},
		{"env", insertKey(`"env": {"PATH": "/tmp"}`), "env", "unknown field"},
		{"sudoers", insertKey(`"sudoers": true`), "sudoers", "unknown field"},
		{"reboot", insertKey(`"reboot": true`), "reboot", "reboot is not supported"},
		{"pkg dash", withPackages(`["-Syu"]`), "tracked.packages[0]", ""},
		{"pkg space", withPackages(`["a b"]`), "tracked.packages[0]", ""},
		{"pkg slash", withPackages(`["../x"]`), "tracked.packages[0]", ""},
		{"pkg glob", withPackages(`["nginx*"]`), "tracked.packages[0]", ""},
		{"apt removal", withPackages(`["nginx-"]`), "tracked.packages[0]", ""},
		{"pkg equals", withPackages(`["a=b"]`), "tracked.packages[0]", ""},
		{"pkg long", withPackages(`["` + strings.Repeat("a", 129) + `"]`), "tracked.packages[0]", ""},
		{"pkg dup", withPackages(`["nginx", "nginx"]`), "tracked.packages[1]", "duplicate"},
		{"manager paru", withManagers(`["paru"]`), "tracked.managers[0]", "not a supported"},
		{"manager brew", withManagers(`["brew"]`), "tracked.managers[0]", "not a supported"},
		{"manager curl", withManagers(`["curl|sh"]`), "tracked.managers[0]", "not a supported"},
		{"disabled packages", disabledWithPackages(), "tracked.packages", "absent"},
		{"system without windows", systemNoWindows(), "windows", "required"},
		{"bad hour", withWindowStart("25:00"), "windows[0].start", ""},
		{"equal bounds", withWindowEnd("02:00"), "windows[0].end", ""},
		{"tz local", withTimeZone("Local"), "windows[0].timeZone", ""},
		{"tz mars", withTimeZone("Mars/Base"), "windows[0].timeZone", ""},
		{"service bare", withServices(`["nginx"]`), "restart.services[0]", ""},
		{"service meta", withServices(`["a;b.service"]`), "restart.services[0]", ""},
		{"service empty instance", withServices(`["nginx@.service"]`), "restart.services[0]", ""},
		{"services when none", servicesWhenNone(), "restart.services", "not allowed"},
		{"version 2", strings.Replace(validTracked(), `"schemaVersion": "1"`, `"schemaVersion": "2"`, 1), "schemaVersion", "unsupported"},
		{"oversize", strings.Repeat("a", MaxPolicyBytes+1), "file", ""},
		{"bad utf8", "{\xff}", "file", "UTF-8"},
		{"bom", "\uFEFF" + validTracked(), "file", "BOM"},
		{"trailing", validTracked() + "{}", "file", "trailing"},
		{"empty", "", "file", "empty"},
		{"too many services", withServices(repeatServices(MaxServices + 1)), "restart.services", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, issues := Load([]byte(tc.body), linuxHost())
			if len(issues) == 0 {
				t.Fatal("expected rejection")
			}
			if issues[0].Field != tc.field && !strings.HasPrefix(issues[0].Field, tc.field) {
				t.Fatalf("field = %q, want %q (message %q)", issues[0].Field, tc.field, issues[0].Message)
			}
			if tc.msg != "" && !strings.Contains(issues[0].Message, tc.msg) {
				t.Fatalf("message %q, want substring %q", issues[0].Message, tc.msg)
			}
		})
	}
}

func TestR3SystemAbsentMeansDisabled(t *testing.T) {
	bodies := []string{
		stripKey(validTracked(), "system"),
		strings.Replace(validTracked(), `"system": { "enabled": false }`, `"system": {}`, 1),
	}
	for i, body := range bodies {
		v, issues := Load([]byte(body), linuxHost())
		if len(issues) != 0 {
			t.Fatalf("case %d issues: %+v", i, issues)
		}
		if v.Policy().System.Enabled {
			t.Fatalf("case %d System.Enabled = true", i)
		}
		human := v.Summary().Human()
		if !strings.Contains(human, "system: disabled") {
			t.Fatalf("case %d human summary:\n%s", i, human)
		}
		raw, err := json.Marshal(v.Summary())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(raw, []byte(`"enabled":false`)) && !bytes.Contains(raw, []byte(`"enabled": false`)) {
			t.Fatalf("case %d json %s", i, raw)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		sys, _ := decoded["system"].(map[string]any)
		if sys == nil || sys["enabled"] != false {
			t.Fatalf("case %d system = %#v", i, decoded["system"])
		}
	}
}

func TestR3TrackedOnlyDoesNotEnableSystem(t *testing.T) {
	body := stripKey(validTracked(), "system")
	v, issues := Load([]byte(body), linuxHost())
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	if !v.Policy().Tracked.Enabled || v.Policy().System.Enabled {
		t.Fatalf("tracked=%v system=%v", v.Policy().Tracked.Enabled, v.Policy().System.Enabled)
	}
}

func TestR3AcceptedExampleAndHashStable(t *testing.T) {
	data := []byte(validTracked())
	v1, issues := Load(data, linuxHost())
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	v2, issues := Load(data, linuxHost())
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	if v1.SHA256() != v2.SHA256() || len(v1.SHA256()) != 64 {
		t.Fatalf("hash %q vs %q", v1.SHA256(), v2.SHA256())
	}
	if !bytes.Equal(v1.Bytes(), data) {
		t.Fatal("validated bytes differ from the source")
	}
	canon := v1.Policy().Canonical()
	if _, issues = Parse(canon); len(issues) != 0 {
		t.Fatalf("canonical reparse: %+v\n%s", issues, canon)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(canon, &obj); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"schemaVersion": true, "description": true, "caller": true,
		"tracked": true, "system": true, "windows": true, "restart": true,
	}
	for k := range obj {
		if !allowed[k] {
			t.Fatalf("canonical field %q is outside the schema", k)
		}
	}
	human := v1.Summary().Human()
	for _, needle := range []string{"schemaVersion: 1", "system: disabled", "tracked: enabled", "nginx", v1.SHA256()} {
		if !strings.Contains(human, needle) {
			t.Fatalf("human summary missing %q:\n%s", needle, human)
		}
	}
}

func TestR3PackageAndServiceNames(t *testing.T) {
	pkgRE := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._@-]{0,127}$`)
	svcRE := regexp.MustCompile(`^[A-Za-z0-9:_.@\\-]{1,200}\.service$`)
	names := []string{"nginx", "libstdc++", "g++", "py3.12", "foo_bar", "a@b", "A" + strings.Repeat("b", 127)}
	for _, name := range names {
		if !pkgRE.MatchString(name) || strings.HasPrefix(name, "-") {
			t.Fatalf("generator produced a bad name %q", name)
		}
		body := withPackages(`["` + name + `"]`)
		v, issues := Load([]byte(body), linuxHost())
		if len(issues) != 0 {
			t.Fatalf("%q: %+v", name, issues)
		}
		got := v.Policy().Tracked.Packages[0]
		if !pkgRE.MatchString(got) || strings.HasPrefix(got, "-") {
			t.Fatalf("accepted package %q does not match the regex", got)
		}
	}
	v, issues := Load([]byte(validTracked()), linuxHost())
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	for _, svc := range v.Policy().Restart.Services {
		if !svcRE.MatchString(svc) || strings.HasPrefix(svc, "-") {
			t.Fatalf("accepted service %q", svc)
		}
	}
	if _, issues = Load([]byte(withPackages(`["-nginx"]`)), linuxHost()); len(issues) == 0 {
		t.Fatal("leading dash was accepted")
	}
}

func TestR3DarwinManagersRejected(t *testing.T) {
	body := `{
	  "schemaVersion": "1",
	  "caller": {"uid": 501, "user": "karim"},
	  "tracked": {"enabled": true, "managers": ["brew"], "packages": ["nginx"]},
	  "system": {"enabled": false},
	  "restart": {"mode": "none"}
	}`
	_, issues := Load([]byte(body), darwinHost())
	if len(issues) == 0 || !strings.Contains(issues[0].Field, "managers") {
		t.Fatalf("issues %+v", issues)
	}
	ok := `{
	  "schemaVersion": "1",
	  "caller": {"uid": 501, "user": "karim"},
	  "tracked": {"enabled": false},
	  "system": {"enabled": true},
	  "windows": [{"days": ["sat"], "start": "03:00", "end": "05:00", "timeZone": "UTC"}],
	  "restart": {"mode": "none"}
	}`
	v, issues := Load([]byte(ok), darwinHost())
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	if !v.Policy().System.Enabled || v.Policy().Tracked.Enabled {
		t.Fatalf("system=%v tracked=%v", v.Policy().System.Enabled, v.Policy().Tracked.Enabled)
	}
	if !strings.Contains(v.Summary().Human(), "system: enabled") {
		t.Fatalf("summary:\n%s", v.Summary().Human())
	}
}

func TestR3WindowContains(t *testing.T) {
	v, issues := Load([]byte(validTracked()), linuxHost())
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	inside := time.Date(2026, 6, 7, 3, 0, 0, 0, loc) // Sunday
	outside := time.Date(2026, 6, 7, 5, 0, 0, 0, loc)
	wrongDay := time.Date(2026, 6, 8, 3, 0, 0, 0, loc) // Monday
	if ok, err := v.Policy().WindowContains(inside); err != nil || !ok {
		t.Fatalf("inside: %v %v", ok, err)
	}
	if ok, err := v.Policy().WindowContains(outside); err != nil || ok {
		t.Fatalf("outside: %v %v", ok, err)
	}
	if ok, err := v.Policy().WindowContains(wrongDay); err != nil || ok {
		t.Fatalf("wrong day: %v %v", ok, err)
	}

	wrap := strings.Replace(validTracked(), `"start": "02:00", "end": "04:00"`, `"start": "22:00", "end": "02:00"`, 1)
	vw, issues := Load([]byte(wrap), linuxHost())
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	late := time.Date(2026, 6, 7, 23, 30, 0, 0, loc)
	early := time.Date(2026, 6, 7, 1, 0, 0, 0, loc)
	noon := time.Date(2026, 6, 7, 12, 0, 0, 0, loc)
	if ok, _ := vw.Policy().WindowContains(late); !ok {
		t.Fatal("23:30 should be inside a wrap window")
	}
	if ok, _ := vw.Policy().WindowContains(early); !ok {
		t.Fatal("01:00 should be inside a wrap window")
	}
	if ok, _ := vw.Policy().WindowContains(noon); ok {
		t.Fatal("noon should be outside a wrap window")
	}
}

func TestR5CallerIdentity(t *testing.T) {
	cases := []struct {
		name string
		uid  string
		user string
		host Host
		want string
	}{
		{"mismatch", "1000", "nobody", linuxHost(), "caller.user"},
		{"root", "0", "root", linuxHost(), "caller.uid"},
		{"below min", "999", "low", linuxHost(), "caller.uid"},
		{"nobody", "65534", "nobody", linuxHost(), "caller.uid"},
		{"string", `"1000"`, "karim", linuxHost(), "caller.uid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{
			  "schemaVersion": "1",
			  "caller": {"uid": ` + tc.uid + `, "user": "` + tc.user + `"},
			  "tracked": {"enabled": true, "managers": ["apt"], "packages": ["nginx"]},
			  "restart": {"mode": "none"}
			}`
			_, issues := Load([]byte(body), tc.host)
			if len(issues) == 0 {
				t.Fatal("expected rejection")
			}
			if !strings.HasPrefix(issues[0].Field, tc.want) && issues[0].Field != tc.want {
				t.Fatalf("field %q, want %q (%s)", issues[0].Field, tc.want, issues[0].Message)
			}
		})
	}
}

func TestR13TokensCapped(t *testing.T) {
	secret := strings.Repeat("S3cret", 20) // 120 bytes
	if len(secret) <= 64 {
		t.Fatal("secret too short")
	}
	longDesc := strings.Repeat(secret, 3) // over 256 runes, still one token
	cases := []string{
		`{"schemaVersion":"1","` + secret + `":1,"` + secret + `":2}`,
		withPackages(`["` + secret + ` "]`),
		"{\xff" + secret + "}",
		strings.Replace(validTracked(), "arch app server, tracked packages only", longDesc, 1),
	}
	for i, body := range cases {
		_, issues := Load([]byte(body), linuxHost())
		if len(issues) == 0 {
			t.Fatalf("case %d accepted", i)
		}
		for _, iss := range issues {
			blob := iss.Field + " " + iss.Message
			if strings.Contains(blob, secret) {
				t.Fatalf("case %d leaked the full token: %s", i, blob)
			}
			if strings.Contains(blob, secret[:65]) {
				t.Fatalf("case %d leaked more than 64 bytes: %s", i, blob)
			}
		}
	}
}

func TestR3TestdataFixtures(t *testing.T) {
	validDir := filepath.Join("testdata", "valid")
	entries, err := os.ReadDir(validDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no valid fixtures")
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(validDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		host := linuxHost()
		if strings.HasPrefix(e.Name(), "darwin") {
			host = darwinHost()
		}
		if _, issues := Load(data, host); len(issues) != 0 {
			t.Fatalf("%s: %+v", e.Name(), issues)
		}
	}
	invalidDir := filepath.Join("testdata", "invalid")
	entries, err = os.ReadDir(invalidDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no invalid fixtures")
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(invalidDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if _, issues := Load(data, linuxHost()); len(issues) == 0 {
			t.Fatalf("%s was accepted", e.Name())
		}
	}
}

func TestFuzzParseSeeds(t *testing.T) {
	// The fuzz target itself is FuzzParse. This checks the seed does not panic
	// and that an accepted policy without system.enabled stays disabled.
	data := []byte(stripKey(validTracked(), "system"))
	p, issues := Parse(data)
	if len(issues) != 0 {
		t.Fatal(issues)
	}
	if p.systemEnabledSet || p.System.Enabled {
		t.Fatal("missing system.enabled parsed as enabled")
	}
	if !utf8.ValidString(p.Description) {
		t.Fatal("description")
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(validTracked()))
	f.Add([]byte(stripKey(validTracked(), "system")))
	f.Add([]byte(`{"system":{}}`))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		p, issues := Parse(data)
		if len(issues) == 0 {
			canon := p.Canonical()
			if _, again := Parse(canon); len(again) != 0 {
				t.Fatalf("canonical rejected: %+v", again)
			}
			if !p.systemEnabledSet && p.System.Enabled {
				t.Fatal("accepted policy without system.enabled has Enabled true")
			}
			for _, name := range p.Tracked.Packages {
				if strings.HasPrefix(name, "-") {
					t.Fatalf("accepted package starts with dash: %q", name)
				}
			}
		}
		v, loadIssues := Load(data, linuxHost())
		if len(loadIssues) == 0 {
			if v.SHA256() == "" || !bytes.Equal(v.Bytes(), data) {
				t.Fatal("hash unstable")
			}
			_ = v.Summary().Human()
		}
	})
}

func FuzzLoad(f *testing.F) {
	f.Add([]byte(validTracked()))
	f.Fuzz(func(t *testing.T, data []byte) {
		v, issues := Load(data, linuxHost())
		if len(issues) == 0 {
			if !v.Policy().systemEnabledSet && v.Policy().System.Enabled {
				t.Fatal("Load enabled system by default")
			}
			sum := v.Summary()
			raw, err := json.Marshal(sum)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(raw, []byte(`"enabled"`)) == false && sum.System.Enabled {
				t.Fatal("summary dropped system")
			}
		}
	})
}

func replaceCaller(caller string) string {
	return strings.Replace(validTracked(), `{ "uid": 1000, "user": "karim" }`, caller, 1)
}

func insertKey(frag string) string {
	return strings.Replace(validTracked(), `"schemaVersion": "1",`, `"schemaVersion": "1", `+frag+`,`, 1)
}

func withPackages(arr string) string {
	return strings.Replace(validTracked(), `["nginx", "openssl", "postgresql"]`, arr, 1)
}

func withManagers(arr string) string {
	return strings.Replace(validTracked(), `["pacman"]`, arr, 1)
}

func withServices(arr string) string {
	return strings.Replace(validTracked(), `["nginx.service"]`, arr, 1)
}

func withWindowStart(start string) string {
	return strings.Replace(validTracked(), `"start": "02:00"`, `"start": "`+start+`"`, 1)
}

func withWindowEnd(end string) string {
	return strings.Replace(validTracked(), `"end": "04:00"`, `"end": "`+end+`"`, 1)
}

func withTimeZone(tz string) string {
	return strings.Replace(validTracked(), `"timeZone": "America/New_York"`, `"timeZone": "`+tz+`"`, 1)
}

func disabledWithPackages() string {
	s := validTracked()
	s = strings.Replace(s, `"enabled": true`, `"enabled": false`, 1)
	return s
}

func systemNoWindows() string {
	s := strings.Replace(validTracked(), `"system": { "enabled": false }`, `"system": { "enabled": true }`, 1)
	// Drop the windows array so system.enabled has no window.
	s = stripKey(s, "windows")
	return s
}

func servicesWhenNone() string {
	return strings.Replace(validTracked(), `"mode": "services"`, `"mode": "none"`, 1)
}

func repeatServices(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = `"nginx.service"`
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func duplicateTracked() string {
	return strings.Replace(validTracked(), `"tracked":`, `"tracked": { "enabled": false }, "tracked":`, 1)
}

func stripKey(body, key string) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		return body
	}
	delete(obj, key)
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return string(out)
}

func TestRestartRejectsHelperItself(t *testing.T) {
	for osName, name := range map[string]string{"linux": "genv-updates-helper.service", "darwin": "genv.updates-helper"} {
		p := Policy{Restart: Restart{Mode: "services", Services: []string{name}}, restartServicesSet: true}
		if issues := checkRestart(p, osName); len(issues) != 1 || !strings.Contains(issues[0].Message, "itself") {
			t.Fatalf("%s: %v", osName, issues)
		}
	}
}
